//go:build linux || darwin

package transcript

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/metrics"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"
	"golang.org/x/sys/unix"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testswap"
	"primeradiant.com/evener/llm"
)

type renamedDisk struct{ afero.Fs }

func (renamedDisk) Name() string { return afero.NewMemMapFs().Name() }

func idleBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func idleRecord(t *testing.T, w *Writer, text string) Record {
	t.Helper()
	r, err := w.Record(steeringTurn(text), RecordOptions{Door: DoorSynced})
	if err != nil || !r.Recorded {
		t.Fatalf("synced record: %v, %v", r.Recorded, err)
	}
	return r
}

func TestWriterProtectsGeneration(t *testing.T) {
	for name, fs := range map[string]afero.Fs{
		"native":  afero.NewOsFs(),
		"wrapped": &syncFaultFS{Fs: renamedDisk{afero.NewOsFs()}},
	} {
		t.Run(name, func(t *testing.T) {
			w, path := newRecordWriter(t)
			idleRecord(t, w, "first")
			other, _, err := OpenWriterForSessionWithFS(fs, path, sharedFileHeader.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			keepForkCopies(t, path)
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			publish, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer publish.Close()
			if err := syscall.Flock(int(publish.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
				t.Errorf("exclusive publication over active writer: %v", err)
			}
			idleRecord(t, other, "late")
			if err := other.Close(); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Flock(int(publish.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
			before := idleBytes(t, path)
			created, err := NewWriterWithFS(fs, path, sharedFileHeader)
			if created != nil {
				_ = created.Close()
			}
			if !errors.Is(err, os.ErrExist) || !bytes.Equal(before, idleBytes(t, path)) {
				t.Fatalf("exclusive create lost a prior session: %v", err)
			}
		})
	}
}

func TestWriterReleasesRejectedArchive(t *testing.T) {
	path, _ := idleProcessFixture(t)
	seedArchive(t, path)
	before := idleStat(t, path)
	_, _, _, err := resumeWriterScan(afero.NewOsFs(), func() (afero.File, error) {
		f, err := openTranscriptAppendFile(path)
		if err == nil {
			keepForkCopies(t, path)
		}
		return f, err
	}, sharedFileHeader.SessionID+"2", false, nil)
	var mismatch *SessionIDMismatchError
	if !errors.As(err, &mismatch) || !os.SameFile(before, idleStat(t, path)) {
		t.Fatalf("wrong session on restore: %v", err)
	}
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatalf("sweep after rejected restore: %v", err)
	}
	release()
}

func TestWriterRetiredBetweenOpenAndAttach(t *testing.T) {
	w, path := newRecordWriter(t)
	idleRecord(t, w, "prior")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	stale, err := openTranscriptAppendFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer stale.Close()
	prefix := idleBytes(t, path)
	if err := os.WriteFile(path+".new", prefix, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	first := true
	w, _, _, err = resumeWriterScan(afero.NewOsFs(), func() (afero.File, error) {
		if first {
			first = false
			return stale, nil
		}
		return openTranscriptAppendFile(path)
	}, sharedFileHeader.SessionID, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := idleRecord(t, w, "late")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if got := idleBytes(t, path); !bytes.HasPrefix(got, prefix) || int64(len(got)) != r.Offset+r.Length {
		t.Fatalf("synced to retired inode: visible %d, recorded %d", len(got), r.Offset+r.Length)
	}
}

func TestWriterRejectsAmbiguousPath(t *testing.T) {
	path := newSharedFileTranscript(t)
	prefix := idleBytes(t, path)
	link := path + ".link"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	opened := 0
	fs := afterOpenFs{Fs: afero.NewOsFs(), afterOpen: func() {
		opened++
		if opened > 1 {
			t.Fatal("repeatedly followed a symlink")
		}
	}}
	if w, _, err := OpenWriterForSessionWithFS(fs, link, sharedFileHeader.SessionID); err == nil {
		_ = w.Close()
		t.Fatal("accepted a symlink")
	}
	if opened != 0 || !bytes.Equal(prefix, idleBytes(t, path)) {
		t.Fatal("followed a symlink before rejecting it")
	}
}

func TestWriterBoundsRetiredOpens(t *testing.T) {
	path := newSharedFileTranscript(t)
	prefix := idleBytes(t, path)
	attempts := 0
	fs := afterOpenFs{Fs: afero.NewOsFs(), afterOpen: func() {
		attempts++
		if attempts > 8 {
			t.Fatal("resume did not stop under continuous replacement")
		}
		if err := os.Rename(path, path+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, prefix, 0600); err != nil {
			t.Fatal(err)
		}
	}}
	w, _, err := OpenWriterForSessionWithFS(fs, path, sharedFileHeader.SessionID)
	if w != nil {
		_ = w.Close()
	}
	if !errors.Is(err, errRetiredTranscript) || attempts < 2 || !bytes.Equal(prefix, idleBytes(t, path)) || !bytes.Equal(prefix, idleBytes(t, path+".old")) {
		t.Fatalf("resume during replacement: attempts=%d err=%v", attempts, err)
	}
}

func TestWriterParentAliasSharesNameClaim(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "test.jsonl")
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatal(err)
	}
	aliasPath := filepath.Join(alias, filepath.Base(path))
	w, err := NewWriter(aliasPath, sharedFileHeader)
	release()
	if w != nil {
		_ = w.Close()
		t.Fatal("created through parent alias during removal")
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("creation during removal: %v", err)
	}
	w, err = NewWriter(aliasPath, sharedFileHeader)
	if err != nil {
		t.Fatal(err)
	}
	r := idleRecord(t, w, "recorded")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if int64(len(idleBytes(t, path))) != r.Offset+r.Length {
		t.Fatal("synced record missing from physical path")
	}
}

func TestWriterRequiresGuardedDirectory(t *testing.T) {
	root := t.TempDir()
	fs := afero.NewBasePathFs(afero.NewOsFs(), root)
	path := filepath.Join(t.TempDir(), "missing", "test.jsonl")
	if err := fs.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if w, err := NewWriterWithFS(fs, path, sharedFileHeader); err == nil {
		_ = w.Close()
		t.Fatal("claimed a directory inaccessible by the supplied name")
	}
	if _, err := fs.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created unguarded file: %v", err)
	}
}

func TestWriterCreateRetriesAfterPinFailure(t *testing.T) {
	if flag.Arg(0) == "limited-create" {
		fs := afterOpenFs{Fs: &syncFaultFS{Fs: afero.NewOsFs()}, afterOpen: func() {
			// Exhaust only this child's descriptors, after the exclusive open.
			if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: 3, Max: 3}); err != nil {
				t.Fatal(err)
			}
		}}
		w, err := NewWriterWithFS(fs, flag.Arg(1), sharedFileHeader)
		if w != nil || !errors.Is(err, syscall.EMFILE) {
			t.Fatalf("writer admitted=%v, pin error=%v", w != nil, err)
		}
		return
	}
	t.Parallel()
	path := filepath.Join(t.TempDir(), "retry.jsonl")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWriterCreateRetriesAfterPinFailure$", "--", "limited-create", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("limited create: %v: %s", err, out)
	}
	if info, err := os.Lstat(path); err == nil {
		t.Errorf("failed pin left %d bytes at the destination", info.Size())
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	w, err := NewWriter(path, sharedFileHeader)
	if err != nil {
		t.Fatalf("create after pin failure: %v", err)
	}
	r := idleRecord(t, w, "retry")
	synced := idleBytes(t, path)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if int64(len(synced)) != r.Offset+r.Length || !bytes.Equal(synced, idleBytes(t, path)) {
		t.Fatal("retry did not preserve the synced record")
	}
	requireOneSequenceInFileOrder(t, path, []string{"retry"})
}

func TestWriterCreatePreservesReplacement(t *testing.T) {
	t.Parallel()
	for name, replacement := range map[string][]byte{"empty": nil, "history": idleBytes(t, newSharedFileTranscript(t))} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "replaced.jsonl")
			var current os.FileInfo
			fs := afterOpenFs{Fs: afero.NewOsFs(), afterOpen: func() {
				if err := os.Rename(path, path+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, replacement, 0600); err != nil {
					t.Fatal(err)
				}
				current = idleStat(t, path)
			}}
			if w, err := NewWriterWithFS(fs, path, sharedFileHeader); w != nil || !errors.Is(err, errRetiredTranscript) {
				t.Fatalf("writer admitted=%v, replacement error=%v", w != nil, err)
			}
			if w, err := NewWriter(path, sharedFileHeader); w != nil || !errors.Is(err, os.ErrExist) {
				t.Fatalf("retry admitted=%v, create error=%v", w != nil, err)
			}
			if !os.SameFile(current, idleStat(t, path)) || !bytes.Equal(replacement, idleBytes(t, path)) || len(idleBytes(t, path+".old")) != 0 {
				t.Fatal("failed creation changed one of the two generations")
			}
		})
	}
}

func TestWriterResumeLeavesEmptyCreationUnclaimed(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "starting.jsonl")
	creator, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer creator.Close()
	// Stop the resumer just before its scan. A different process creating the
	// header has an independent tail registry and needs its own byte claim.
	f, tail, resumeErr := attachForResume(func() (afero.File, error) {
		return openTranscriptAppendFile(path)
	}, sharedFileHeader.SessionID)
	if tail != nil {
		defer tail.release()
		defer f.Close()
	}
	pin, err := pinFile(path, idleStat(t, path))
	if err != nil {
		t.Fatalf("creator lost its claim to an empty resume: %v", err)
	}
	defer releasePin(pin)
	if !errors.Is(resumeErr, ErrUnsupportedFormat) || len(idleBytes(t, path)) != 0 {
		t.Fatalf("resume of an empty creation: %v", resumeErr)
	}
}

func TestWriterCreatePreservesPinOwner(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "claimed.jsonl")
	var owner *os.File
	fs := afterOpenFs{Fs: afero.NewOsFs(), afterOpen: func() {
		var err error
		owner, err = pinFile(path, idleStat(t, path))
		if err != nil {
			t.Fatal(err)
		}
	}}
	w, err := NewWriterWithFS(fs, path, sharedFileHeader)
	if w != nil || !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("writer admitted=%v, competing claim error=%v", w != nil, err)
	}
	if _, err := currentTranscriptFile(owner); err != nil {
		t.Fatal(err)
	}
	prefix := idleBytes(t, newSharedFileTranscript(t))
	if err := os.WriteFile(path, prefix, 0600); err != nil {
		t.Fatal(err)
	}
	releasePin(owner)
	resumed := openSharedFileWriter(t, path)
	idleRecord(t, resumed, "readmitted")
	if err := resumed.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(idleBytes(t, path), prefix) {
		t.Fatal("readmission changed the owner's bytes")
	}
	requireOneSequenceInFileOrder(t, path, []string{"readmitted"})
}

func TestHeaderFailureKeepsJoinedTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "joined.jsonl")
	var synced []byte
	fs := afterFirstWriteFs{Fs: &syncFaultFS{Fs: afero.NewOsFs(), armed: true}, afterFirstWrite: func() {
		joined := openSharedFileWriter(t, path)
		idleRecord(t, joined, "joined")
		if err := joined.Close(); err != nil {
			t.Fatal(err)
		}
		synced = idleBytes(t, path)
	}}
	if w, err := NewWriterWithFS(fs, path, sharedFileHeader); err == nil {
		_ = w.Close()
		t.Fatal("creator sync unexpectedly succeeded")
	}
	if len(synced) == 0 || !bytes.Equal(synced, idleBytes(t, path)) {
		t.Fatal("failed create lost the joined writer's synced turn")
	}
}

func TestWriterHonorsDeletion(t *testing.T) {
	state := t.TempDir()
	id, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	path := schema.SessionTranscriptPath(state, id)
	w, err := NewWriter(path, Header{SessionID: id})
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := schema.TombstoneSessionMeta(state, id, nil); err != nil {
		t.Fatal(err)
	}
	if resumed, err := OpenWriter(path); !errors.Is(err, schema.ErrSessionDeleted) {
		_ = resumed.Close()
		t.Errorf("resume after deletion: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if created, err := NewWriter(path, Header{SessionID: id}); !errors.Is(err, schema.ErrSessionDeleted) {
		_ = created.Close()
		t.Errorf("recreate after deletion: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted history reappeared: %v", err)
	}
}

func TestIdleConflictingProcess(t *testing.T) {
	id := sharedFileHeader.SessionID
	if flag.Arg(0) == "idle-compete" {
		w, _, err := OpenWriterForSession(flag.Arg(1), id)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		idleRecord(t, w, "other")
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return
	}
	w, path := newRecordWriter(t)
	defer w.Close()
	second, _, err := OpenWriterForSession(path, id)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	initial := idleBytes(t, path)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	compete := func() {
		t.Helper()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestIdleConflictingProcess$", "--", "idle-compete", path)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("second process: %v: %s", err, out)
		}
	}
	compete()
	prior := idleBytes(t, path)
	if r, err := second.Record(steeringTurn("local"), RecordOptions{Door: DoorBuffered}); err != nil || !r.Recorded {
		t.Fatalf("local append: %t %v", r.Recorded, err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(idleBytes(t, path), prior) || !bytes.Equal(prior, initial) {
		t.Fatalf("competing append: initial=%d competing=%d visible=%d", len(initial), len(prior), len(idleBytes(t, path)))
	}
	local := idleBytes(t, path)
	compete()
	if got := idleBytes(t, path); len(got) <= len(local) || !bytes.HasPrefix(got, local) {
		t.Fatalf("retry: local=%d visible=%d", len(local), len(got))
	}
}

// TestIdleArchiveCost runs only with -args -- idle-cost synthetic [smoke].
// Substitute an absolute private directory of disposable copies named
// small.jsonl, medium.jsonl and large.jsonl for synthetic. Never point it at a
// store. Only the copies inside t.TempDir are aged, archived and appended to.
func TestIdleArchiveCost(t *testing.T) {
	if flag.Arg(0) != "idle-cost" {
		t.Skip("opt-in disposable archive cost proof")
	}
	input := flag.Arg(1)
	smoke := flag.NArg() == 3 && flag.Arg(2) == "smoke"
	if input != "synthetic" && !filepath.IsAbs(input) || flag.NArg() != 2 && !smoke {
		t.Fatal("usage: -args -- idle-cost {synthetic|/absolute/private/copies} [smoke]")
	}
	pairs := 30
	if smoke {
		pairs = 1
	}
	t.Logf("%s/%s synthetic=%t pairs_per_band=%d", runtime.GOOS, runtime.GOARCH, input == "synthetic", pairs)
	for _, band := range []struct {
		name      string
		low, high int64
	}{{"small", 1, 1 << 20}, {"medium", 1 << 20, 16 << 20}, {"large", 16 << 20, 64 << 20}} {
		t.Run(band.name, func(t *testing.T) {
			dir := t.TempDir()
			file := filepath.Join(input, band.name+".jsonl")
			if input == "synthetic" {
				file = filepath.Join(dir, "source.jsonl")
				syntheticIdleCost(t, file, band.high-(64<<10))
			}
			f, err := identifier.OpenRegularNoFollow(file)
			checkCost(t, err)
			defer f.Close()
			info, err := f.Stat()
			checkCost(t, err)
			if info.Size() < band.low || info.Size() >= band.high || info.Sys().(*syscall.Stat_t).Nlink != 1 || info.Mode().Perm()&0077 != 0 {
				t.Fatal("need a single-link private file in this band")
			}
			c := idleCost{src: f, size: info.Size(), path: filepath.Join(dir, "trial.jsonl")}
			h := sha256.New()
			scan, err := Scan(t.Context(), io.TeeReader(f, h), DefaultMaxLineBytes, func(_ []byte, e Entry) error {
				c.next = max(c.next, e.Seq+1)
				return nil
			})
			checkCost(t, err)
			if scan.TornTail || scan.Header.SessionID == "" {
				t.Fatal("need a complete native history")
			}
			c.digest, c.session = h.Sum(nil), scan.Header.SessionID
			c.run(t, pairs)
		})
	}
}

// Input errors can contain private values, source paths or transcript text.
func checkCost(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("archive cost operation failed (%T)", err)
	}
}

func syntheticIdleCost(t *testing.T, path string, target int64) {
	at := time.Unix(1700000000, 0).UTC()
	w, err := NewWriter(path, Header{SessionID: "archive-cost", ProfileID: "synthetic", Model: "local", CreatedAt: at})
	checkCost(t, err)
	defer w.Close()
	w.SyncInterval = time.Hour
	rng := rand.New(rand.NewPCG(1, 2))
	for i := 0; w.RecordedLength() < target; i++ {
		w.BeginExecution(fmt.Sprintf("turn_%d", i), false)
		id := fmt.Sprintf("call_%d", i)
		call := llm.Assistant("I'll check the package test timings.")
		call.Content = append(call.Content, llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
			ID: id, Name: "exec_command", Arguments: []byte(`{"command":"go test ./..."}`),
		}})
		var out strings.Builder
		for j := range 480 {
			fmt.Fprintf(&out, "ok\tproject/pkg/%04d\t%d.%03ds\tcoverage: %d.%d%% of statements\n", j, rng.IntN(8), rng.IntN(1000), rng.IntN(100), rng.IntN(10))
		}
		for _, turn := range []schema.Turn{
			{Kind: schema.TurnUserInput, Message: llm.User(fmt.Sprintf("Check test coverage after change %d.", i))},
			{Kind: schema.TurnAssistant, Message: call},
			{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed(id, "exec_command", out.String(), false)},
			{Kind: schema.TurnAssistant, Message: llm.Assistant("All packages passed. Coverage varies by package.")},
			{Kind: schema.TurnCompletion, Completion: &schema.TurnCompletionInfo{Status: schema.TurnCompleted, CompletedAt: at.Add(4 * time.Second)}},
		} {
			turn.Timestamp = at
			at = at.Add(time.Second)
			place := PlaceSession
			if turn.Kind == schema.TurnCompletion {
				place = PlaceCompletion
			}
			_, err := w.Record(turn, RecordOptions{Door: DoorBuffered, Place: place})
			checkCost(t, err)
		}
	}
	checkCost(t, w.Close())
}

type idleCost struct {
	src           *os.File
	size          int64
	path, session string
	next          int
	digest        []byte

	plain, cold   idleTimings
	frames        int
	archiving     bool
	contender     *os.File
	blocked       time.Time
	wait, publish []time.Duration

	original, compressed, restored int64
	peakArchive, peakRestore       int64
	peakDisk, peakHeap             int64
}

type idleTimings struct {
	first, hot, ranges, cached []time.Duration
}

func (c *idleCost) run(t *testing.T, pairs int) {
	// Probe the release reservation on the trial filesystem before writing any
	// data. The later restore stage includes the writes and cannot prove this.
	f, err := os.CreateTemp(filepath.Dir(c.path), "reserve")
	checkCost(t, err)
	checkCost(t, reserveIdleRestore(f, c.size))
	reserved := idleAllocated(t, f.Name())
	if reserved < c.size || idleStat(t, f.Name()).Size() != c.size {
		t.Fatal("restore did not reserve the logical bytes")
	}
	checkCost(t, f.Close())
	checkCost(t, os.Remove(f.Name()))

	// Observe the actual stages before rename. After the archive rename a
	// foreground writer must wait for the directory sync to release its claim.
	testswap.Swap(t, &idlePublicationBarrier, func(_ *os.File, published bool) {
		switch {
		case !published && c.archiving:
			c.compressed = idleAllocated(t, idleStagePath(c.path))
		case !published:
			c.restored = idleAllocated(t, restoreStagePath(c.path))
		case c.archiving:
			c.contender, err = openTranscriptAppendFile(c.path)
			checkCost(t, err)
			c.blocked = time.Now()
			if !errors.Is(shareTranscript(c.contender, true), syscall.EWOULDBLOCK) {
				t.Fatal("writer did not encounter the publication lock")
			}
		}
	})
	runtime.GC()
	baseHeap, baseFD := idleHeap(), idleDescriptors(t)
	var delta []time.Duration
	for i := range pairs {
		// Alternate which side pays any first-use effects. Subtract within
		// each pair before sorting, never subtract the two percentiles.
		c.trial(t, i%2 == 0)
		c.trial(t, i%2 != 0)
		delta = append(delta, c.cold.first[i]-c.plain.first[i])
		if growth := idleDescriptors(t) - baseFD; growth != 0 {
			t.Fatalf("pair %d: descriptor growth %+d", i+1, growth)
		}
	}
	runtime.GC()
	retained := idleHeap() - baseHeap
	p95 := func(ds []time.Duration) time.Duration {
		slices.Sort(ds)
		return ds[(95*len(ds)-1)/100]
	}
	added, worst := p95(delta), slices.Max(delta)
	withinLatency := added <= 500*time.Millisecond && worst <= time.Second
	t.Logf("verified_pairs=%d logical_B=%d frames=%d first_p95_plain/cold=%v/%v added_p95=%v worst=%v enough_pairs=%t latency_within_limits=%t",
		pairs, c.size, c.frames, p95(c.plain.first), p95(c.cold.first), added, worst, pairs >= 30, withinLatency)
	t.Logf("p95_plain/cold hot_sync=%v/%v open_range=%v/%v cached_range=%v/%v publish=%v writer_wait=%v",
		p95(c.plain.hot), p95(c.cold.hot), p95(c.plain.ranges), p95(c.cold.ranges), p95(c.plain.cached), p95(c.cold.cached), p95(c.publish), p95(c.wait))
	t.Logf("bytes plain=%d archive_stage=%d restore_stage=%d reserved=%d peak_pinned=%d sampled_worker_heap_delta=%d within_128MiB=%t post_gc_heap_delta=%+d fd_delta=0",
		c.original, c.peakArchive, c.peakRestore, reserved, c.peakDisk, c.peakHeap, c.peakHeap <= 128<<20, retained)
	if pairs >= 30 && (!withinLatency || c.peakHeap > 128<<20) {
		t.Fatal("archive cost exceeds the release budget")
	}
}

func idleDescriptors(t *testing.T) int {
	fds, err := os.ReadDir("/dev/fd")
	checkCost(t, err)
	return len(fds)
}

func idleAllocated(t *testing.T, path string) int64 {
	return idleStat(t, path).Sys().(*syscall.Stat_t).Blocks * 512
}

func idleHeap() int64 {
	s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(s)
	return int64(s[0].Value.Uint64())
}

func (c *idleCost) archive(t *testing.T) {
	// Sample Go heap only during ArchiveIdle, outside foreground timings.
	// This is a sampled high-water mark, not a process RSS bound.
	runtime.GC()
	base := idleHeap()
	stop, peak := make(chan struct{}), make(chan int64)
	go func() {
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		var high int64
		for {
			high = max(high, idleHeap()-base)
			select {
			case <-tick.C:
			case <-stop:
				peak <- max(high, idleHeap()-base)
				return
			}
		}
	}()
	defer func() {
		close(stop)
		c.peakHeap = max(c.peakHeap, <-peak)
	}()
	c.archiving = true
	changed, err := new(IdleBatch).ArchiveIdle(t.Context(), c.path, c.session, time.Now().Add(-time.Hour), func(publish func() error) error {
		start := time.Now()
		err := publish()
		c.publish = append(c.publish, time.Since(start))
		return err
	})
	c.archiving = false
	checkCost(t, err)
	if !changed || c.contender == nil {
		t.Fatal("need an eligible history with a smaller archived allocation")
	}
	checkCost(t, shareTranscript(c.contender, true))
	c.wait = append(c.wait, time.Since(c.blocked))
	checkCost(t, c.contender.Close())
	c.contender = nil
}

func (c *idleCost) trial(t *testing.T, cold bool) {
	f, err := os.OpenFile(c.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	checkCost(t, err)
	_, err = io.CopyN(f, io.NewSectionReader(c.src, 0, c.size), c.size)
	checkCost(t, err)
	checkCost(t, f.Sync())
	checkCost(t, f.Close())
	ageIdleFile(t, c.path)
	side := &c.plain
	var old History
	if cold {
		side = &c.cold
		old, err = OpenHistory(c.path)
		checkCost(t, err)
		c.original = idleAllocated(t, c.path)
		c.archive(t)
	}
	// Cold means a fresh reader and decoder, not a flushed OS page cache.
	size := min(4096, c.size)
	off := min(c.size/2, archiveFrameSize) - size/2
	want, got := make([]byte, size), make([]byte, size)
	_, err = c.src.ReadAt(want, off)
	checkCost(t, err)
	start := time.Now()
	pinned, err := OpenHistory(c.path)
	checkCost(t, err)
	_, err = pinned.ReadAt(got, off)
	side.ranges = append(side.ranges, time.Since(start))
	checkCost(t, err)
	if !bytes.Equal(got, want) {
		t.Fatal("range mismatch")
	}
	// The last half of the range remains in the reader's single-frame cache.
	for range 4 {
		clear(got)
		start = time.Now()
		_, err = pinned.ReadAt(got[size/2:], off+size/2)
		side.cached = append(side.cached, time.Since(start))
		checkCost(t, err)
		if !bytes.Equal(got[size/2:], want[size/2:]) {
			t.Fatal("cached range mismatch")
		}
	}
	a, ok := pinned.(*archivedHistory)
	if ok != cold {
		t.Fatalf("expected archived=%t before reopen", cold)
	}
	suffix := c.append(t, side)
	if cold {
		// Both retired generations are still pinned during restoration.
		c.peakArchive = max(c.peakArchive, c.compressed)
		c.peakRestore = max(c.peakRestore, c.restored)
		c.peakDisk = max(c.peakDisk, c.original+c.compressed+max(c.restored, idleAllocated(t, c.path)))
		c.verify(t, old, "")
		c.verify(t, pinned, "")
		src, _, _ := a.Outer()
		reader := src.(*archiveReader)
		c.frames = len(reader.frames)
		if archiveFrameSize != 4<<20 || int64(c.frames) != (c.size+archiveFrameSize-1)/archiveFrameSize || reader.decoder != nil || reader.block != nil || reader.compressed != nil {
			t.Fatal("frame bound or decoder release failed")
		}
	} else {
		c.verify(t, pinned, suffix)
	}
	current, err := OpenHistory(c.path)
	checkCost(t, err)
	if _, ok := current.(*os.File); !ok {
		t.Fatal("reopened append generation is not plain")
	}
	c.verify(t, current, suffix)
	checkCost(t, os.Remove(c.path))
}

func (c *idleCost) append(t *testing.T, side *idleTimings) string {
	turn := schema.Turn{Kind: schema.TurnUserInput, Timestamp: time.Unix(1800000000, 0).UTC(), Message: llm.User("Run the checks again.")}
	var suffix strings.Builder
	runtime.GC()
	start := time.Now()
	w, _, err := OpenWriterForSession(c.path, c.session)
	checkCost(t, err)
	defer w.Close()
	for i := range 5 {
		if i != 0 {
			start = time.Now()
		}
		r, err := w.Record(turn, RecordOptions{Door: DoorSynced})
		elapsed := time.Since(start)
		checkCost(t, err)
		if !r.Recorded || r.Seq != c.next+i || r.Offset != c.size+int64(suffix.Len()) {
			t.Fatal("unexpected durable append sequence or position")
		}
		suffix.WriteString(corpusLine(t, c.next+i, turn))
		if i == 0 {
			side.first = append(side.first, elapsed)
		} else {
			side.hot = append(side.hot, elapsed)
		}
	}
	checkCost(t, w.Close())
	return suffix.String()
}

func (c *idleCost) verify(t *testing.T, hst History, suffix string) {
	h := sha256.New()
	_, err := io.CopyN(h, hst, c.size)
	checkCost(t, err)
	tail, err := io.ReadAll(hst)
	checkCost(t, err)
	checkCost(t, hst.Close())
	if !bytes.Equal(h.Sum(nil), c.digest) || string(tail) != suffix {
		t.Fatal("logical prefix digest or appended bytes mismatch")
	}
}

func TestIdleHistoricalV2(t *testing.T) {
	t.Parallel()
	// A pre-flag entry and Scan's sparse entry precede the marked entries.
	// The older steering IDs do not imply persisted turn placement.
	w, path := newRecordWriter(t)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	paste := corpusTurn(schema.TurnUserInput, machineryBlock)
	appendRawOS(t, path, []byte(corpusLinePreFlag(t, 0, paste)+scanEntryLine+"\n"))
	w = openSharedFileWriter(t, path)
	recordPlaced(t, w, paste, PlaceVerbatim)
	steer := steeringTurn(strings.Repeat("s", 128<<10))
	steer.OwningTurnID, steer.StableTurnID = "turn_m1", "turn_m2"
	recordPlaced(t, w, steer, PlaceVerbatim)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// Only the unmarked entry infers machinery from the block's text.
	inferred := paste
	inferred.Message = llm.UserMachinery(machineryBlock)
	want := []Entry{
		{Kind: "entry", Seq: 0, Turn: inferred},
		{Kind: "entry", Seq: 1},
		{Kind: "entry", Seq: 2, MachineryFlagged: true, Turn: paste},
		{Kind: "entry", Seq: 3, MachineryFlagged: true, Turn: steer},
	}
	plain := idleBytes(t, path)
	entries := readSharedFileEntries(t, path)
	if !bytes.Contains(plain, []byte(`"format_version":2`)) || !reflect.DeepEqual(entries, want) {
		t.Fatal("plain replay did not preserve the four semantic v2 entries")
	}
	for i, entry := range entries {
		if entry.Turn.Format != 0 || entry.Turn.TurnID != "" || entry.Turn.TurnKind != "" {
			t.Fatalf("entry %d unexpectedly carries persisted turn identity", i)
		}
	}

	ageIdleFile(t, path)
	requireIdleConversion(t, path, true)
	cold := idleLogicalBytes(t, path)
	if idleStat(t, path).Size() >= int64(len(plain)) || !bytes.Equal(cold, plain) {
		t.Fatal("archive did not preserve original JSONL bytes")
	}
	var archived Entries
	if err := archived.ReadAppended(bytes.NewReader(cold)); err != nil {
		t.Fatal(err)
	}
	if archived.End() != int64(len(plain)) || !reflect.DeepEqual(archived.Retained(), entries) {
		t.Fatal("archived replay differs from plain replay")
	}

	w, restored, err := OpenWriterForSession(path, sharedFileHeader.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if !bytes.Equal(idleBytes(t, path), plain) || !reflect.DeepEqual(restored, entries) {
		t.Fatal("restored history differs from plain history")
	}
	r, err := w.Record(steeringTurn("late"), RecordOptions{Door: DoorSynced, Place: PlaceSession})
	if err != nil || !r.Recorded || r.Offset != int64(len(plain)) || r.Seq != len(entries) || r.Ordinal != uint64(len(entries)) ||
		r.Turn.Format != schema.TurnFormatIdentity || r.Turn.TurnID == "" {
		t.Fatalf("append after legacy prefix: %+v, %v", r, err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	final := idleBytes(t, path)
	want = append(want, Entry{Kind: "entry", MachineryFlagged: true, Seq: r.Seq, Turn: r.Turn})
	if !bytes.HasPrefix(final, plain) || int64(len(final)) != r.Offset+r.Length || !reflect.DeepEqual(readSharedFileEntries(t, path), want) {
		t.Fatal("append changed the legacy prefix or failed to replay exactly once")
	}
}

func TestIdleHistoricalDeclines(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, old, replacement string
		line                   int
		unsupported            bool
	}{
		{"v1", `"format_version":2`, `"format_version":1`, 1, true},
		{"unknown turn field", `"turn":{`, `"turn":{"unknown":true,`, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, plain := idleProcessFixture(t)
			original := bytes.Replace(plain, []byte(tc.old), []byte(tc.replacement), 1)
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			ageIdleFile(t, path)
			before := idleStat(t, path)
			changed, err := new(IdleBatch).ArchiveIdle(t.Context(), path, sharedFileHeader.SessionID, time.Now(), publishIdle)
			var at *LineError
			if changed || !errors.As(err, &at) || at.Line != tc.line || errors.Is(err, ErrUnsupportedFormat) != tc.unsupported {
				t.Fatalf("changed=%t, expected rejection on line %d: %v", changed, tc.line, err)
			}
			if !os.SameFile(before, idleStat(t, path)) || !bytes.Equal(idleBytes(t, path), original) {
				t.Fatal("declined history was replaced or modified")
			}
		})
	}
}

func metadataFile(t *testing.T, dir string) *os.File {
	t.Helper()
	f, err := os.CreateTemp(dir, "metadata-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func reopenMetadataFile(t *testing.T, f *os.File) *os.File {
	t.Helper()
	r, err := os.Open(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func metadataStat(t *testing.T, f *os.File) os.FileInfo {
	t.Helper()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func TestIdleMetadataPreservesNativeAttributes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src, dst := metadataFile(t, dir), metadataFile(t, dir)
	if err := src.Chmod(0640); err != nil {
		t.Fatal(err)
	}
	attrs := map[string][]byte{"user.empty": {}, "user.binary": {0, 255, 1, 0}}
	for k, v := range attrs {
		if err := unix.Setxattr(src.Name(), k, v, 0); err != nil {
			t.Fatal(err)
		}
	}
	mtime := time.Unix(1700000000, 123456789)
	if err := os.Chtimes(src.Name(), mtime, mtime); err != nil {
		t.Fatal(err)
	}
	want := metadataStat(t, src)
	if _, err := dst.WriteString("different representation"); err != nil {
		t.Fatal(err)
	}
	if err := CopyReplacementMetadata(src, dst, want); err != nil {
		t.Fatal(err)
	}
	if err := verifyIdleMetadata(reopenMetadataFile(t, src), reopenMetadataFile(t, dst), want); err != nil {
		t.Fatal(err)
	}
	got := metadataStat(t, dst)
	a, b := want.Sys().(*syscall.Stat_t), got.Sys().(*syscall.Stat_t)
	if a.Uid != b.Uid || a.Gid != b.Gid || got.Mode() != want.Mode() || !got.ModTime().Equal(want.ModTime()) {
		t.Errorf("got %d:%d %v %v, want %d:%d %v %v", b.Uid, b.Gid, got.Mode(), got.ModTime(), a.Uid, a.Gid, want.Mode(), want.ModTime())
	}
	for k, v := range attrs {
		var buf [16]byte
		if n, err := unix.Getxattr(dst.Name(), k, buf[:]); err != nil || !bytes.Equal(buf[:n], v) {
			t.Errorf("%s: n=%d bytes=%x err=%v", k, n, buf, err)
		}
	}
}

func TestIdleMetadataRevalidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*os.File) error
	}{
		{"mode", func(f *os.File) error { return f.Chmod(0644) }},
		{"mtime", func(f *os.File) error { return os.Chtimes(f.Name(), time.Time{}, time.Unix(10, 1)) }},
		{"missing", func(f *os.File) error { return unix.Removexattr(f.Name(), "user.test") }},
		{"changed", func(f *os.File) error { return unix.Setxattr(f.Name(), "user.test", []byte{1}, 0) }},
		{"extra", func(f *os.File) error { return unix.Setxattr(f.Name(), "user.extra", nil, 0) }},
		{"link", func(f *os.File) error { return os.Link(f.Name(), f.Name()+"-link") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			src, dst := metadataFile(t, dir), metadataFile(t, dir)
			if err := unix.Setxattr(src.Name(), "user.test", nil, 0); err != nil {
				t.Fatal(err)
			}
			info := metadataStat(t, src)
			if err := prepareIdleMetadata(src, dst, info); err != nil {
				t.Fatal(err)
			}
			if err := finishIdleMetadata(dst, info); err != nil {
				t.Fatal(err)
			}
			if err := tc.mutate(dst); err != nil {
				t.Fatal(err)
			}
			if err := verifyIdleMetadata(src, dst, info); err == nil || errors.Is(err, errArchiveSourceChanged) {
				t.Errorf("stage verification: %v", err)
			}
			if err := src.Truncate(1); err != nil {
				t.Fatal(err)
			}
			if err := verifyIdleMetadata(src, dst, info); !errors.Is(err, errArchiveSourceChanged) {
				t.Errorf("stale source: %v", err)
			}
		})
	}
}

func TestIdleMetadataRefusesUnsupportedPolicy(t *testing.T) {
	acl := []string{"setfacl", "-m", "u:65534:r--"}
	inherit := []string{"setfacl", "-m", "d:u:65534:r--"}
	flags := []string{"chattr", "+d"}
	if runtime.GOOS == "darwin" {
		acl = []string{"chmod", "+a", "everyone allow read"}
		inherit = []string{"chmod", "+a", "everyone allow read,file_inherit"}
		flags = []string{"chflags", "hidden"}
	}
	for _, tc := range []struct {
		name      string
		args      []string
		inherited bool
	}{
		{name: "source ACL", args: acl},
		{name: "source flags", args: flags},
		{name: "source mode", args: []string{"chmod", "+t"}},
		{name: "stage inherits ACL", args: inherit, inherited: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := exec.LookPath(tc.args[0]); err != nil {
				t.Skip(err)
			}
			dir := t.TempDir()
			src := metadataFile(t, dir)
			target := src.Name()
			if tc.inherited {
				target = dir
			}
			if out, err := exec.CommandContext(t.Context(), tc.args[0], append(tc.args[1:], target)...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %v: %s", tc.args, err, out)
			}
			dst := metadataFile(t, dir)
			wantSourceRefusal := !tc.inherited
			err := prepareIdleMetadata(src, dst, metadataStat(t, src))
			if !errors.Is(err, errors.ErrUnsupported) || errors.Is(err, ErrIdleSourceMetadata) != wantSourceRefusal {
				t.Fatalf("unsupported policy: %v", err)
			}

			protected := src
			if tc.inherited {
				protected = dst // The new file inherited the directory's ACL.
			}
			neighbor, plain := idleProcessFixture(t)
			// A scan would reach the malformed final record and return a LineError.
			original := append(bytes.Clone(plain), '!', '\n')
			if _, err := protected.Write(original); err != nil {
				t.Fatal(err)
			}
			path := protected.Name()
			ageIdleFile(t, path)
			var batch IdleBatch
			published, err := batch.ArchiveIdle(t.Context(), path, sharedFileHeader.SessionID, time.Now(), publishIdle)
			if published || !errors.Is(err, ErrIdleSourceMetadata) {
				t.Fatalf("protected history: published=%t err=%v", published, err)
			}
			if !os.SameFile(metadataStat(t, protected), idleStat(t, path)) || !bytes.Equal(idleBytes(t, path), original) {
				t.Fatal("modified protected history")
			}
			published, err = batch.ArchiveIdle(t.Context(), neighbor, sharedFileHeader.SessionID, time.Now(), publishIdle)
			if !published || err != nil || !bytes.Equal(idleLogicalBytes(t, neighbor), plain) {
				t.Fatalf("eligible neighbor: published=%t err=%v", published, err)
			}
		})
	}
}

func TestIdleMetadataRefusesExistingStageAttributes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	src, dst := metadataFile(t, dir), metadataFile(t, dir)
	if err := unix.Setxattr(dst.Name(), "user.inherited", nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := prepareIdleMetadata(src, dst, metadataStat(t, src)); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("inherited attributes: %v", err)
	}
}

func TestIdleMetadataRestoreReservation(t *testing.T) {
	t.Parallel()
	f := metadataFile(t, t.TempDir())
	const size = 128<<10 + 1
	if err := reserveIdleRestore(reopenMetadataFile(t, f), size); err == nil || metadataStat(t, f).Size() != 0 {
		t.Fatalf("read-only reservation: %v", err)
	}
	if err := reserveIdleRestore(f, size); err != nil {
		t.Fatal(err)
	}
	info := metadataStat(t, f)
	if allocated := info.Sys().(*syscall.Stat_t).Blocks * 512; allocated < size || info.Size() != size {
		t.Fatalf("allocated %d bytes for %d, logical size %d", allocated, size, info.Size())
	}
	if offset, err := f.Seek(0, io.SeekCurrent); err != nil || offset != 0 {
		t.Fatalf("restore starts at %d: %v", offset, err)
	}
}

func TestIdleProcessPublisher(t *testing.T) {
	op, path, phase := flag.Arg(0), flag.Arg(1), flag.Arg(2)
	if op != "idle-convert" && op != "idle-restore" {
		return
	}
	testswap.Swap(t, &idlePublicationBarrier, func(dir *os.File, published bool) {
		if published == (phase != "before") {
			pauseIdleProcess(t)
			if phase == "deny" {
				if err := dir.Close(); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
	var err error
	if op == "idle-convert" {
		var published bool
		published, err = new(IdleBatch).ArchiveIdle(t.Context(), path, sharedFileHeader.SessionID, time.Now(), publishIdle)
		if !published {
			t.Fatalf("conversion did not publish: %v", err)
		}
	} else {
		var w *Writer
		w, _, err = OpenWriterForSession(path, sharedFileHeader.SessionID)
		if w != nil {
			_ = w.Close()
			t.Fatal("writer returned before directory sync")
		}
	}
	if phase != "deny" || !errors.Is(err, fsatomic.ErrPublished) || !errors.Is(err, os.ErrClosed) {
		t.Fatalf("unexpected publication result: %v", err)
	}
}

// The child reports the publication boundary on stdout and
// blocks on stdin until the parent releases it or kills the process.
func startIdleProcess(t *testing.T, op, path, phase string) func() {
	t.Helper()
	test := "TestIdleProcessPublisher"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+test+"$", "--", "idle-"+op, path, phase)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	})
	var ready [1]byte
	if _, err := io.ReadFull(stdout, ready[:]); err != nil || ready[0] != 1 {
		out, _ := io.ReadAll(stdout)
		t.Fatalf("%s missed %s barrier: %v, %v: %s%s", op, phase, err, cmd.Wait(), ready[:], out)
	}
	return func() {
		t.Helper()
		if phase == "before" || phase == "after" {
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err == nil || cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL || ctx.Err() != nil {
				t.Fatalf("expected SIGKILL: %v, context: %v", err, ctx.Err())
			}
			return
		}
		if _, err := stdin.Write([]byte{1}); err != nil {
			t.Fatal(err)
		}
		out, err := io.ReadAll(stdout)
		if waitErr := cmd.Wait(); err != nil || waitErr != nil {
			t.Fatalf("%s: %v, %v: %s", op, err, waitErr, out)
		}
	}
}
func requireLateAppend(t *testing.T, got, plain []byte) {
	t.Helper()
	var entries []Entry
	result, err := Scan(t.Context(), bytes.NewReader(got), 0, func(_ []byte, entry Entry) error {
		entries = append(entries, entry)
		return nil
	})
	if err != nil || result.TornTail || !bytes.HasPrefix(got, plain) || len(entries) != 2 || entries[1].Seq != 1 || entries[1].Turn.Message.Text() != "late" {
		t.Fatalf("want original bytes and one late entry: got %d entries, torn=%t, %v", len(entries), result.TornTail, err)
	}
}

func TestIdleProcessRestoreFileLimit(t *testing.T) {
	if flag.Arg(0) == "idle-limited" {
		// Only this child has a low file ceiling. Do not fill the shared disk.
		signal.Ignore(syscall.SIGXFSZ)
		if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 4096, Max: 4096}); err != nil {
			t.Fatal(err)
		}
		w, _, err := OpenWriterForSession(flag.Arg(1), sharedFileHeader.SessionID)
		if w != nil || !errors.Is(err, syscall.EFBIG) {
			t.Fatalf("writer admitted=%v, restore error=%v", w != nil, err)
		}
		return
	}
	path, plain := idleProcessFixture(t)
	requireIdleConversion(t, path, true)
	cold := idleStat(t, path)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestIdleProcessRestoreFileLimit$", "--", "idle-limited", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("limited restore: %v: %s", err, out)
	}
	requireIdleRestoreRetry(t, path, cold, plain)
}

func requireIdleRestoreRetry(t *testing.T, path string, cold os.FileInfo, plain []byte) {
	t.Helper()
	if !os.SameFile(cold, idleStat(t, path)) || !bytes.Equal(idleLogicalBytes(t, path), plain) {
		t.Fatal("limited restore changed the archive")
	}
	if _, err := os.Lstat(restoreStagePath(path)); !os.IsNotExist(err) {
		t.Fatalf("incomplete stage: %v", err)
	}
	w := openSharedFileWriter(t, path)
	idleRecord(t, w, "late")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	requireLateAppend(t, idleLogicalBytes(t, path), plain)
}

func TestIdleProcessPublication(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"convert", "restore"} {
		for _, phase := range []string{"before", "after", "deny"} {
			t.Run(op+"/"+phase, func(t *testing.T) {
				if phase == "deny" && os.Geteuid() == 0 {
					t.Skip("root can open the unreadable directory")
				}
				path, plain := idleProcessFixture(t)
				if op == "restore" {
					requireIdleConversion(t, path, true)
				}
				finish := startIdleProcess(t, op, path, phase)
				if release, err := GuardRemoval(path); !errors.Is(err, syscall.EWOULDBLOCK) {
					if release != nil {
						release()
					}
					t.Fatalf("removal admitted at %s: %v", phase, err)
				}
				current, err := os.Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer current.Close()
				if err := syscall.Flock(int(current.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
					t.Fatalf("canonical inode not fenced at %s: %v", phase, err)
				}
				dir := filepath.Dir(path)
				if phase == "deny" {
					if err := os.Chmod(dir, 0300); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
				}
				finish()
				stage := idleStagePath(path)
				if op == "restore" {
					stage = restoreStagePath(path)
				}
				_, err = os.Lstat(stage)
				if phase == "before" && err != nil || phase != "before" && !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("stage after %s: %v", phase, err)
				}
				wantPlain := (op == "convert") == (phase == "before")
				if bytes.Equal(idleBytes(t, path), plain) != wantPlain || !bytes.Equal(idleLogicalBytes(t, path), plain) {
					t.Fatal("unexpected canonical generation or logical bytes")
				}
				if phase == "deny" {
					w, _, err := OpenWriterForSession(path, sharedFileHeader.SessionID)
					if w != nil || !errors.Is(err, os.ErrPermission) {
						t.Fatalf("writer admitted before directory sync: %v", err)
					}
					if err := os.Chmod(dir, 0700); err != nil {
						t.Fatal(err)
					}
				}
				w := openSharedFileWriter(t, path)
				idleRecord(t, w, "late")
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				if op == "convert" && phase == "before" {
					// The interrupted conversion stage predates this append.
					ageIdleFile(t, path)
					requireIdleConversion(t, path, true)
				}
				if _, err := os.Lstat(stage); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("abandoned stage: %v", err)
				}
				requireLateAppend(t, idleLogicalBytes(t, path), plain)
			})
		}
	}
}
func pauseIdleProcess(t *testing.T) {
	t.Helper()
	if _, err := os.Stdout.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	var release [1]byte
	if _, err := io.ReadFull(os.Stdin, release[:]); err != nil {
		t.Fatal(err)
	}
}

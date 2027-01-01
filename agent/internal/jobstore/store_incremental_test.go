package jobstore

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/provenance"
)

func freshFullRead(t *testing.T, path string) []Event {
	t.Helper()
	fresh, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("open fresh store: %v", err)
	}
	defer func() {
		if err := fresh.Close(); err != nil {
			t.Fatalf("close fresh store: %v", err)
		}
	}()
	events, err := fresh.LoadEvents()
	if err != nil {
		t.Fatalf("fresh LoadEvents: %v", err)
	}
	return events
}

// requireIncrementalMatchesFullReread asserts the cursor-backed store agrees
// with a fresh full reread on the raw events and on every fold the store
// exposes.
func requireIncrementalMatchesFullReread(t *testing.T, s *Store, path, when string) {
	t.Helper()
	got, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("%s: LoadEvents: %v", when, err)
	}
	want := freshFullRead(t, path)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: incremental events differ from full reread:\n got %d events\nwant %d events\n got %+v\nwant %+v",
			when, len(got), len(want), got, want)
	}
	loaded, err := s.Load()
	if err != nil {
		t.Fatalf("%s: Load: %v", when, err)
	}
	if wantFold := Fold(want); !reflect.DeepEqual(loaded, wantFold) {
		t.Fatalf("%s: Load differs from a fold of the full reread", when)
	}
	if !reflect.DeepEqual(Fold(got), Fold(want)) {
		t.Fatalf("%s: Fold differs between incremental and full reread", when)
	}
	if !reflect.DeepEqual(FoldOrdered(got), FoldOrdered(want)) {
		t.Fatalf("%s: FoldOrdered differs between incremental and full reread", when)
	}
	if !reflect.DeepEqual(FoldWatches(got), FoldWatches(want)) {
		t.Fatalf("%s: FoldWatches differs between incremental and full reread", when)
	}
	if !reflect.DeepEqual(FoldWatchSends(got), FoldWatchSends(want)) {
		t.Fatalf("%s: FoldWatchSends differs between incremental and full reread", when)
	}
}

// TestStoreIncrementalReloadMatchesFullReread interleaves appends, batches and
// loads pseudo-randomly (fixed seeds, so a failure reproduces exactly) and
// checks after every step that the cursor-backed store still reports exactly
// what a fresh full reread does.
func TestStoreIncrementalReloadMatchesFullReread(t *testing.T) {
	t.Parallel()
	for _, seed := range []int64{1, 2, 3} {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(seed))
			path := filepath.Join(t.TempDir(), "jobs.jsonl")
			s, err := OpenNoSync(path)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer func() {
				if err := s.Close(); err != nil {
					t.Fatalf("close: %v", err)
				}
			}()
			requireIncrementalMatchesFullReread(t, s, path, "empty log")
			next := 0
			for step := range 30 {
				switch rng.Intn(4) {
				case 0:
					if err := s.Append(incrementalTestEvent(next)); err != nil {
						t.Fatalf("step %d: append: %v", step, err)
					}
					next++
				case 1:
					n := rng.Intn(4) + 1
					batch := make([]Event, 0, n)
					for range n {
						batch = append(batch, incrementalTestEvent(next))
						next++
					}
					if err := s.AppendBatch(batch); err != nil {
						t.Fatalf("step %d: append batch: %v", step, err)
					}
				default:
					// A bare load with no intervening append must also agree.
				}
				requireIncrementalMatchesFullReread(t, s, path, fmt.Sprintf("step %d", step))
			}
		})
	}
}

// TestStoreIncrementalReloadSeesOutOfBandRewrite pins the coherence rule that
// makes the cursor safe: the file on disk is the truth. A writer outside this
// Store — the agent tests rewrite jobs.jsonl in place to simulate corrupt
// durable state — must be visible on the next load, whether the rewrite grew,
// shrank, or kept the file's length — and whether or not the store appends to
// the rewritten log before anyone reloads it. That second ordering is the one
// with teeth: an append moves the file's length and mtime forward, so a store
// that only compared the file against its own last write would take the foreign
// rewrite for its own history and serve the pre-rewrite prefix forever.
func TestStoreIncrementalReloadSeesOutOfBandRewrite(t *testing.T) {
	t.Parallel()
	rewrites := map[string]func(events []Event) []Event{
		"grow": func(events []Event) []Event {
			events[0].Task = strings.Repeat("longer-task", 20)
			return events
		},
		"shrink": func(events []Event) []Event {
			return events[:1]
		},
		// Same total length, different bytes: only the file's modification time
		// distinguishes this rewrite from no rewrite at all.
		"same-length-body": func(events []Event) []Event {
			events[0].JobID = "job_X"
			events[0].OwnerSessionID = "ses_other"
			return events
		},
		"drop-tail": func(events []Event) []Event {
			return events[:len(events)-1]
		},
	}
	for name, rewrite := range rewrites {
		for _, loadBeforeAppend := range []bool{true, false} {
			order := "reload-then-append"
			if !loadBeforeAppend {
				order = "append-then-reload"
			}
			t.Run(name+"/"+order, func(t *testing.T) {
				t.Parallel()
				path := filepath.Join(t.TempDir(), "jobs.jsonl")
				s, err := OpenNoSync(path)
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				defer func() { _ = s.Close() }()
				seed := make([]Event, 0, 6)
				for i := range 6 {
					seed = append(seed, incrementalTestEvent(i))
				}
				if err := s.AppendBatch(seed); err != nil {
					t.Fatalf("append batch: %v", err)
				}
				// Prime the cursor, then rewrite the log behind the store's back.
				requireIncrementalMatchesFullReread(t, s, path, "primed")
				events := freshFullRead(t, path)
				rewriteLog(t, path, rewrite(events))
				if loadBeforeAppend {
					requireIncrementalMatchesFullReread(t, s, path, "after rewrite")
				}
				if err := s.Append(incrementalTestEvent(99)); err != nil {
					t.Fatalf("append after rewrite: %v", err)
				}
				requireIncrementalMatchesFullReread(t, s, path, "after append following rewrite")
			})
		}
	}
}

// rewriteLog replaces jobs.jsonl wholesale, the way the agent-package test
// helpers do, keeping each event's own seq so the log stays well-formed.
func rewriteLog(t *testing.T, path string, events []Event) {
	t.Helper()
	var b strings.Builder
	for _, e := range events {
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("marshal event: %v", err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	// A distinct mtime is what tells the store the bytes are not its own. The
	// write usually supplies it, but filesystem timestamps are coarser than this
	// test is fast: a rewrite landing in the same clock tick as the store's last
	// append is the documented same-size-same-mtime boundary
	// (TestStoreCursorSameSizeSameMTimeRewriteIsTheDocumentedBoundary), not the
	// out-of-band write these tests mean to stage. Bump the mtime until it
	// resolves.
	before, statErr := os.Stat(path)
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("rewrite log: %v", err)
	}
	if statErr != nil {
		return
	}
	for delta := time.Millisecond; ; delta *= 2 {
		after, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat rewritten log: %v", err)
		}
		if !after.ModTime().Equal(before.ModTime()) {
			return
		}
		if err := os.Chtimes(path, time.Time{}, before.ModTime().Add(delta)); err != nil {
			t.Fatalf("bump rewritten log mtime: %v", err)
		}
	}
}

// TestStoreIncrementalReloadSeesDeletedLog covers the file vanishing under a
// primed cursor: the store reports the empty log the disk now holds, and
// recovers when the file comes back.
func TestStoreIncrementalReloadSeesDeletedLog(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.Append(incrementalTestEvent(0)); err != nil {
		t.Fatalf("append: %v", err)
	}
	if got, err := s.LoadEvents(); err != nil || len(got) != 1 {
		t.Fatalf("primed load: got %d events, err %v", len(got), err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove log: %v", err)
	}
	got, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("load after delete: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("load after delete: got %d events, want 0", len(got))
	}
	rewriteLog(t, path, []Event{incrementalTestEvent(1)})
	requireIncrementalMatchesFullReread(t, s, path, "after recreate")
}

// TestStoreIncrementalReloadTornTrailingLine drives the torn-write path with a
// primed cursor: a partial trailing line appended out of band is recovered
// exactly as it is on a cold open, and the cursor never commits an
// unterminated line.
func TestStoreIncrementalReloadTornTrailingLine(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.AppendBatch([]Event{incrementalTestEvent(0), incrementalTestEvent(1)}); err != nil {
		t.Fatalf("append batch: %v", err)
	}
	requireIncrementalMatchesFullReread(t, s, path, "primed")

	// Tear a third line: a syntactically incomplete, unterminated JSON object.
	line, err := json.Marshal(incrementalTestEvent(2))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open for tear: %v", err)
	}
	if _, err := f.Write(line[:len(line)/2]); err != nil {
		t.Fatalf("write torn line: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close torn: %v", err)
	}

	got, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("load after tear: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("load after tear: got %d events, want the 2 durable ones", len(got))
	}
	// Recovery truncated the torn tail, so a later append lands cleanly and the
	// cursor agrees with a cold read.
	if err := s.Append(incrementalTestEvent(3)); err != nil {
		t.Fatalf("append after tear: %v", err)
	}
	requireIncrementalMatchesFullReread(t, s, path, "after append following tear")
}

// TestStoreIncrementalReloadIndependentSnapshots pins the other half of the
// cursor's contract: each load hands back its own objects. A caller that
// mutates a loaded event or record must not change what the next load reports.
func TestStoreIncrementalReloadIndependentSnapshots(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()
	for i := range 6 {
		if err := s.Append(incrementalTestEvent(i)); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	load := func() (jobs map[string]*JobRecord, watches map[string]*WatchRecord, sends WatchSendRecord) {
		t.Helper()
		var errs [3]error
		jobs, errs[0] = s.Load()
		watches, errs[1] = s.LoadWatches()
		sends, errs[2] = s.LoadWatchSends()
		if err := errors.Join(errs[:]...); err != nil {
			t.Fatal(err)
		}
		return jobs, watches, sends
	}

	jobs, watches, sends := load()
	if len(jobs) == 0 || len(watches) == 0 || len(sends.Pending) == 0 {
		t.Fatalf("fixture folds to %d jobs, %d watches and %d sends, want some of each", len(jobs), len(watches), len(sends.Pending))
	}
	for _, job := range jobs {
		job.Task = "mutated"
		if result, ok := job.StructuredResult.(map[string]any); ok {
			result["mutated"] = true
		}
		mutateCausal(job.Provenance)
		mutateCausal(job.NotificationProvenance)
	}
	for _, watch := range watches {
		watch.Condition = "mutated"
	}
	for _, send := range sends.Pending {
		send.Frame = "mutated"
		mutateCausal(send.Provenance)
	}

	events := freshFullRead(t, path)
	jobs, watches, sends = load()
	if want := Fold(events); !reflect.DeepEqual(jobs, want) {
		t.Errorf("mutating loaded jobs changed a later load:\n got %+v\nwant %+v", jobs, want)
	}
	if want := FoldWatches(events); !reflect.DeepEqual(watches, want) {
		t.Errorf("mutating loaded watches changed a later load:\n got %+v\nwant %+v", watches, want)
	}
	if want := FoldWatchSends(events); !reflect.DeepEqual(sends, want) {
		t.Errorf("mutating loaded watch sends changed a later load:\n got %+v\nwant %+v", sends, want)
	}
}

// mutateEventDeeply writes through every reference-typed field an event can
// carry, so a shared pointer anywhere in the load path shows up as corruption.
func mutateEventDeeply(e *Event) {
	e.Task = "mutated"
	if e.StartedAt != nil {
		*e.StartedAt = time.Unix(0, 0)
	}
	if e.EndedAt != nil {
		*e.EndedAt = time.Unix(0, 0)
	}
	if e.ExitCode != nil {
		*e.ExitCode = 99
	}
	if e.ProcessStartTime != nil {
		*e.ProcessStartTime = time.Unix(0, 0)
	}
	if e.StructuredResultValid != nil {
		*e.StructuredResultValid = !*e.StructuredResultValid
	}
	if m, ok := e.StructuredResult.(map[string]any); ok {
		m["mutated"] = true
		if items, ok := m["items"].([]any); ok && len(items) > 0 {
			items[0] = "mutated"
		}
	}
	mutateCausal(e.Provenance)
	if ws := e.WatchSend; ws != nil {
		ws.Frame = "mutated"
		mutateCausal(ws.Provenance)
	}
	if w := e.Watch; w != nil {
		w.Condition = "mutated"
		if c := w.Config; c != nil {
			c.Target = "mutated"
			if len(c.Events) > 0 {
				c.Events[0] = "mutated"
			}
			if f := c.EventFilter; f != nil {
				f.ToolName = "mutated"
			}
		}
	}
}

func mutateCausal(p *provenance.Causal) {
	if p == nil {
		return
	}
	p.ChainTruncated = !p.ChainTruncated
	if len(p.Chain) > 0 {
		p.Chain[0].Kind = "mutated"
	}
	if len(p.WatchKeys) > 0 {
		p.WatchKeys[0].WatchID = "mutated"
	}
	if len(p.FireKeys) > 0 {
		p.FireKeys[0].WatchID = "mutated"
	}
}

// TestStoreCursorSameSizeSameMTimeRewriteIsTheDocumentedBoundary states, as a
// test rather than as a comment, exactly how far the cursor's coherence goes: a
// foreign rewrite that preserves the log's length AND restores its modification
// time is indistinguishable from no rewrite, and the store keeps serving the
// prefix it read. Nothing in evener does this — the log is append-only by contract
// and the owning store is its only sanctioned writer, and every rewrite the test
// suites actually perform changes the length or the mtime (see
// TestStoreIncrementalReloadSeesOutOfBandRewrite). Detecting this case would
// mean re-reading the prefix on every load, which is the cost the cursor exists
// to remove. If a future change strengthens the file identity, this test fails
// and should be replaced by one asserting detection.
func TestStoreCursorSameSizeSameMTimeRewriteIsTheDocumentedBoundary(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()
	seed := make([]Event, 0, 6)
	for i := range 6 {
		seed = append(seed, incrementalTestEvent(i))
	}
	if err := s.AppendBatch(seed); err != nil {
		t.Fatalf("append batch: %v", err)
	}
	primed, err := s.Load()
	if err != nil {
		t.Fatalf("primed load: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}

	events := freshFullRead(t, path)
	events[0].JobID = "job_X"
	events[0].OwnerSessionID = "ses_other"
	rewriteLog(t, path, events)
	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat after rewrite: %v", err)
	}
	if after.Size() != info.Size() {
		t.Fatalf("fixture rewrote %d bytes over %d; it must preserve the length to test the boundary", after.Size(), info.Size())
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatalf("restore mtime: %v", err)
	}

	got, err := s.Load()
	if err != nil {
		t.Fatalf("load after undetectable rewrite: %v", err)
	}
	if !reflect.DeepEqual(got, primed) {
		t.Fatalf("the boundary moved: the store detected a same-length, same-mtime rewrite.\nUpdate the fileCursor doc comment and this test to assert detection.")
	}
	// The rewrite IS on disk; only this store's cursor is behind.
	if disk := freshFullRead(t, path); disk[0].JobID != "job_X" {
		t.Fatalf("fixture did not land the rewrite on disk: %+v", disk[0])
	}
}

// frozenTimeFs reports the same modification time forever, standing in for a
// filesystem whose timestamps cannot resolve a write: a coarse-granularity mount,
// or one caching attributes (NFS).
type frozenTimeFs struct {
	afero.Fs
}

func (f frozenTimeFs) Stat(name string) (os.FileInfo, error) {
	info, err := f.Fs.Stat(name)
	if err != nil {
		return nil, err
	}
	return frozenTimeInfo{FileInfo: info}, nil
}

type frozenTimeInfo struct {
	os.FileInfo
}

func (frozenTimeInfo) ModTime() time.Time { return time.Unix(1700000000, 0).UTC() }

// adjustableTimeFs stands in for a mount whose timestamps move in whole
// seconds: two appends can share a tick, and the next tick is reachable
// without waiting for wall time.
type adjustableTimeFs struct {
	afero.Fs
	mu  sync.Mutex
	now time.Time
	// advanceOnWrite, when non-zero, moves the clock after each write lands, so
	// a test can make an append itself the write that moves the modification
	// time: the stat before the append still sees the old time, the stat after
	// it sees the next tick.
	advanceOnWrite time.Duration
}

// armAdvanceOnWrite makes every later write move the fake clock by d.
func (f *adjustableTimeFs) armAdvanceOnWrite(d time.Duration) {
	f.mu.Lock()
	f.advanceOnWrite = d
	f.mu.Unlock()
}

func (f *adjustableTimeFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := f.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &adjustableTimeFile{File: file, fs: f}, nil
}

type adjustableTimeFile struct {
	afero.File
	fs *adjustableTimeFs
}

func (f *adjustableTimeFile) Write(p []byte) (int, error) {
	n, err := f.File.Write(p)
	if n > 0 {
		f.fs.advanceAfterWrite()
	}
	return n, err
}

func (f *adjustableTimeFs) advanceAfterWrite() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(f.advanceOnWrite)
}

func (f *adjustableTimeFs) Stat(name string) (os.FileInfo, error) {
	info, err := f.Fs.Stat(name)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return adjustableTimeInfo{FileInfo: info, mod: f.now}, nil
}

type adjustableTimeInfo struct {
	os.FileInfo
	mod time.Time
}

func (i adjustableTimeInfo) ModTime() time.Time { return i.mod }

// TestStoreCursorVerifiesPrefixWhenMTimeCannotResolveWrites covers the
// calibration that keeps the cursor honest on a filesystem whose timestamps
// cannot tell a write from no write. The store notices that one of its OWN
// appends changed the length without moving the mtime, keeps its decoded
// prefix, and verifies that prefix against the file's bytes on every later
// load. A same-length foreign rewrite, which mtime could never have caught
// here, is still seen — without re-decoding the whole journal to see it.
func TestStoreCursorVerifiesPrefixWhenMTimeCannotResolveWrites(t *testing.T) {
	// Not parallel: the decode counter replaces the package-level
	// DecodeJournalEvent seam, and a concurrently running test's decodes would
	// land in it.
	fs := frozenTimeFs{Fs: afero.NewMemMapFs()}
	const path = "/jobs.jsonl"
	s, err := openFs(fs, path)
	if err != nil {
		t.Fatalf("openFs: %v", err)
	}
	s.disableSync = true
	defer func() { _ = s.Close() }()
	if err := s.Append(incrementalTestEvent(0)); err != nil {
		t.Fatalf("first append: %v", err)
	}
	if _, err := s.Load(); err != nil {
		t.Fatalf("prime load: %v", err)
	}
	var decoded atomic.Int64
	oldDecode := DecodeJournalEvent
	DecodeJournalEvent = func(data []byte, v any) error {
		decoded.Add(1)
		return oldDecode(data, v)
	}
	t.Cleanup(func() { DecodeJournalEvent = oldDecode })
	if err := s.Append(incrementalTestEvent(1)); err != nil {
		t.Fatalf("second append: %v", err)
	}
	jobs, err := s.Load()
	if err != nil {
		t.Fatalf("load after same-tick append: %v", err)
	}
	if len(jobs) != 2 {
		t.Fatalf("load after same-tick append returned %d jobs, want 2", len(jobs))
	}
	if got := decoded.Load(); got > 1 {
		t.Fatalf("load after a same-tick append decoded %d journal lines; want only the one appended line — a whole-journal re-decode is the cost the cursor exists to remove", got)
	}
	fresh, err := openFs(fs, path)
	if err != nil {
		t.Fatalf("open fresh store: %v", err)
	}
	want, err := fresh.Load()
	if err != nil {
		t.Fatalf("fresh Load: %v", err)
	}
	if err := fresh.Close(); err != nil {
		t.Fatalf("close fresh store: %v", err)
	}
	if !reflect.DeepEqual(jobs, want) {
		t.Fatalf("incremental folds differ from a fresh full reread:\n got %+v\nwant %+v", jobs, want)
	}

	// The calibrated cursor still has to see a rewrite its mtime cannot reveal.
	raw, err := afero.ReadFile(fs, path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	rewritten := bytes.Replace(raw, []byte(`"job_0"`), []byte(`"job_X"`), 1)
	if len(rewritten) != len(raw) {
		t.Fatalf("fixture rewrite changed the length (%d -> %d)", len(raw), len(rewritten))
	}
	if err := afero.WriteFile(fs, path, rewritten, 0o644); err != nil {
		t.Fatalf("rewrite log: %v", err)
	}
	after, err := s.Load()
	if err != nil {
		t.Fatalf("load after rewrite: %v", err)
	}
	if after["job_X"] == nil || after["job_0"] != nil {
		t.Fatalf("load after rewrite returned %v, want job_0 replaced by the rewritten job_X", after)
	}
}

// TestStoreCursorReleasesPrefixVerificationWhenMTimeMoves covers the other half
// of the calibration: a later append that moves the modification time proves
// the filesystem can resolve a write again, so the content comparison is
// dropped and the cursor returns to trusting size and mtime — while keeping
// its decoded prefix, so that load decodes only the lines appended since the
// prime load. The mtime moves as a consequence of the store's own write, which
// is how a local filesystem behaves: the stat before the append still sees the
// calibrated time.
func TestStoreCursorReleasesPrefixVerificationWhenMTimeMoves(t *testing.T) {
	t.Parallel()
	var bytesRead int64
	clock := &adjustableTimeFs{Fs: afero.NewMemMapFs(), now: time.Unix(1700000000, 0).UTC()}
	fs := countingFs{Fs: clock, bytesRead: &bytesRead}
	const path = "/jobs.jsonl"
	s := openMemStoreFs(t, fs, path)
	if err := s.Append(incrementalTestEvent(0)); err != nil {
		t.Fatalf("first append: %v", err)
	}
	if _, err := s.Load(); err != nil {
		t.Fatalf("prime load: %v", err)
	}
	if err := s.Append(incrementalTestEvent(1)); err != nil {
		t.Fatalf("second append: %v", err)
	}
	if !s.cursor.mtimeUseless {
		t.Fatal("a same-tick append must arm prefix verification")
	}
	clock.armAdvanceOnWrite(time.Second)
	if err := s.Append(incrementalTestEvent(2)); err != nil {
		t.Fatalf("third append: %v", err)
	}
	if s.cursor.mtimeUseless {
		t.Fatal("an append that moved the mtime must release prefix verification")
	}
	if !s.cursor.valid {
		t.Fatal("an append that moved the mtime must keep the cursor and its decoded prefix")
	}
	state := mustCommitted(t, s, "CommittedJournal")
	if !state.MetadataResolvesWrites {
		t.Fatal("the calibration must report that size and mtime resolve writes again")
	}
	info, err := fs.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	logSize, offset := info.Size(), s.cursor.offset
	before := bytesRead
	jobs, err := s.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(jobs) != 3 {
		t.Fatalf("load after the release returned %d jobs, want 3", len(jobs))
	}
	// The trailing-byte probe every read makes explains the one-byte allowance.
	if got := bytesRead - before; got > logSize-offset+1 {
		t.Fatalf("load after the release read %d bytes of a %d byte log from offset %d; want only the lines appended since the prime load", got, logSize, offset)
	}
}

// TestStoreCursorSeesRewriteThatPrecedesCalibration pins the calibration's
// digest to the bytes the cursor actually decoded. A same-length rewrite that
// lands while the cursor still trusts size and mtime must be seen once the next
// same-tick append calibrates the cursor: the digest must describe the old
// bytes, so the trust check rejects the file and re-reads it. Taking the digest
// from the file at calibration time instead would adopt the rewritten prefix
// while the cursor still held the old decode, and the rewrite would never be
// seen.
func TestStoreCursorSeesRewriteThatPrecedesCalibration(t *testing.T) {
	t.Parallel()
	fs := &adjustableTimeFs{Fs: afero.NewMemMapFs(), now: time.Unix(1700000000, 0).UTC()}
	const path = "/jobs.jsonl"
	s := openMemStoreFs(t, fs, path)
	for i := range 4 {
		if err := s.Append(incrementalTestEvent(i)); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	if _, err := s.Load(); err != nil {
		t.Fatalf("prime load: %v", err)
	}
	raw, err := afero.ReadFile(fs, path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	rewritten := bytes.Replace(raw, []byte(`"job_0"`), []byte(`"job_X"`), 1)
	if len(rewritten) != len(raw) {
		t.Fatalf("fixture rewrite changed the length (%d -> %d)", len(raw), len(rewritten))
	}
	if err := afero.WriteFile(fs, path, rewritten, 0o644); err != nil {
		t.Fatalf("rewrite log: %v", err)
	}
	// The rewrite holds the length and the frozen mtime, so the pre-append
	// trust check cannot see it. This append is in the same tick and is what
	// calibrates the cursor.
	if err := s.Append(incrementalTestEvent(4)); err != nil {
		t.Fatalf("append after rewrite: %v", err)
	}
	jobs, err := s.Load()
	if err != nil {
		t.Fatalf("load after calibration: %v", err)
	}
	watches, err := s.LoadWatches()
	if err != nil {
		t.Fatalf("load watches after calibration: %v", err)
	}
	if len(jobs) != 4 || len(watches) != 1 {
		t.Fatalf("load after calibration returned %d jobs and %d watches, want 4 and the appended 1", len(jobs), len(watches))
	}
	if jobs["job_X"] == nil || jobs["job_0"] != nil {
		t.Fatalf("load served %v for a prefix the file rewrote before calibration; want job_0 replaced by job_X", jobs)
	}
}

// TestStoreLoadSeesAppendedEventDespiteStaleStat is the load-side half of not
// trusting reported metadata. A filesystem that answers the post-append stat with
// the PRE-append size and mtime must not be able to convince the store that
// nothing was appended: the durable event is on disk, so the load must return it.
// Reported lengths decide nothing about what has been read — only bytes do.
func TestStoreLoadSeesAppendedEventDespiteStaleStat(t *testing.T) {
	t.Parallel()
	const path = "/jobs.jsonl"
	base := afero.NewMemMapFs()
	fs := &staleStatFs{Fs: base}
	s := openMemStoreFs(t, fs, path)

	// Prime the cursor on an empty log, which is the worst case: the cursor holds
	// no events and a stale size of 0 would say there is nothing to read.
	if _, err := s.Load(); err != nil {
		t.Fatalf("prime load: %v", err)
	}
	frozen, err := base.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	fs.stale = snapshotInfo(frozen)

	if err := s.Append(incrementalTestEvent(0)); err != nil {
		t.Fatalf("append: %v", err)
	}
	events, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("load after append under stale stat: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("load returned %d events, want the 1 durably appended; a stale stat hid it", len(events))
	}
	// And it keeps working as the log grows, still under lying metadata.
	if err := s.AppendBatch([]Event{incrementalTestEvent(1), incrementalTestEvent(2)}); err != nil {
		t.Fatalf("append batch: %v", err)
	}
	events, err = s.LoadEvents()
	if err != nil {
		t.Fatalf("second load under stale stat: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("load returned %d events, want 3", len(events))
	}
}

// TestStoreCursorHoldsOnlyDecodedValues pins the assumption cloneJSONValue
// rests on: the events the cursor keeps come from json.Unmarshal and nothing
// else, so an `any` payload is always a JSON container or scalar. A Go value
// that json cannot round-trip to itself comes back decoded, never as the
// caller's own object.
func TestStoreCursorHoldsOnlyDecodedValues(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()
	type payload struct {
		Count int `json:"count"`
	}
	caller := &payload{Count: 1}
	if err := s.Append(Event{
		Kind: EventJobFinished, JobID: "job_A", Status: StatusCompleted,
		TerminalGen: "gen_1", StructuredResult: caller,
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	// Mutating the appended object cannot reach the log or the cursor.
	caller.Count = 99

	events, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	got, ok := events[0].StructuredResult.(map[string]any)
	if !ok {
		t.Fatalf("StructuredResult = %T, want a decoded map; the cursor is holding a caller's value", events[0].StructuredResult)
	}
	if got["count"] != float64(1) {
		t.Fatalf("decoded count = %v, want the appended 1", got["count"])
	}
}

// TestStoreReloadReadsOnlyNewBytes is the property the tail cursor exists for,
// stated as work rather than as wall time: reloading a log after one append
// reads that append, not the whole file. Before the cursor every reload read the
// file from byte zero, which made a session's delegate creations quadratic in
// its own event count.
func TestStoreReloadReadsOnlyNewBytes(t *testing.T) {
	t.Parallel()
	var bytesRead int64
	fs := countingFs{Fs: afero.NewMemMapFs(), bytesRead: &bytesRead}
	const path = "/jobs.jsonl"
	s := openMemStoreFs(t, fs, path)
	seed := make([]Event, 0, 200)
	for i := range 200 {
		seed = append(seed, incrementalTestEvent(i))
	}
	if err := s.AppendBatch(seed); err != nil {
		t.Fatalf("append batch: %v", err)
	}
	if _, err := s.Load(); err != nil {
		t.Fatalf("prime load: %v", err)
	}
	info, err := fs.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	logSize := info.Size()
	if logSize < 20*1024 {
		t.Fatalf("fixture log is only %d bytes; too small to tell a tail read from a full one", logSize)
	}

	// One more append, one more reload: the reload must read the new line, not
	// the log. The allowance covers the appended line plus the fixed trailing-byte
	// probe every read makes.
	before := bytesRead
	if err := s.Append(incrementalTestEvent(200)); err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := s.Load(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	incremental := bytesRead - before
	if incremental > logSize/8 {
		t.Fatalf("reload after one append read %d bytes of a %d byte log; the cursor is not tailing", incremental, logSize)
	}

	// A store that has never seen the file has no cursor and must read all of it,
	// which is what the number above is being compared against.
	before = bytesRead
	cold, err := openFs(fs, path)
	if err != nil {
		t.Fatalf("cold openFs: %v", err)
	}
	defer func() { _ = cold.Close() }()
	if full := bytesRead - before; full < logSize {
		t.Fatalf("cold open read %d bytes of a %d byte log; the fixture is not measuring reads", full, logSize)
	}
}

// BenchmarkStoreLoadAfterAppend is the shape of the production hot loop the
// cursor exists for: a session that appends an event and reloads its records,
// over and over, as each delegate is created. Before the cursor, ns/op grew
// with the total size of the log (every reload reread and re-decoded the whole
// file); with it, the per-reload decode is proportional to the ONE new event,
// so the numbers across log sizes flatten out.
func BenchmarkStoreLoadAfterAppend(b *testing.B) {
	for _, existing := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("existing=%d", existing), func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "jobs.jsonl")
			s, err := OpenNoSync(path)
			if err != nil {
				b.Fatalf("open: %v", err)
			}
			defer func() { _ = s.Close() }()
			seed := make([]Event, 0, existing)
			for i := range existing {
				seed = append(seed, incrementalTestEvent(i))
			}
			if err := s.AppendBatch(seed); err != nil {
				b.Fatalf("append batch: %v", err)
			}
			if _, err := s.Load(); err != nil {
				b.Fatalf("prime load: %v", err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := s.Append(incrementalTestEvent(existing + i)); err != nil {
					b.Fatalf("append: %v", err)
				}
				if _, err := s.Load(); err != nil {
					b.Fatalf("load: %v", err)
				}
			}
		})
	}
}

// BenchmarkStoreAppendWithLiveCursor prices what the cursor costs the WRITE
// path: while a cursor is live, each append stats the log twice — once to check
// the file is still the one the cursor holds before extending it, once to record
// where it now ends. Run with -benchtime to compare against a store whose cursor
// was never primed (no load, so no stats), which is the shape of the append-only
// producer that never reloads.
func BenchmarkStoreAppendWithLiveCursor(b *testing.B) {
	for _, primed := range []bool{true, false} {
		name := "cursor=live"
		if !primed {
			name = "cursor=absent"
		}
		b.Run(name, func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "jobs.jsonl")
			s, err := OpenNoSync(path)
			if err != nil {
				b.Fatalf("open: %v", err)
			}
			defer func() { _ = s.Close() }()
			if primed {
				if _, err := s.Load(); err != nil {
					b.Fatalf("prime load: %v", err)
				}
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := s.Append(incrementalTestEvent(i)); err != nil {
					b.Fatalf("append: %v", err)
				}
			}
		})
	}
}

// BenchmarkStoreRepeatLoad isolates the reload itself: no appends at all, so
// every iteration after the first is pure cursor bookkeeping.
func BenchmarkStoreRepeatLoad(b *testing.B) {
	for _, existing := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("existing=%d", existing), func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "jobs.jsonl")
			s, err := OpenNoSync(path)
			if err != nil {
				b.Fatalf("open: %v", err)
			}
			defer func() { _ = s.Close() }()
			seed := make([]Event, 0, existing)
			for i := range existing {
				seed = append(seed, incrementalTestEvent(i))
			}
			if err := s.AppendBatch(seed); err != nil {
				b.Fatalf("append batch: %v", err)
			}
			if _, err := s.Load(); err != nil {
				b.Fatalf("prime load: %v", err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := s.Load(); err != nil {
					b.Fatalf("load: %v", err)
				}
			}
		})
	}
}

// TestStoreFoldCacheSeesForeignAppendAfterStaleStat pins the hole closed in
// foldCurrentLocked: a cache hit requires the cursor to have consumed through
// the reported file size, not just to trust its recorded size and mtime. A
// filesystem whose stat lags can otherwise leave cursor.offset ahead of
// cursor.size while still reporting the old size; without the consumed-offset
// check the stale stat keeps matching and repeated folded loads would serve
// the old cached fold, hiding an out-of-band append that LoadEvents would
// rescan for (info.Size() != cursor.offset).
func TestStoreFoldCacheSeesForeignAppendAfterStaleStat(t *testing.T) {
	t.Parallel()
	const path = "/jobs.jsonl"
	base := afero.NewMemMapFs()
	fs := &staleStatFs{Fs: base}
	s := openMemStoreFs(t, fs, path)

	if err := s.Append(incrementalTestEvent(0)); err != nil {
		t.Fatalf("append: %v", err)
	}
	first, err := s.Load()
	if err != nil {
		t.Fatalf("prime load: %v", err)
	}
	nFirst := len(first)
	// Repeat the folded load so the fold cache is populated and served.
	second, err := s.Load()
	if err != nil {
		t.Fatalf("repeat load: %v", err)
	}
	if len(second) != nFirst {
		t.Fatalf("repeat load returned %d jobs, want %d", len(second), nFirst)
	}
	// Freeze the stat, then append through the store: noteAppendedLocked sees
	// the stale size, drops the cursor, and the next load rescans to the real
	// EOF while the recorded size and mtime stay frozen — leaving
	// cursor.offset ahead of cursor.size with a stat that still matches both
	// recorded values, exactly what LoadEvents's rescan guard
	// (info.Size() != cursor.offset) is written to catch.
	frozen, err := base.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	fs.stale = snapshotInfo(frozen)
	if err := s.Append(incrementalTestEvent(1)); err != nil {
		t.Fatalf("append under stale stat: %v", err)
	}
	afterStale, err := s.Load()
	if err != nil {
		t.Fatalf("load under stale stat: %v", err)
	}
	if _, ok := afterStale["job_0"]; !ok {
		t.Fatalf("load under stale stat lost job_0: got %d jobs", len(afterStale))
	}
	// The load above rescanned to the real EOF while the stat still reports
	// the frozen size, so the cursor has consumed past its recorded size.
	if s.cursor.offset <= s.cursor.size {
		t.Fatalf("fixture did not diverge: offset=%d size=%d, want offset ahead of size",
			s.cursor.offset, s.cursor.size)
	}
	// Repeat the folded load so the (stale-based) fold is cached and served.
	if _, err := s.Load(); err != nil {
		t.Fatalf("repeat load under stale stat: %v", err)
	}
	// An out-of-band writer appends past both the stale size and the consumed
	// offset. The bytes are current on read; only the stat lies.
	// A job_started event folds into Load()'s job records (a watch event would
	// not), so the hidden-append assertion below is meaningful.
	foreign := Event{Kind: EventJobStarted, Seq: 3, JobID: "job_foreign_stale_stat", Type: JobShell}
	line, err := json.Marshal(foreign)
	if err != nil {
		t.Fatalf("marshal foreign event: %v", err)
	}
	raw, err := afero.ReadFile(base, path)
	if err != nil {
		t.Fatalf("read log for foreign append: %v", err)
	}
	raw = append(raw, append(line, '\n')...)
	if err := afero.WriteFile(base, path, raw, 0o644); err != nil {
		t.Fatalf("write foreign event: %v", err)
	}

	got, err := s.Load()
	if err != nil {
		t.Fatalf("load after foreign append: %v", err)
	}
	if _, ok := got["job_foreign_stale_stat"]; !ok {
		t.Fatalf("load hid the foreign append: got %d jobs without job_foreign_stale_stat", len(got))
	}
}

const foldInputHistory = 4096

// foldInputNotificationEvent is a stale-generation notification event, which
// IsJobRecordEvent counts and the reducer drops. The history therefore folds to
// exactly one record no matter how many of these there are, so fixture
// correctness does not depend on which reducer branch they would take.
func foldInputNotificationEvent(i int) Event {
	return Event{
		Kind:        EventJobNotificationPending,
		TS:          time.Unix(1700000000, int64(i)).UTC(),
		JobID:       "job_probe",
		TerminalGen: "stale",
		Provenance: &provenance.Causal{
			WatchKeys: []provenance.WatchKey{{WatchID: "w1", WatchGeneration: "g1"}},
			Chain:     []provenance.Entry{{Kind: "job", JobID: "job_probe"}},
			FireKeys:  []provenance.FireKey{{WatchID: "w1", WatchGeneration: "g1", DeliveryID: "d1"}},
		},
		StructuredResult: map[string]any{"n": []any{float64(i)}, "s": fmt.Sprintf("result-%d", i)},
	}
}

// foldInputResult is the structured result the fixture's job_finished carries.
// It holds a nested object and a nested array so a copy that rebuilt only the
// top-level map is distinguishable from a deep one.
func foldInputResult() map[string]any {
	return map[string]any{
		"summary": "probe finished",
		"nested": map[string]any{
			"count": float64(3),
			"items": []any{"alpha", "beta"},
		},
	}
}

// foldInputTerminal is the job_finished event that ends the fixture's job. Its
// reference-typed payload is what Fold installs into the record by reference.
func foldInputTerminal(started time.Time) Event {
	exitCode := 0
	ended := started.Add(time.Minute)
	valid := true
	return Event{
		Kind:                  EventJobFinished,
		TS:                    ended,
		JobID:                 "job_probe",
		Status:                StatusCompleted,
		ExitCode:              &exitCode,
		EndedAt:               &ended,
		StructuredResult:      foldInputResult(),
		StructuredResultValid: &valid,
	}
}

// foldInputFixture builds a history of one started job, its terminal event, and
// notification events carrying every reference-typed payload an event can hold.
func foldInputFixture() []Event {
	started := time.Unix(1700000000, 0).UTC()
	events := make([]Event, 0, foldInputHistory+2)
	events = append(events, Event{
		Kind:             EventJobStarted,
		TS:               started,
		JobID:            "job_probe",
		Type:             JobShell,
		Command:          "true",
		Task:             "probe the fold input boundary",
		OwnerSessionID:   "ses_owner",
		VisibleToSession: "ses_owner",
		StartedAt:        &started,
		OutputPath:       "/tmp/out",
		Provenance: &provenance.Causal{
			Chain:     []provenance.Entry{{Kind: "job", JobID: "job_probe"}},
			WatchKeys: []provenance.WatchKey{{WatchID: "w1", WatchGeneration: "g1"}},
		},
	})
	for i := range foldInputHistory {
		events = append(events, foldInputNotificationEvent(i))
	}
	events = append(events, foldInputTerminal(started))
	return events
}

// newFoldInputStore opens a store on a fresh log holding the fixture.
func newFoldInputStore(tb testing.TB) *Store {
	tb.Helper()
	s, err := OpenNoSync(filepath.Join(tb.TempDir(), "jobs.jsonl"))
	if err != nil {
		tb.Fatalf("open: %v", err)
	}
	tb.Cleanup(func() { _ = s.Close() })
	if err := s.AppendBatch(foldInputFixture()); err != nil {
		tb.Fatalf("append fixture: %v", err)
	}
	if _, err := s.Load(); err != nil {
		tb.Fatalf("prime load: %v", err)
	}
	return s
}

// requireFoldInputRecord checks the fixture's own folded state - authored by
// the test, never read back from the store - so a change that makes Load cheap
// by folding nothing fails here rather than passing the budget. The terminal
// fields are checked because they are the ones Fold shares with its input.
func requireFoldInputRecord(t *testing.T, recs map[string]*JobRecord, when string) {
	t.Helper()
	if len(recs) != 1 {
		t.Fatalf("%s: Load returned %d records, want exactly the fixture's one job", when, len(recs))
	}
	rec := recs["job_probe"]
	if rec == nil {
		t.Fatalf("%s: Load dropped the fixture's job", when)
	}
	if rec.Command != "true" || rec.Task != "probe the fold input boundary" {
		t.Fatalf("%s: folded start payload = (%q, %q), want the fixture's", when, rec.Command, rec.Task)
	}
	if rec.Status != StatusCompleted {
		t.Fatalf("%s: folded status = %q, want the fixture's terminal status", when, rec.Status)
	}
	if !reflect.DeepEqual(rec.StructuredResult, foldInputResult()) {
		t.Fatalf("%s: folded structured result = %+v, want the fixture's %+v", when, rec.StructuredResult, foldInputResult())
	}
	if rec.ExitCode == nil || *rec.ExitCode != 0 {
		t.Fatalf("%s: folded exit code = %v, want the fixture's 0", when, rec.ExitCode)
	}
	if rec.EndedAt == nil || !rec.EndedAt.Equal(time.Unix(1700000000, 0).UTC().Add(time.Minute)) {
		t.Fatalf("%s: folded ended-at = %v, want the fixture's", when, rec.EndedAt)
	}
	if rec.StructuredResultValid == nil || !*rec.StructuredResultValid {
		t.Fatalf("%s: folded structured-result-valid = %v, want the fixture's true", when, rec.StructuredResultValid)
	}
}

// mutateJobRecordDeeply writes through every field Fold installs into a record
// by reference. A caller may do this to what Load returned; none of it may
// reach the events the store keeps.
func mutateJobRecordDeeply(r *JobRecord) {
	if r.ExitCode != nil {
		*r.ExitCode = 99
	}
	if r.EndedAt != nil {
		*r.EndedAt = time.Unix(0, 0)
	}
	if r.StructuredResultValid != nil {
		*r.StructuredResultValid = false
	}
	if m, ok := r.StructuredResult.(map[string]any); ok {
		m["mutated"] = true
		if nested, ok := m["nested"].(map[string]any); ok {
			nested["count"] = float64(-1)
			if items, ok := nested["items"].([]any); ok && len(items) > 0 {
				items[0] = "mutated"
			}
		}
	}
}

// requireEventsMatchFile compares a store read against a fresh read of the same
// bytes, so the assertion never derives its expectation from the code under
// test.
func requireEventsMatchFile(t *testing.T, got, want []Event, when string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: store reports %d events, a fresh read of the same bytes has %d", when, len(got), len(want))
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Fatalf("%s: event %d differs from a fresh read of the same bytes:\n got %+v\nwant %+v", when, i, got[i], want[i])
		}
	}
}

// TestLoadAfterAppendDoesNotRefoldHistory bounds what a load costs after an append:
// the one new event, not the 4096 before it. Folding this history again allocates
// megabytes, and the budget is far below that.
//
// The append sits outside the measured window: Load is the quantity under test.
//
// Serial: it measures process-global TotalAlloc, so allocations from tests
// running concurrently would land inside its windows.
func TestLoadAfterAppendDoesNotRefoldHistory(t *testing.T) {
	const budget int64 = 200_000

	s := newFoldInputStore(t)
	var quietest int64
	for round := range 3 {
		for i := range 8 {
			if err := s.Append(foldInputNotificationEvent(10_000 + round*8 + i)); err != nil {
				t.Fatalf("append: %v", err)
			}
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			recs, err := s.Load()
			runtime.ReadMemStats(&after)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			requireFoldInputRecord(t, recs, "append+load loop")
			if delta := int64(after.TotalAlloc - before.TotalAlloc); quietest == 0 || delta < quietest {
				quietest = delta
			}
		}
	}
	t.Logf("bytes per Load after an append: %d, budget %d", quietest, budget)
	if quietest >= budget {
		t.Fatalf("one Load after an append allocated %d bytes, budget %d: it is refolding or copying the history", quietest, budget)
	}
}

// TestLoadOfUnorderedLogLeavesFileOrderIntact covers a log whose events a foreign
// rewrite left in reverse sequence order. The folds need sequence order and event
// readers need the file's own, so serving one must not disturb the other.
func TestLoadOfUnorderedLogLeavesFileOrderIntact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	ordered := foldInputFixture()
	reversed := make([]Event, 0, len(ordered))
	for i := 1; i <= len(ordered); i++ {
		e := ordered[i-1]
		e.Seq = int64(len(ordered) + 1 - i)
		reversed = append(reversed, e)
	}
	rewriteLog(t, path, reversed)

	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()
	recs, err := s.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	requireFoldInputRecord(t, recs, "cache-miss load of an unordered log")

	got, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("load events: %v", err)
	}
	fresh := freshFullRead(t, path)
	if len(got) != len(fresh) {
		t.Fatalf("store reports %d events, a fresh reread of the same bytes has %d", len(got), len(fresh))
	}
	for i := range fresh {
		if got[i].Seq != fresh[i].Seq {
			t.Fatalf("event %d: store reports seq %d, the file holds %d - the fold changed the order events are read in", i, got[i].Seq, fresh[i].Seq)
		}
		if got[i].Kind != fresh[i].Kind || got[i].Command != fresh[i].Command {
			t.Fatalf("event %d: store reports (%q,%q), the file holds (%q,%q) - the fold changed the events that are read",
				i, got[i].Kind, got[i].Command, fresh[i].Kind, fresh[i].Command)
		}
	}
}

// TestLoadBorrowedViewIsIndependentAcrossReaders writes through every shared field
// of a Load result and then reads both sides again: Load and LoadEvents must still
// report the fixture's values, not the caller's. The concurrent pass repeats that
// across interleaved readers.
func TestLoadBorrowedViewIsIndependentAcrossReaders(t *testing.T) {
	s := newFoldInputStore(t)

	if err := s.Append(foldInputNotificationEvent(10_000)); err != nil {
		t.Fatalf("append: %v", err)
	}
	before := freshFullRead(t, s.path)

	recs, err := s.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	requireFoldInputRecord(t, recs, "cache-miss load")
	probe := recs["job_probe"]
	if probe == nil {
		t.Fatalf("Load dropped the fixture's job")
	}
	mutateJobRecordDeeply(probe)

	again, err := s.Load()
	if err != nil {
		t.Fatalf("load after caller mutation: %v", err)
	}
	requireFoldInputRecord(t, again, "load after a caller wrote through the previous result")

	events, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("load events: %v", err)
	}
	requireEventsMatchFile(t, events, before, "after a caller wrote through a Load result")

	// Interleaved readers: each goroutine writes through its own results, and
	// nothing may cross back into the store.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 2 {
				got, err := s.Load()
				if err != nil {
					t.Errorf("load: %v", err)
					return
				}
				if rec := got["job_probe"]; rec != nil {
					mutateJobRecordDeeply(rec)
				}
				events, err := s.LoadEvents()
				if err != nil {
					t.Errorf("load events: %v", err)
					return
				}
				for i := range events {
					mutateEventDeeply(&events[i])
				}
			}
		})
	}
	wg.Wait()

	finalEvents, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("load events: %v", err)
	}
	requireEventsMatchFile(t, finalEvents, before, "after concurrent readers wrote through their own results")

	finalRecs, err := s.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	requireFoldInputRecord(t, finalRecs, "load after concurrent readers")
}

type noReopenFs struct {
	afero.Fs
	denyOpen atomic.Bool
}

func (f *noReopenFs) Open(name string) (afero.File, error) {
	if f.denyOpen.Load() {
		return nil, os.ErrPermission
	}
	return f.Fs.Open(name)
}

func (f *noReopenFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if f.denyOpen.Load() {
		return nil, os.ErrPermission
	}
	return f.Fs.OpenFile(name, flag, perm)
}

// A long session starts thousands of jobs under a few lineages, so the
// retained fold keeps one copy of a lineage that consecutive jobs repeat. A
// record handed out is still the caller's own: editing it reaches no other.
func TestRetainedJobsShareARepeatedLineage(t *testing.T) {
	t.Parallel()
	store, err := Open(filepath.Join(t.TempDir(), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	lineage := func(delivery string) *provenance.Causal {
		return &provenance.Causal{Chain: []provenance.Entry{{Kind: "watch", WatchID: "watch_one", DeliveryID: delivery}}}
	}
	for _, job := range []struct{ id, delivery string }{{"job_a", "first"}, {"job_b", "first"}, {"job_c", "second"}} {
		for _, event := range []Event{
			{Kind: EventJobStarted, JobID: job.id, Type: JobShell, Provenance: lineage(job.delivery)},
			{Kind: EventJobFinished, JobID: job.id, Status: StatusCompleted, TerminalGen: "g", Provenance: lineage(job.delivery)},
		} {
			if err := store.Append(event); err != nil {
				t.Fatal(err)
			}
		}
	}

	store.mu.Lock()
	folds, err := store.foldsLocked()
	store.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	jobs := folds.jobs
	if jobs["job_a"].Provenance != jobs["job_b"].Provenance {
		t.Error("two jobs of one lineage retain a copy each")
	}
	if !reflect.DeepEqual(jobs["job_c"].Provenance, lineage("second")) {
		t.Errorf("job_c lineage = %+v, want its own", jobs["job_c"].Provenance)
	}

	records, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	records["job_a"].Provenance.Chain[0].DeliveryID = "edited"
	again, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"job_a", "job_b"} {
		if !reflect.DeepEqual(again[id].Provenance, lineage("first")) {
			t.Errorf("%s lineage = %+v after a caller edited its copy of job_a", id, again[id].Provenance)
		}
	}
}

// Once the cursor has folded the journal and no new bytes were appended,
// Load, LoadJob, LoadJobsWhere, and SelectJobs serve complete finished and
// running records from memory without reopening or decoding the journal.
func TestRetainedFoldAnswersWithoutReopeningUnchangedJournal(t *testing.T) {
	// Not parallel: wraps the package-level DecodeJournalEvent seam.
	fs := &noReopenFs{Fs: afero.NewMemMapFs()}
	const path = "/jobs.jsonl"
	store, err := openFs(fs, path)
	if err != nil {
		t.Fatal(err)
	}
	store.disableSync = true
	t.Cleanup(func() { _ = store.Close() })

	at := time.Unix(100, 0).UTC()
	written := []Event{
		{Kind: EventJobStarted, TS: at, JobID: "job_a", Type: JobShell, StartedAt: &at, OwnerSessionID: "owner", Command: "cmd_a", Description: "desc_a", Intent: "intent_a", Task: "task_a", OutputPath: "/out/a"},
		{Kind: EventJobStarted, TS: at, JobID: "job_b", Type: JobShell, StartedAt: &at, OwnerSessionID: "owner", Command: "cmd_b", Description: "desc_b", Intent: "intent_b", Task: "task_b", OutputPath: "/out/b"},
		{Kind: EventJobStarted, TS: at, JobID: "job_c", Type: JobShell, StartedAt: &at, OwnerSessionID: "owner", Command: "cmd_c", Description: "desc_c", Intent: "intent_c", Task: "task_c", OutputPath: "/out/c"},
		{Kind: EventJobFinished, TS: at, JobID: "job_a", Status: StatusCompleted, EndedAt: &at, TerminalGen: "gen_a"},
		{Kind: EventJobFinished, TS: at, JobID: "job_b", Status: StatusCompleted, EndedAt: &at, TerminalGen: "gen_b"},
	}
	if err := store.AppendBatch(written); err != nil {
		t.Fatal(err)
	}
	for i := range written {
		written[i].Seq = int64(i + 1)
	}
	if _, err := store.Load(); err != nil {
		t.Fatal(err)
	}

	fs.denyOpen.Store(true)
	var decoded atomic.Int64
	oldDecode := DecodeJournalEvent
	DecodeJournalEvent = func(data []byte, v any) error {
		decoded.Add(1)
		return oldDecode(data, v)
	}
	t.Cleanup(func() { DecodeJournalEvent = oldDecode })

	want := Fold(written)
	all, err := store.Load()
	if err != nil {
		t.Fatalf("Load on unchanged journal: %v", err)
	}
	if !reflect.DeepEqual(all, want) {
		t.Fatalf("Load = %+v, want %+v", all, want)
	}
	one, err := store.LoadJob("job_a")
	if err != nil {
		t.Fatalf("LoadJob on unchanged journal: %v", err)
	}
	if !reflect.DeepEqual(one, want["job_a"]) {
		t.Fatalf("LoadJob = %+v, want %+v", one, want["job_a"])
	}
	finishedOnly, err := store.LoadJobsWhere(func(r *JobRecord) bool { return r.Status == StatusCompleted })
	if err != nil {
		t.Fatalf("LoadJobsWhere on unchanged journal: %v", err)
	}
	if !reflect.DeepEqual(finishedOnly["job_a"], want["job_a"]) || !reflect.DeepEqual(finishedOnly["job_b"], want["job_b"]) {
		t.Fatalf("LoadJobsWhere = %+v, want finished jobs intact", finishedOnly)
	}
	chosen, err := store.SelectJobs(func(jobs map[string]*JobRecord) []*JobRecord {
		for _, id := range []string{"job_a", "job_b", "job_c"} {
			if jobs[id].Command == "" || jobs[id].OutputPath == "" {
				t.Errorf("retained fold dropped fields for %s: %+v", id, jobs[id])
			}
		}
		return []*JobRecord{jobs["job_c"], jobs["job_a"]}
	})
	if err != nil {
		t.Fatalf("SelectJobs on unchanged journal: %v", err)
	}
	if !reflect.DeepEqual(chosen, []*JobRecord{want["job_c"], want["job_a"]}) {
		t.Fatalf("SelectJobs = %+v, want %+v", chosen, []*JobRecord{want["job_c"], want["job_a"]})
	}
	if got := decoded.Load(); got != 0 {
		t.Fatalf("reads of an unchanged journal decoded %d events, want 0", got)
	}
}

func TestRetainedJobsShareInterleavedLineagesAndInternStrings(t *testing.T) {
	t.Parallel()
	store, err := Open(filepath.Join(t.TempDir(), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Build each lineage with freshly allocated strings so pointer sharing
	// comes from interning rather than shared string headers.
	freshString := func(s string) string {
		b := []byte(s)
		return string(b)
	}
	lineage := func(delivery string) *provenance.Causal {
		return &provenance.Causal{
			WatchKeys:         []provenance.WatchKey{{WatchID: freshString("watch_shared"), WatchGeneration: freshString("gen_1")}},
			Chain:             []provenance.Entry{{Kind: freshString("watch"), WatchID: freshString("watch_shared"), WatchGeneration: freshString("gen_1"), DeliveryID: freshString(delivery), SessionID: freshString("sess_1"), JobID: freshString("job_origin")}},
			FireKeys:          []provenance.FireKey{{WatchID: freshString("watch_shared"), WatchGeneration: freshString("gen_1"), DeliveryID: freshString(delivery)}},
			SessionMessageIDs: []string{freshString("msg_shared")},
		}
	}

	jobs := []struct{ id, delivery string }{
		{"job_1", "alpha"},
		{"job_2", "beta"},
		{"job_3", "gamma"},
		{"job_4", "alpha"},
		{"job_5", "beta"},
		{"job_6", "gamma"},
		{"job_7", "alpha"},
	}
	for _, job := range jobs {
		for _, event := range []Event{
			{Kind: EventJobStarted, JobID: job.id, Type: JobShell, Provenance: lineage(job.delivery)},
			{Kind: EventJobFinished, JobID: job.id, Status: StatusCompleted, TerminalGen: "g", Provenance: lineage(job.delivery)},
			{Kind: EventJobNotificationPending, JobID: job.id, TerminalGen: "g", Provenance: lineage(job.delivery)},
		} {
			if err := store.Append(event); err != nil {
				t.Fatal(err)
			}
		}
	}

	store.mu.Lock()
	folds, err := store.foldsLocked()
	store.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	recs := folds.jobs
	if recs["job_1"].Provenance != recs["job_4"].Provenance || recs["job_1"].Provenance != recs["job_7"].Provenance {
		t.Error("interleaved jobs sharing lineage alpha retained distinct pointers")
	}
	if recs["job_2"].Provenance != recs["job_5"].Provenance {
		t.Error("interleaved jobs sharing lineage beta retained distinct pointers")
	}
	if recs["job_3"].Provenance != recs["job_6"].Provenance {
		t.Error("interleaved jobs sharing lineage gamma retained distinct pointers")
	}
	if recs["job_1"].NotificationProvenance != recs["job_1"].Provenance {
		t.Error("matching NotificationProvenance did not share Provenance pointer")
	}
	if recs["job_1"].Provenance == recs["job_2"].Provenance || recs["job_2"].Provenance == recs["job_3"].Provenance {
		t.Error("distinct lineages collapsed to the same pointer")
	}
	// Distinct lineages share interned low-cardinality strings (e.g. WatchID)
	// without pinning high-cardinality delivery, job, or session-message IDs.
	if unsafe.StringData(recs["job_1"].Provenance.WatchKeys[0].WatchID) != unsafe.StringData(recs["job_2"].Provenance.WatchKeys[0].WatchID) {
		t.Error("distinct lineages did not share interned WatchID backing storage")
	}
	for _, uninterned := range []string{"alpha", "beta", "gamma", "job_origin", "msg_shared"} {
		if _, pinned := folds.repeated.strings[uninterned]; pinned {
			t.Errorf("high-cardinality string %q was pinned in repeated.strings", uninterned)
		}
	}
	if !reflect.DeepEqual(recs["job_4"].Provenance, lineage("alpha")) || !reflect.DeepEqual(recs["job_5"].Provenance, lineage("beta")) || !reflect.DeepEqual(recs["job_6"].Provenance, lineage("gamma")) {
		t.Error("interned lineages lost equality with source values")
	}

	// Verify cloning on read still isolates callers from the interned values.
	loaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	loaded["job_1"].Provenance.FireKeys[0].DeliveryID = "mutated"
	reloaded, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reloaded["job_4"].Provenance, lineage("alpha")) {
		t.Fatalf("mutating loaded job_1 leaked into job_4: %+v", reloaded["job_4"].Provenance)
	}
}

func TestRepeatedJobValuesBoundsInternedLineages(t *testing.T) {
	t.Parallel()
	var repeated repeatedJobValues
	total := maxInternedLineages + 25
	for i := range total {
		delivery := fmt.Sprintf("delivery_%d", i)
		jobID := fmt.Sprintf("job_%d", i)
		msgID := fmt.Sprintf("msg_%d", i)
		watchID := fmt.Sprintf("watch_cap_%d", i)
		watchGen := fmt.Sprintf("gen_cap_%d", i)
		rec := &JobRecord{
			JobID: jobID,
			Provenance: &provenance.Causal{
				WatchKeys:         []provenance.WatchKey{{WatchID: watchID, WatchGeneration: watchGen}},
				Chain:             []provenance.Entry{{Kind: "watch", WatchID: watchID, WatchGeneration: watchGen, DeliveryID: delivery, SessionID: "sess_cap", JobID: jobID}},
				FireKeys:          []provenance.FireKey{{WatchID: watchID, WatchGeneration: watchGen, DeliveryID: delivery}},
				SessionMessageIDs: []string{msgID},
			},
		}
		repeated.share(rec)
		if repeated.lineageCount > maxInternedLineages || len(repeated.lineages) > maxInternedLineages {
			t.Fatalf("after %d lineages: lineageCount=%d len(lineages)=%d, want <= %d", i+1, repeated.lineageCount, len(repeated.lineages), maxInternedLineages)
		}
		if len(repeated.strings) > maxInternedStrings {
			t.Fatalf("after %d lineages: len(strings)=%d, want <= %d", i+1, len(repeated.strings), maxInternedStrings)
		}
		for _, highCard := range []string{delivery, jobID, msgID} {
			if _, pinned := repeated.strings[highCard]; pinned {
				t.Fatalf("high-cardinality string %q was pinned in repeated.strings", highCard)
			}
		}
	}

	// Oldest lineage was evicted by FIFO; newest lineage is still interned.
	oldest := &JobRecord{
		Provenance: &provenance.Causal{
			WatchKeys:         []provenance.WatchKey{{WatchID: "watch_cap_0", WatchGeneration: "gen_cap_0"}},
			Chain:             []provenance.Entry{{Kind: "watch", WatchID: "watch_cap_0", WatchGeneration: "gen_cap_0", DeliveryID: "delivery_0", SessionID: "sess_cap", JobID: "job_0"}},
			FireKeys:          []provenance.FireKey{{WatchID: "watch_cap_0", WatchGeneration: "gen_cap_0", DeliveryID: "delivery_0"}},
			SessionMessageIDs: []string{"msg_0"},
		},
	}
	if _, stillCached := repeated.lineages[hashCausal(oldest.Provenance)]; stillCached {
		t.Error("oldest lineage was not evicted after exceeding maxInternedLineages")
	}

	newest := fmt.Sprintf("delivery_%d", total-1)
	newestJob := fmt.Sprintf("job_%d", total-1)
	newestMsg := fmt.Sprintf("msg_%d", total-1)
	newestWatch := fmt.Sprintf("watch_cap_%d", total-1)
	newestGen := fmt.Sprintf("gen_cap_%d", total-1)
	recA := &JobRecord{
		Provenance: &provenance.Causal{
			WatchKeys:         []provenance.WatchKey{{WatchID: newestWatch, WatchGeneration: newestGen}},
			Chain:             []provenance.Entry{{Kind: "watch", WatchID: newestWatch, WatchGeneration: newestGen, DeliveryID: newest, SessionID: "sess_cap", JobID: newestJob}},
			FireKeys:          []provenance.FireKey{{WatchID: newestWatch, WatchGeneration: newestGen, DeliveryID: newest}},
			SessionMessageIDs: []string{newestMsg},
		},
	}
	recB := &JobRecord{Provenance: provenance.Clone(recA.Provenance)}
	repeated.share(recA)
	repeated.share(recB)
	if recA.Provenance != recB.Provenance {
		t.Error("newest active lineage failed to share pointer")
	}

	// A digest collision leaves the incoming lineage unshared without replacing
	// the cached pointer or allocating a bucket slice.
	collider := &JobRecord{
		Provenance: &provenance.Causal{
			WatchKeys: []provenance.WatchKey{{WatchID: "watch_collide", WatchGeneration: "gen_collide"}},
		},
	}
	collideSum := hashCausal(collider.Provenance)
	sentinel := &provenance.Causal{
		WatchKeys: []provenance.WatchKey{{WatchID: "watch_sentinel", WatchGeneration: "gen_sentinel"}},
	}
	repeated.lineages[collideSum] = sentinel
	original := collider.Provenance
	repeated.share(collider)
	if collider.Provenance != original {
		t.Error("digest collision incorrectly replaced incoming lineage")
	}
	if repeated.lineages[collideSum] != sentinel {
		t.Error("digest collision overwrote existing cached lineage")
	}
}

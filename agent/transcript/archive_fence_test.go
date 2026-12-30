//go:build linux || darwin

package transcript

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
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

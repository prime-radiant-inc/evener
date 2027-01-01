//go:build linux || darwin

package transcript

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// A concurrent fork holds the same open file descriptions until exec closes
// the child's copies. Keep just this fixture's copies alive across release.
func keepForkCopies(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	want := info.Sys().(*syscall.Stat_t)
	fds, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range fds {
		fd, err := strconv.Atoi(entry.Name())
		var st syscall.Stat_t
		if err != nil || syscall.Fstat(fd, &st) != nil || st.Dev != want.Dev || st.Ino != want.Ino {
			continue
		}
		dup, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = unix.Close(dup) })
		found = true
	}
	if !found {
		t.Fatalf("no open descriptor for %s", path)
	}
}

func TestIdleRemovalAfterWriterClose(t *testing.T) {
	t.Parallel()
	w, path := newRecordWriter(t)
	keepForkCopies(t, path)
	if release, err := GuardRemoval(path); !errors.Is(err, syscall.EWOULDBLOCK) {
		if release != nil {
			release()
		}
		t.Fatalf("sweep over live writer: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatalf("sweep after close: %v", err)
	}
	release()
	next, err := OpenWriter(path)
	if err != nil {
		t.Fatalf("resume after close: %v", err)
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestIdleCreationDuringRemoval(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "history")
	stage := filepath.Join(dir, ".history.idle-stage")
	if err := os.WriteFile(stage, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := os.Lstat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abandoned stage: %v", err)
	}
	if w, err := NewWriter(path, sharedFileHeader); !errors.Is(err, syscall.EWOULDBLOCK) {
		if w != nil {
			_ = w.Close()
		}
		t.Fatalf("created during sweep: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path became visible: %v", err)
	}
	keepForkCopies(t, filepath.Join(dir, ".history.history-lock"))
	release()
	w, err := NewWriter(path, sharedFileHeader)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestIdleRemovalUnderAdmission(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Mkdir(schema.SessionsDir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	id := sharedFileHeader.SessionID
	path := schema.SessionTranscriptPath(dir, id)
	admitted, _, err := schema.AdmitTranscript(t.Context(), dir, id)
	if err != nil {
		t.Fatal(err)
	}
	defer admitted()
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if w, err := NewWriter(path, sharedFileHeader); !errors.Is(err, syscall.EWOULDBLOCK) {
		if w != nil {
			_ = w.Close()
		}
		t.Fatalf("creation during deletion: %v", err)
	}
	sibling := sharedFileHeader
	sibling.SessionID = identifier.MustNewSessionID()
	w, err := NewWriter(schema.SessionTranscriptPath(dir, sibling.SessionID), sibling)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	release()
	if publish, err := schema.TryPublishTranscript(dir, id); !errors.Is(err, schema.ErrTranscriptBusy) {
		if publish != nil {
			publish()
		}
		t.Fatalf("sweep released admission: %v", err)
	}
	keepForkCopies(t, filepath.Join(schema.SessionsDir(dir), "."+id+".history-lock"))
	admitted()
	// The offline upgrader must also be able to guard the destination.
	publish, err := schema.TryPublishTranscript(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	defer publish()
	done, err := GuardRemoval(path)
	if err != nil {
		t.Fatal(err)
	}
	done()
}

func TestIdlePublicationReleasesMetadata(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Mkdir(schema.SessionsDir(dir), 0700); err != nil {
		t.Fatal(err)
	}
	id := sharedFileHeader.SessionID
	path := filepath.Join(schema.SessionsDir(dir), id+schema.SessionMetaLockSuffix)
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		ok, err := schema.TryWithSessionMetaWriteLock(dir, id, func() error {
			keepForkCopies(t, path)
			return nil
		})
		if !ok || err != nil {
			t.Fatalf("metadata acquisition: %v, %v", ok, err)
		}
	}
}

func TestIdleForkPublication(t *testing.T) {
	w, path := newRecordWriter(t)
	defer w.Close()
	busy := func() {
		t.Helper()
		if release, err := GuardRemoval(path); !errors.Is(err, syscall.EWOULDBLOCK) {
			if release != nil {
				release()
			}
			t.Fatalf("sweep over writer: %v", err)
		}
	}
	busy()
	created, done, err := HoldForPublication(path)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	r := idleRecord(t, w, "first")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	busy()
	keepForkCopies(t, path)
	done()
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if now, err := os.Stat(path); err != nil || !os.SameFile(created, now) {
		t.Fatalf("fork identity: %v", err)
	}
	id := sharedFileHeader.SessionID
	if err := CheckForkOutput(path, id, r.Length); err != nil {
		t.Fatal(err)
	}
	if CheckForkOutput(path, id, 0) == nil || CheckForkOutput(path, id+"2", r.Length) == nil {
		t.Fatal("rollback accepted another writer's output")
	}
}

func TestIdleRemovalReleasesBody(t *testing.T) {
	t.Parallel()
	path := newSharedFileTranscript(t)
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	keepForkCopies(t, path)
	release()
	guard, err := GuardRemoval(path)
	if err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	guard()
}

func TestIdleRemovalDuringStaging(t *testing.T) {
	path := newSharedFileTranscript(t)
	stage := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".idle-stage")
	f, err := os.OpenFile(stage, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stage); err != nil {
		t.Fatalf("swept a live stage: %v", err)
	}
}

func openReapSessions(t *testing.T) *os.File {
	t.Helper()
	path := schema.SessionsDir(t.TempDir())
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	return dir
}

func TestReapIdleStage(t *testing.T) {
	t.Parallel()
	dir := openReapSessions(t)
	id := identifier.MustNewSessionID()
	path := filepath.Join(dir.Name(), id+schema.SessionTranscriptSuffix)
	header := sharedFileHeader
	header.SessionID = id
	w, err := NewWriter(path, header)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for _, stage := range []string{idleStagePath(path), restoreStagePath(path)} {
		f, err := os.OpenFile(stage, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		for _, live := range []bool{true, false} {
			if !live {
				keepForkCopies(t, stage)
				if err := lockTranscript(f, unix.LOCK_UN); err != nil {
					t.Fatal(err)
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if tried, err := ReapIdleStage(dir, filepath.Base(stage)); err != nil || !tried {
				t.Fatalf("reap %q, live=%t: tried=%t, err=%v", stage, live, tried, err)
			}
			if _, err := os.Lstat(stage); live && err != nil || !live && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stage %q, live=%t: %v", stage, live, err)
			}
		}
	}
	idleRecord(t, w, "after cleanup")
}

func TestReapIdleStageYieldsToDeletion(t *testing.T) {
	t.Parallel()
	dir := openReapSessions(t)
	root, id := filepath.Dir(dir.Name()), identifier.MustNewSessionID()
	path := schema.SessionTranscriptPath(root, id)
	stage := restoreStagePath(path)
	for _, p := range []string{path, stage} {
		if err := os.WriteFile(p, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	admitted, _, err := schema.AdmitTranscript(t.Context(), root, id)
	if err != nil {
		t.Fatal(err)
	}
	defer admitted()
	if tried, err := ReapIdleStage(dir, filepath.Base(stage)); !tried || err != nil {
		t.Fatalf("reap while admitted: tried=%t, err=%v", tried, err)
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatalf("maintenance entered during deletion: %v", err)
	}
	release, err := GuardRemoval(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stage after deletion guard: %v", err)
	}
}

func TestReapIdleStageRestoreCreating(t *testing.T) {
	t.Parallel()
	dir := openReapSessions(t)
	path := filepath.Join(dir.Name(), identifier.MustNewSessionID()+schema.SessionTranscriptSuffix)
	source, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	if err := syscall.Flock(int(source.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	// A foreground restore is exclusive on its source before creating the
	// stage. Its new descriptor cannot yet hold the stage lock at O_EXCL.
	stage, err := os.OpenFile(restoreStagePath(path), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.Close()
	if tried, err := ReapIdleStage(dir, filepath.Base(stage.Name())); !tried || err != nil {
		t.Fatalf("restore in progress: tried=%t, err=%v", tried, err)
	}
	if _, err := currentTranscriptFile(stage); err != nil {
		t.Fatal(err)
	}
}

func TestReapIdleStageRefusesAmbiguousFiles(t *testing.T) {
	t.Parallel()
	dir, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	stage := func() string {
		return idleStagePath(filepath.Join(dir.Name(), identifier.MustNewSessionID()+schema.SessionTranscriptSuffix))
	}
	foreign := filepath.Join(dir.Name(), "foreign")
	if err := os.WriteFile(foreign, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, create := range []func(string) error{
		func(path string) error { return os.Symlink(foreign, path) },
		func(path string) error { return os.Link(foreign, path) },
		func(path string) error { return syscall.Mkfifo(path, 0600) },
		func(path string) error { return os.Mkdir(path, 0700) },
		func(path string) error { return os.WriteFile(path, nil, os.ModeSticky|0600) },
	} {
		path := stage()
		if err := create(path); err != nil {
			t.Fatal(err)
		}
		if tried, err := ReapIdleStage(dir, filepath.Base(path)); err != nil || !tried {
			t.Fatalf("ambiguous stage: tried=%t, err=%v", tried, err)
		}
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("ambiguous stage %q: %v", path, err)
		}
	}
	for _, name := range []string{".bad.transcript.jsonl.idle-stage", filepath.Base(stage()) + ".bak", "../" + filepath.Base(stage()), "foreign"} {
		if tried, err := ReapIdleStage(dir, name); err != nil || tried {
			t.Fatalf("unrelated name %q: tried=%t, err=%v", name, tried, err)
		}
	}
}

func TestReapIdleStageDirectoryReplaced(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, schema.SessionsSubdir)
	name := idleStagePath(identifier.MustNewSessionID() + schema.SessionTranscriptSuffix)
	create := func() {
		t.Helper()
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	create()
	dir, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	moved := filepath.Join(root, "moved")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	create()
	if tried, err := ReapIdleStage(dir, name); err != nil || !tried {
		t.Fatalf("stale stage: tried=%t, err=%v", tried, err)
	}
	for _, parent := range []string{path, moved} {
		if _, err := os.Lstat(filepath.Join(parent, name)); err != nil {
			t.Fatal(err)
		}
	}
}

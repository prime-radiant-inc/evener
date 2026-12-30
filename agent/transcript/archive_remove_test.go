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

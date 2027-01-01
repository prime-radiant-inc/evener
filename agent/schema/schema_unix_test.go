//go:build unix

package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/internal/testwait"
)

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

// Whoever the umask lets read a session's records can read them after every
// save, not only the first.
func TestSavedRecordsLeaveTheirModeToTheUmask(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o027))
	dir := t.TempDir()
	for save := range 2 {
		if err := SaveSessionMeta(dir, SessionMeta{ID: powerLossSessionID}); err != nil {
			t.Fatal(err)
		}
		if _, err := NextBootGeneration(dir, powerLossSessionID, 0); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{SessionMetaPath(dir, powerLossSessionID), BootGenerationPath(dir, powerLossSessionID)} {
			if got := fileMode(t, path); got != 0o640 {
				t.Errorf("save %d: %s has mode %04o, want 0640", save+1, path, got)
			}
		}
	}
}

// TestLoadSessionMetaFS_SymlinkedIntermediateDirRefused (FU3 round 12, M3)
// asserts loadSessionMetaFS refuses to read session metadata when an
// intermediate directory on the meta path (sessions/) is a symlink pointing
// elsewhere. Pre-fix, loadSessionMetaFS only Lstat'd the leaf .meta.json;
// os.Lstat follows symlinks in intermediate components, so a symlinked
// sessions/ was invisible to the leaf-only check, and afero.ReadFile followed
// it to read metadata from an untrusted location. Post-fix, metaComponentWalk
// Lstats each intermediate between the bucket dir and the leaf, rejecting
// any symlink before the leaf is opened.
func TestLoadSessionMetaFS_SymlinkedIntermediateDirRefused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const id = "02wMz5Txv1C3Hut0M8GCeB"

	// Create a real sessions directory with a valid meta file.
	realSessions := filepath.Join(dir, "realSessions")
	if err := os.MkdirAll(realSessions, 0o755); err != nil {
		t.Fatal(err)
	}
	metaPath := filepath.Join(realSessions, id+".meta.json")
	if err := os.WriteFile(metaPath, []byte(`{"id":"`+id+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Replace sessions/ with a symlink to the real sessions directory. Both
	// the symlink and its target stay inside dir (the bucket root), so nothing
	// traverses above it.
	if err := os.Symlink(realSessions, filepath.Join(dir, SessionsSubdir)); err != nil {
		t.Fatal(err)
	}

	// loadSessionMetaFS must refuse: the sessions/ intermediate is a symlink.
	_, err := loadSessionMetaFS(afero.NewOsFs(), dir, id)
	if err == nil {
		t.Fatal("loadSessionMetaFS followed a symlinked sessions/ intermediate dir; should refuse")
	}
	if !errors.Is(err, ErrMetaSymlink) {
		t.Fatalf("expected symlink refusal, got: %v", err)
	}
}

// TestLoadSessionMetaFS_SymlinkedLeafRefusedByNoFollow (FU3 round 12, L6)
// asserts loadSessionMetaFS opens the meta file through a single O_NOFOLLOW
// descriptor that atomically refuses a symlink at the leaf, rather than
// Lstat-then-ReadFile which leaves a TOCTOU window. A symlinked .meta.json
// leaf is rejected by both the pre-fix Lstat check and the post-fix O_NOFOLLOW
// open, but the mechanisms produce distinct error messages: the pre-fix Lstat
// path returns "is a symlink", while the post-fix O_NOFOLLOW path returns
// "refusing to follow it" (ELOOP from the kernel). This test asserts the
// symlink refusal sentinel, so it fails on the pre-fix Lstat-then-ReadFile path.
func TestLoadSessionMetaFS_SymlinkedLeafRefusedByNoFollow(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		fs   func() afero.Fs
	}{
		{name: "os", fs: afero.NewOsFs},
		{
			name: "read_only_os",
			fs:   func() afero.Fs { return afero.NewReadOnlyFs(afero.NewOsFs()) },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			const id = "02wMz5Txv1C3Hut0M8GCeB"

			// Create a real sessions dir and a real meta file outside the leaf path.
			sessDir := filepath.Join(dir, SessionsSubdir)
			if err := os.MkdirAll(sessDir, 0o755); err != nil {
				t.Fatal(err)
			}
			realMeta := filepath.Join(dir, "real.meta.json")
			if err := os.WriteFile(realMeta, []byte(`{"id":"`+id+`"}`), 0o644); err != nil {
				t.Fatal(err)
			}

			// Replace the meta leaf with a symlink to the real file. The symlink stays
			// inside dir (the bucket root), so nothing traverses above it.
			leafPath := filepath.Join(sessDir, id+".meta.json")
			if err := os.Symlink(realMeta, leafPath); err != nil {
				t.Fatal(err)
			}

			// loadSessionMetaFS must refuse via O_NOFOLLOW (ELOOP), producing the
			// "refusing to follow it" message — not the pre-fix Lstat "is a symlink"
			// message. ReadOnlyFs wrapping OsFs passes paths through unchanged, so
			// readMetaFile must unwrap it and open through readFileNoFollowOS rather
			// than falling through to afero.ReadFile, which follows a symlinked leaf.
			_, err := loadSessionMetaFS(tc.fs(), dir, id)
			if err == nil {
				t.Fatalf("%s: loadSessionMetaFS followed a symlinked meta leaf; should refuse via O_NOFOLLOW", tc.name)
			}
			if !errors.Is(err, ErrMetaSymlink) {
				t.Fatalf("%s: expected symlink refusal, got: %v", tc.name, err)
			}
		})
	}
}

// awaitCrossProcessLock waits until a goroutine is inside the flock call the
// test's own descriptor holds back, and fails if the writer finishes instead.
func awaitCrossProcessLock(t *testing.T, done <-chan error) {
	t.Helper()
	dump := make([]byte, 1<<20)
	testwait.Until(t, "the writer to block on the cross-process lock", func() bool {
		select {
		case err := <-done:
			t.Fatalf("the write completed while another process held the lock (err=%v)", err)
		default:
		}
		for g := range strings.SplitSeq(string(dump[:runtime.Stack(dump, true)]), "\n\n") {
			if strings.Contains(g, "lockSessionMetaCrossProcess") && strings.Contains(g, "syscall.Flock") {
				return true
			}
		}
		return false
	})
}

// TestSaveSessionMetaWaitsForCrossProcessLock pins that the Revision
// load/increment/rename serializes against a writer in another process, not just
// the in-process striped mutex: while the session's lock file is held elsewhere,
// SaveSessionMeta must block, and must complete once it is released.
func TestSaveSessionMetaWaitsForCrossProcessLock(t *testing.T) {
	dir := t.TempDir()
	const id = "02wMz5Txv1C3Hut0M8GCeB"
	sessDir := filepath.Join(dir, "sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(sessDir, id+".meta.json.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- SaveSessionMeta(dir, SessionMeta{ID: id}) }()

	awaitCrossProcessLock(t, done)

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	err = testwait.Receive(t, "SaveSessionMeta to complete after the lock was released", done)
	if err != nil {
		t.Fatalf("SaveSessionMeta after releasing the lock: %v", err)
	}
}

// TestAppendSessionObservedByLoadsUnderCrossProcessLock pins HIGH 1: the append
// must read the current meta inside the cross-process lock, not before it. A
// writer in another process commits a newer name while this process is blocked
// on the lock; the append must merge ObservedBy onto the committed meta and must
// not write its pre-lock snapshot of the other fields back over it.
func TestAppendSessionObservedByLoadsUnderCrossProcessLock(t *testing.T) {
	dir := t.TempDir()
	const id = "02wMz5Txv1C3Hut0M8GCeB"
	const observer = "02wMz5Txv8Vo4rqb3QYZuV"
	if err := SaveSessionMeta(dir, SessionMeta{ID: id, Name: "original"}); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, "sessions", id+".meta.json.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- AppendSessionObservedBy(dir, id, observer) }()
	awaitCrossProcessLock(t, done)

	// Another process commits a newer revision with a different name, bypassing
	// the lock the way a racy writer would.
	newer := SessionMeta{ID: id, Name: "newer", Revision: 2}
	body, err := json.Marshal(newer)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sessions", id+".meta.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	err = testwait.Receive(t, "AppendSessionObservedBy to complete after the lock was released", done)
	if err != nil {
		t.Fatalf("append after release: %v", err)
	}

	got, err := LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "newer" {
		t.Fatalf("append wrote its pre-lock snapshot over the committed meta: Name=%q, want %q", got.Name, "newer")
	}
	if len(got.ObservedBy) == 0 {
		t.Fatal("append did not persist ObservedBy")
	}
}

// TestLockSessionMetaCrossProcessAppliesToOsFs pins the capability check: the
// production filesystem, afero.NewOsFs() (a *afero.OsFs), and the value form
// afero.OsFs{} must both engage the cross-process lock, while a non-OS afero.Fs
// must not claim locking it cannot provide. A mis-narrowed assertion silently
// disables production locking, so this guards the type switch directly.
func TestLockSessionMetaCrossProcessAppliesToOsFs(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	const id = "02wMz5Txv1C3Hut0M8GCeB"

	release, applied, err := lockSessionMetaCrossProcess(afero.NewOsFs(), dir, id)
	if err != nil {
		t.Fatalf("pointer OsFs: %v", err)
	}
	if !applied {
		t.Fatal("afero.NewOsFs() (pointer form) did not engage the cross-process lock")
	}
	release()

	release, applied, err = lockSessionMetaCrossProcess(afero.OsFs{}, dir, id)
	if err != nil {
		t.Fatalf("value OsFs: %v", err)
	}
	if !applied {
		t.Fatal("afero.OsFs{} (value form) did not engage the cross-process lock")
	}
	release()

	release, applied, err = lockSessionMetaCrossProcess(afero.NewMemMapFs(), dir, id)
	if err != nil {
		t.Fatalf("MemMapFs: %v", err)
	}
	if applied {
		t.Fatal("a non-OS afero.Fs claimed a cross-process lock it cannot provide")
	}
	release()
}

// The stripe is process-wide. Run alone so an unrelated writer cannot contend
// with the positive control.
func TestTranscriptAdmissionMetadata(t *testing.T) {
	const id = "admission-target"
	if dir := os.Getenv("EVENER_TEST_ADMISSION_HOLDER"); dir != "" {
		err := WithSessionMetaWriteLock(dir, id, func() error {
			ready := os.NewFile(3, "ready")
			defer ready.Close()
			if _, err := ready.Write([]byte{1}); err != nil {
				return err
			}
			_, err := io.Copy(io.Discard, os.Stdin)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	dir := t.TempDir()
	path := filepath.Join(SessionsDir(dir), id+SessionMetaLockSuffix)
	if err := SaveSessionMeta(dir, SessionMeta{ID: id}); err != nil {
		t.Fatal(err)
	}
	try := func(t *testing.T, want bool) {
		t.Helper()
		const sibling = "admission-sibling"
		result := make(chan error, 1)
		go func() {
			releaseSibling, err := TryPublishTranscript(dir, sibling)
			if err != nil {
				result <- err
				return
			}
			publish, err := TryPublishTranscript(dir, id)
			if err != nil {
				releaseSibling()
				result <- err
				return
			}
			called := false
			ok, err := TryWithSessionMetaWriteLock(dir, id, func() error {
				called = true
				return nil
			})
			publish()
			releaseSibling()
			if ok != want || called != want {
				err = errors.New("unexpected metadata exclusion result")
			}
			result <- err
		}()
		if err := testwait.Receive(t, "nonblocking metadata attempt", result); err != nil {
			t.Fatal(err)
		}
		unlock, waited, err := AdmitTranscript(t.Context(), dir, sibling)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		if waited {
			t.Fatal("sibling blocked on a deferred publication")
		}
		if release, err := TryPublishTranscript(dir, sibling); err == nil {
			release()
			t.Fatal("publication admitted over a foreground owner")
		}
	}
	try(t, true)
	t.Run("stripe", func(t *testing.T) {
		mu := sessionMetaWriteLock(id)
		mu.Lock()
		defer mu.Unlock()
		try(t, false)
	})
	t.Run("other process", func(t *testing.T) {
		ready, signal, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer ready.Close()
		defer signal.Close()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestTranscriptAdmissionMetadata$")
		cmd.Env = append(os.Environ(), "EVENER_TEST_ADMISSION_HOLDER="+dir)
		cmd.ExtraFiles = []*os.File{signal}
		var diagnostic bytes.Buffer
		cmd.Stderr = &diagnostic
		hold, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = hold.Close()
			if err := cmd.Wait(); err != nil || diagnostic.Len() != 0 {
				t.Errorf("metadata holder: %v %s", err, diagnostic.Bytes())
			}
		}()
		_ = signal.Close()
		if _, err := io.ReadFull(ready, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		try(t, false)
	})
	try(t, true)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if ok, err := TryWithSessionMetaWriteLock(dir, id, nil); ok || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("absent sidecar: ok=%v err=%v", ok, err)
	}
	if err := os.Symlink(SessionMetaPath(dir, id), path); err != nil {
		t.Fatal(err)
	}
	if ok, err := TryWithSessionMetaWriteLock(dir, id, nil); ok || err == nil {
		t.Fatalf("symlink sidecar: ok=%v err=%v", ok, err)
	}
}

package hostlock

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestAcquireLock_Success(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.lock")
	rel, err := AcquireLock(path)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	rel()
}

func TestAcquireLock_FailsIfHeld(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.lock")
	rel1, err := AcquireLock(path)
	if err != nil {
		t.Fatalf("first AcquireLock: %v", err)
	}
	defer rel1()

	// Run the second attempt in a goroutine with a timeout so that a missing
	// LOCK_NB (which would cause flock to block indefinitely) surfaces as a
	// test failure rather than a deadlock that stalls the entire test binary.
	type result struct {
		rel func()
		err error
	}
	ch := make(chan result, 1)
	go func() {
		rel, err := AcquireLock(path)
		ch <- result{rel, err}
	}()

	select {
	case res := <-ch:
		if res.err == nil {
			if res.rel != nil {
				res.rel()
			}
			t.Fatal("second AcquireLock should fail while first is held")
		}
		// H002: verify the error comes from the flock stage, not some other path.
		if !errors.Is(res.err, syscall.EWOULDBLOCK) {
			t.Fatalf("expected flock error, got: %v", res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second AcquireLock blocked instead of returning an error (missing LOCK_NB?)")
	}
}

func TestAcquireLock_ReleaseUnblocks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.lock")
	rel1, err := AcquireLock(path)
	if err != nil {
		t.Fatalf("first AcquireLock: %v", err)
	}
	rel1()

	rel2, err := AcquireLock(path)
	if err != nil {
		t.Fatalf("second AcquireLock after release: %v", err)
	}
	rel2()
}

func TestAcquireLock_MkdirAllError(t *testing.T) {
	dir := t.TempDir()
	// Create a file where a directory is expected.
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(blocker, "hub.lock")
	_, err := AcquireLock(path)
	if err == nil {
		t.Fatal("expected error when parent is a file")
	}
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) || pathErr.Op != "mkdir" || pathErr.Path != blocker {
		t.Fatalf("expected mkdir lock parent error, got: %v", err)
	}
}

func TestAcquireLock_OpenFileError(t *testing.T) {
	dir := t.TempDir()
	// The lock parent exists (so MkdirAll succeeds), but the lock path
	// itself is a directory. Opening a directory O_RDWR returns EISDIR,
	// which even root cannot bypass, so OpenFile fails for everyone.
	path := filepath.Join(dir, "hub.lock")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := AcquireLock(path)
	if err == nil {
		t.Fatal("expected error when lock path is a directory")
	}
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) || pathErr.Op != "open" || pathErr.Path != path {
		t.Fatalf("expected open lock error, got: %v", err)
	}
}

// kata av1j: the collision error must name the lock path it lost. The
// remedy for a colliding harness is HOME isolation (the lock derives from
// UserHomeDir along with the run dir, state, and auth token, so faking HOME
// moves all four coherently) — but an operator can only reach that remedy
// if the error tells them WHICH lock file collided. A bare errno does not.
func TestAcquireLockCollisionErrorNamesPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hub.lock")
	rel, err := AcquireLock(path)
	if err != nil {
		t.Fatalf("first AcquireLock: %v", err)
	}
	defer rel()

	_, err = AcquireLock(path)
	if err == nil {
		t.Fatal("second AcquireLock succeeded, want collision")
	}
	if !strings.Contains(err.Error(), path) {
		t.Fatalf("collision error %q does not name the lock path %q", err, path)
	}
}

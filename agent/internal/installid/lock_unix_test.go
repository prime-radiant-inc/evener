package installid

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAcquireInstallationIDFileLock_OpenError(t *testing.T) {
	// Use a path in a non-existent directory that can't be created.
	_, _, err := acquireInstallationIDFileLock("/nonexistent/dir/lock")
	if err == nil {
		t.Fatal("expected error for non-existent directory")
	}
}

func TestAcquireInstallationIDFileLock_NotRegularFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.lock")
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err := acquireInstallationIDFileLock(path)
	if err == nil {
		t.Fatal("expected error when locking a directory, got nil")
	}
}

// A released lock can be taken again.
func TestInstallationIDFileLock_Release(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test_release.lock")
	lock, _, err := acquireInstallationIDFileLock(path)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	// Re-acquire after release should succeed.
	lock2, _, err := acquireInstallationIDFileLock(path)
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	if err := lock2.Release(); err != nil {
		t.Fatalf("second release: %v", err)
	}
}

// A lock another holder has is reported as contended, which is what makes the
// caller wait for it instead of giving up.
func TestAcquireInstallationIDFileLock_Contended(t *testing.T) {
	path := filepath.Join(t.TempDir(), "contended.lock")
	lock, _, err := acquireInstallationIDFileLock(path)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if _, contended, err := acquireInstallationIDFileLock(path); err == nil || !contended {
		t.Errorf("second acquire: contended = %t, err = %v, want a contended refusal", contended, err)
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("release: %v", err)
	}
}

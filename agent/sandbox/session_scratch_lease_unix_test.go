//go:build unix

package sandbox

import (
	"path/filepath"
	"syscall"
	"testing"
)

// TestAcquireScratchLeaseRefusesNonRegularFile: opening a FIFO succeeds, so
// the regular-file check is what refuses it as a lease.
func TestAcquireScratchLeaseRefusesNonRegularFile(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "lease.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	_, _, err := acquireScratchLease(fifoPath)
	if err == nil {
		t.Fatal("expected error for non-regular file")
	}
}

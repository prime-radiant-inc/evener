//go:build linux || darwin

package sandbox

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A config include naming a FIFO or a device is not read, so classification
// neither blocks nor reads without bound.
func TestClassifyDoesNotReadAnIncludeThatIsAFIFOOrDevice(t *testing.T) {
	requireGit(t)
	cwd := materializeWorkspace(t, MainCheckout)
	fifo := filepath.Join(cwd, "fifo")
	if err := unix.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	fifoLink, deviceLink := filepath.Join(cwd, "fifo-link"), filepath.Join(cwd, "device-link")
	symlink(t, fifo, fifoLink)
	symlink(t, "/dev/zero", deviceLink)
	// Written directly: git itself would block reading the FIFO include.
	config := filepath.Join(cwd, ".git", "config")
	f, err := os.OpenFile(config, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("[include]\n\tpath = " + fifo + "\n\tpath = /dev/zero\n\tpath = " + fifoLink + "\n\tpath = " + deviceLink + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ClassifyWorkspace(cwd, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ClassifyWorkspace: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("classification blocked on a FIFO or device include")
	}
}

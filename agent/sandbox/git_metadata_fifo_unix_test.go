//go:build unix

package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/gittest"
)

// gitPointerStallTripwire bounds sandbox classification of a FIFO .git entry.
// A regular pointer classifies in microseconds; anything near this is the
// blocked open the finding names.
const gitPointerStallTripwire = 10 * time.Second

// TestClassifyWorkspaceDoesNotBlockOnAFIFOPointer pins that sandbox policy
// classification answers instead of blocking when a workspace-controlled .git
// entry is not a regular file.
func TestClassifyWorkspaceDoesNotBlockOnAFIFOPointer(t *testing.T) {
	dir := clean(t.TempDir())
	fifoPath := filepath.Join(dir, ".git")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Skipf("named pipes unavailable here: %v", err)
	}
	// A readerless FIFO is the stall: a blocking open of the read end waits
	// for a writer that never comes. The tripwire attaches a writer on failure
	// so the parked goroutine is released and the package can exit cleanly.
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			if f, err := os.OpenFile(fifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				_ = f.Close()
			}
		})
	}

	done := make(chan error, 1)
	go func() {
		_, err := ClassifyWorkspace(dir, nil)
		done <- err
	}()
	select {
	case err := <-done:
		release()
		if err == nil {
			t.Fatal("classified a FIFO .git entry; it must be refused")
		}
	case <-time.After(gitPointerStallTripwire):
		release()
		t.Fatal("sandbox classification blocked on a FIFO .git entry")
	}
}

// TestRestrictedStartsWhenTheToolchainCheckoutsConfigIsAFifo: a Go SDK built
// from a source checkout keeps that checkout's git directory. Deciding whether
// the toolchain lies in another worktree reads that checkout's git entry only:
// opening its config would wait forever on a FIFO placed there.
func TestRestrictedStartsWhenTheToolchainCheckoutsConfigIsAFifo(t *testing.T) {
	t.Parallel()
	cwd := mainRepo(t)
	checkout := filepath.Join(t.TempDir(), "go-src")
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, checkout, "init", "-q")
	config := filepath.Join(checkout, ".git", "config")
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(config, 0o600); err != nil {
		t.Fatal(err)
	}
	toolchain := filepath.Join(checkout, "go")
	if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	host := darwinSeatbeltHost()
	host.GoRoot = toolchain
	began := time.Now()
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, host, cwd)
	if err != nil {
		t.Fatalf("Resolve(restricted): %v", err)
	}
	if elapsed := time.Since(began); elapsed > 10*time.Second {
		t.Errorf("resolving took %s; it waited on the toolchain checkout's config", elapsed)
	}
	if !slices.Contains(rp.Spawned.ReadRoots, toolchain) {
		t.Errorf("a toolchain kept in a repository of its own was not granted: %v", rp.Spawned.ReadRoots)
	}
}

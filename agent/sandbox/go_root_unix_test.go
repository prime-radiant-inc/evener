//go:build unix

package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/gittest"
)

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

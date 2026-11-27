package execenv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestEnsureSessionScratchOpensNamedScratchOnce pins the eager named-scratch
// contract: a session-named environment opens its directory in the root
// session's tree eagerly and reports it, a second call reuses it without
// minting another, and the path is the one spawned commands already receive.
func TestEnsureSessionScratchOpensNamedScratchOnce(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	canonicalBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", base, err)
	}
	env := NewLocalExecutionEnvironment(t.TempDir())
	env.sandboxTmpBase = base
	env.SetScratchIdentity("EAGERROOT", "EAGERSESS")
	t.Cleanup(func() {
		env.Cleanup()
		_ = env.DisposeSessionScratch()
	})

	dir, created, err := env.EnsureSessionScratch()
	if err != nil {
		t.Fatalf("EnsureSessionScratch: %v", err)
	}
	if !created {
		t.Fatal("first EnsureSessionScratch did not report a newly provisioned scratch")
	}
	want := filepath.Join(canonicalBase, "evener-scratch-EAGERROOT", "EAGERSESS")
	if dir != want {
		t.Fatalf("EnsureSessionScratch = %q, want the named scratch %q", dir, want)
	}
	if info, err := os.Lstat(dir); err != nil {
		t.Fatalf("stat scratch: %v", err)
	} else if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("scratch %q is not a real directory: %v", dir, info.Mode())
	}
	if got := env.SessionScratchDir(); got != dir {
		t.Fatalf("SessionScratchDir = %q, want the provisioned %q", got, dir)
	}

	again, createdAgain, err := env.EnsureSessionScratch()
	if err != nil {
		t.Fatalf("second EnsureSessionScratch: %v", err)
	}
	if createdAgain {
		t.Error("second EnsureSessionScratch reported a newly provisioned scratch")
	}
	if again != dir {
		t.Errorf("second EnsureSessionScratch = %q, want the first %q", again, dir)
	}
}

// TestEnsureSessionScratchTransientFailureDoesNotLatchOrFallBack pins the
// failure contract: a contended named scratch returns the error without
// latching the unsandboxed failure flag and without minting a disposable
// evener-sandbox-* directory, so a retry once the contention clears succeeds
// in the session's own directory.
func TestEnsureSessionScratchTransientFailureDoesNotLatchOrFallBack(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	canonicalBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", base, err)
	}
	worktree := t.TempDir()

	holder := NewLocalExecutionEnvironment(worktree)
	holder.sandboxTmpBase = base
	holder.SetScratchIdentity("CONTENDROOT", "CONTENDSESS")
	t.Cleanup(func() {
		holder.Cleanup()
		_ = holder.DisposeSessionScratch()
	})
	held, created, err := holder.EnsureSessionScratch()
	if err != nil || !created {
		t.Fatalf("holder EnsureSessionScratch: dir=%q created=%v err=%v", held, created, err)
	}
	_ = held

	env := NewLocalExecutionEnvironment(worktree)
	env.sandboxTmpBase = base
	env.SetScratchIdentity("CONTENDROOT", "CONTENDSESS")
	t.Cleanup(func() {
		env.Cleanup()
		_ = env.DisposeSessionScratch()
	})

	dir, created, err := env.EnsureSessionScratch()
	if err == nil {
		t.Fatal("EnsureSessionScratch opened a scratch whose lease another owner holds")
	}
	if created || dir != "" {
		t.Fatalf("contended EnsureSessionScratch = (%q, %v), want (\"\", false)", dir, created)
	}
	if env.unsandboxedScratchFailed {
		t.Error("a transient named-scratch failure latched unsandboxedScratchFailed")
	}
	env.scratchMu.Lock()
	provisioned := env.unsandboxedScratch
	env.scratchMu.Unlock()
	if provisioned != nil {
		t.Errorf("a transient named-scratch failure left a provisioned scratch: %q", provisioned.Dir)
	}
	entries, err := os.ReadDir(canonicalBase)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", canonicalBase, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "evener-sandbox-") {
			t.Fatalf("a transient named-scratch failure minted a disposable scratch %q", entry.Name())
		}
	}
	if len(entries) != 1 || entries[0].Name() != "evener-scratch-CONTENDROOT" {
		t.Fatalf("scratch base holds %v, want only the contender's tree", entries)
	}

	// Clearing the contention lets the retry land in the same session directory.
	holder.scratchMu.Lock()
	holderScratch := holder.unsandboxedScratch
	holder.scratchMu.Unlock()
	if err := holderScratch.Retain(); err != nil {
		t.Fatalf("release holder lease: %v", err)
	}
	dir, created, err = env.EnsureSessionScratch()
	if err != nil {
		t.Fatalf("retry after contention cleared: %v", err)
	}
	if !created {
		t.Error("retry after contention cleared did not report a newly provisioned scratch")
	}
	want := filepath.Join(canonicalBase, "evener-scratch-CONTENDROOT", "CONTENDSESS")
	if dir != want {
		t.Errorf("retry scratch = %q, want %q", dir, want)
	}
}

// TestEnsureSessionScratchUnnamedMintsDisposable pins the unnamed/test shape:
// an environment with no scratch identity still provisions a disposable
// evener-sandbox-* directory eagerly, which is what stateless tests and
// library embeddings rely on.
func TestEnsureSessionScratchUnnamedMintsDisposable(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	canonicalBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", base, err)
	}
	env := NewLocalExecutionEnvironment(t.TempDir())
	env.sandboxTmpBase = base
	t.Cleanup(func() {
		env.Cleanup()
		_ = env.DisposeSessionScratch()
	})

	dir, created, err := env.EnsureSessionScratch()
	if err != nil {
		t.Fatalf("EnsureSessionScratch: %v", err)
	}
	if !created {
		t.Fatal("unnamed EnsureSessionScratch did not report a newly provisioned scratch")
	}
	if filepath.Dir(dir) != canonicalBase || !strings.HasPrefix(filepath.Base(dir), "evener-sandbox-") {
		t.Fatalf("unnamed scratch = %q, want a disposable directory in %q", dir, canonicalBase)
	}
	if _, createdAgain, err := env.EnsureSessionScratch(); err != nil || createdAgain {
		t.Fatalf("second unnamed EnsureSessionScratch: created=%v err=%v", createdAgain, err)
	}
}

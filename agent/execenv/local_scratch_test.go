package execenv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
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
	want := sandbox.SessionScratchDirPath(canonicalBase, "EAGERROOT", "EAGERSESS")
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
// disposable directory, so a retry once the contention clears succeeds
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
	user := sandbox.UserTempDir(canonicalBase)
	entries, err := os.ReadDir(user)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", user, err)
	}
	if len(entries) != 1 || entries[0].Name() != "scratch" {
		t.Fatalf("per-user directory holds %v, want only named scratch and no disposable one", entries)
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
	want := sandbox.SessionScratchDirPath(canonicalBase, "CONTENDROOT", "CONTENDSESS")
	if dir != want {
		t.Errorf("retry scratch = %q, want %q", dir, want)
	}
}

// TestEnsureSessionScratchUnnamedMintsDisposable pins the unnamed/test shape:
// an environment with no scratch identity still provisions a disposable
// directory eagerly, which is what stateless tests and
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
	if filepath.Dir(dir) != filepath.Join(sandbox.UserTempDir(canonicalBase), "disposable") {
		t.Fatalf("unnamed scratch = %q, want a disposable directory in %q", dir, canonicalBase)
	}
	if _, createdAgain, err := env.EnsureSessionScratch(); err != nil || createdAgain {
		t.Fatalf("second unnamed EnsureSessionScratch: created=%v err=%v", createdAgain, err)
	}
}

// A workspace that contains the temp dir still gets its scratch there.
func TestScratchInsideWorkspace(t *testing.T) {
	t.Parallel()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(base)
	env.sandboxTmpBase = base
	t.Cleanup(func() {
		env.Cleanup()
		_ = env.DisposeSessionScratch()
	})

	dir, _, err := env.EnsureSessionScratch()
	if err != nil {
		t.Fatalf("EnsureSessionScratch: %v", err)
	}
	if !strings.HasPrefix(dir, base+string(filepath.Separator)) {
		t.Fatalf("scratch = %q, want a path under the workspace's temp base %q", dir, base)
	}
}

//go:build unix

package execenv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/internal/testfs"
)

// resolvedTempBase is a test temp dir with its symlinks resolved, so it compares
// equal to the scratch paths minted under it. The macOS symlink mechanics live
// in testfs.CanonicalTempDir's doc.
func resolvedTempBase(t *testing.T) string {
	t.Helper()
	return testfs.CanonicalTempDir(t)
}

// killDetachedAtCleanup kills a detached command when the test ends and waits
// for it to be reaped.
func killDetachedAtCleanup(t *testing.T, started DetachedProcess) {
	t.Helper()
	t.Cleanup(func() {
		_ = syscall.Kill(started.PID, syscall.SIGKILL)
		select {
		case <-started.Done:
		case <-time.After(5 * time.Second):
			t.Error("detached command did not exit after SIGKILL")
		}
	})
}

// A session that swaps onto a clone of its environment (a worktree enter, exit
// or re-entry on resume) before minting any scratch must still mint its own
// named scratch there, not a disposable one.
func TestAdoptSessionScratchCarriesTheScratchName(t *testing.T) {
	base := resolvedTempBase(t)
	original := NewLocalExecutionEnvironment(t.TempDir())
	original.sandboxTmpBase = base
	original.SetScratchIdentity("ROOTY", "ROOTY")
	clone := original.WithWorkingDirectory(t.TempDir())
	clone.AdoptSessionScratch(original)
	if _, err := clone.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = clone.EndSessionScratch() })
	if got, want := filepath.Clean(clone.SessionScratchDir()), filepath.Join(base, "evener-scratch-ROOTY", "ROOTY"); got != want {
		t.Errorf("scratch after the swap = %q, want the session's named %q", got, want)
	}
}

// A resume reopens the session's named scratch inside EnableSandbox. When the
// wrapper then cannot be built, the scratch still belongs to the session: it is
// released and kept, never removed.
func TestFailedEnableSandboxKeepsANamedScratch(t *testing.T) {
	base := resolvedTempBase(t)
	home, lane := t.TempDir(), t.TempDir()
	env := NewLocalExecutionEnvironment(lane)
	env.sandboxTmpBase = base
	env.SetScratchIdentity("ROOTZ", "ROOTZ")
	scratch := filepath.Join(base, "evener-scratch-ROOTZ", "ROOTZ")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "notes.md"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	net := true
	noBinary := sandbox.HostFacts{OS: "linux", Home: home, BwrapCapable: true}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net}, noBinary, lane)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := env.EnableSandbox(&rp); err == nil {
		t.Fatal("EnableSandbox with no backend binary must fail")
	}
	if _, err := os.Stat(filepath.Join(scratch, "notes.md")); err != nil {
		t.Errorf("the failed EnableSandbox removed the session's named scratch: %v", err)
	}
	reopened, err := sandbox.OpenSessionScratch(base, lane, "ROOTZ", "ROOTZ")
	if err != nil {
		t.Fatalf("the failed EnableSandbox left the scratch's lease held: %v", err)
	}
	_ = reopened.Retain()
}

// TestEndSessionScratchKeepsANamedScratchAndPrunesItsCaches: a session's named
// scratch outlives the session's end (it goes when the hub archives the
// session), so the end prunes only the regenerable caches.
func TestEndSessionScratchKeepsANamedScratchAndPrunesItsCaches(t *testing.T) {
	base := resolvedTempBase(t)
	env := NewLocalExecutionEnvironment(t.TempDir())
	env.sandboxTmpBase = base
	env.SetScratchIdentity("ROOTX", "ROOTX")
	if _, err := env.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatal(err)
	}
	scratch := env.SessionScratchDir()
	if want := filepath.Join(base, "evener-scratch-ROOTX", "ROOTX"); filepath.Clean(scratch) != want {
		t.Fatalf("named scratch = %q, want %q", scratch, want)
	}
	if err := os.MkdirAll(filepath.Join(scratch, "gocache", "ab"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "notes.md"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := env.EndSessionScratch(); err != nil {
		t.Fatalf("EndSessionScratch: %v", err)
	}
	if _, err := os.Stat(filepath.Join(scratch, "notes.md")); err != nil {
		t.Errorf("the session end removed the named scratch's file: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(scratch, "gocache")); !os.IsNotExist(err) {
		t.Errorf("the session end kept the cache: %v", err)
	}
	// The next session with the same identity reopens it.
	next := NewLocalExecutionEnvironment(t.TempDir())
	next.sandboxTmpBase = base
	next.SetScratchIdentity("ROOTX", "ROOTX")
	if _, err := next.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatal(err)
	}
	if got := next.SessionScratchDir(); filepath.Clean(got) != filepath.Clean(scratch) {
		t.Errorf("resumed scratch = %q, want the same %q", got, scratch)
	}
	_ = next.EndSessionScratch()
}

func TestEndSessionScratchRemovesADisposableScratch(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	if _, err := env.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatal(err)
	}
	scratch := env.SessionScratchDir()
	if err := env.EndSessionScratch(); err != nil {
		t.Fatalf("EndSessionScratch: %v", err)
	}
	if _, err := os.Lstat(scratch); !os.IsNotExist(err) {
		t.Errorf("a scratch with no session identity survived the end: %v", err)
	}
}

func TestDisposeSessionScratchRemovesScratchAndTmp(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	if _, err := env.ExecCommand(context.Background(), "true", 5000, "", nil); err != nil {
		t.Fatal(err)
	}
	scratch, tmp := env.unsandboxedScratchDir(), env.unsandboxedTmpDir()
	if scratch == "" || tmp == "" {
		t.Fatalf("no scratch/tmp minted: %q %q", scratch, tmp)
	}
	if err := env.DisposeSessionScratch(); err != nil {
		t.Fatalf("DisposeSessionScratch: %v", err)
	}
	for _, dir := range []string{scratch, tmp} {
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Errorf("%s still present: %v", dir, err)
		}
	}
}

func TestDisposeSessionScratchKeepsADetachedCommandsTmp(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	if !env.DetachSupported() {
		t.Skip("detach unsupported here")
	}
	started, err := env.DetachCommand(context.Background(), "sleep 30", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	killDetachedAtCleanup(t, started)
	scratch, tmp := env.unsandboxedScratchDir(), env.unsandboxedTmpDir()
	if scratch == "" || tmp == "" {
		t.Fatalf("no scratch/tmp minted: %q %q", scratch, tmp)
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(tmp)) })
	if err := env.DisposeSessionScratch(); err != nil {
		t.Fatalf("DisposeSessionScratch: %v", err)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Errorf("detached command's TMPDIR %s removed: %v", tmp, err)
	}
	if _, err := os.Lstat(scratch); !os.IsNotExist(err) {
		t.Errorf("session scratch %s kept: %v", scratch, err)
	}
}

// TestDetachedCommandFromAConfinedEnvKeepsItsTMPDIR: an unsandboxed env whose
// file tools are confined names its private scratch as TMPDIR, and that scratch
// is deleted when the session ends; a detached command outlives the session, so
// its TMPDIR must be the world-usable container the disposal keeps.
func TestDetachedCommandFromAConfinedEnvKeepsItsTMPDIR(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	if err := env.EnableSandbox(&sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}); err != nil {
		t.Fatalf("EnableSandbox: %v", err)
	}
	if !env.DetachSupported() {
		t.Skip("detach unsupported here")
	}
	out := filepath.Join(t.TempDir(), "tmpdir.txt")
	started, err := env.DetachCommand(context.Background(), `printf %s "$TMPDIR" > `+out+`.part && mv `+out+`.part `+out+` && sleep 30`, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	killDetachedAtCleanup(t, started)
	data, ok := waitForTestFile(out, 10*time.Second)
	if !ok {
		t.Fatal("the detached command never wrote its TMPDIR")
	}
	tmpdir := string(data)
	if tmpdir == "" {
		t.Fatal("the detached command ran with no TMPDIR")
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(tmpdir)) })
	if err := env.DisposeSessionScratch(); err != nil {
		t.Fatalf("DisposeSessionScratch: %v", err)
	}
	if _, err := os.Stat(tmpdir); err != nil {
		t.Errorf("the detached command's TMPDIR %s was removed with the session's scratch: %v", tmpdir, err)
	}
}

func TestDetachedCommandHasNoScratchDirVar(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	if !env.DetachSupported() {
		t.Skip("detach unsupported here")
	}
	out := filepath.Join(t.TempDir(), "env.txt")
	if _, err := env.DetachCommand(context.Background(), "env > "+out+".part && mv "+out+".part "+out, "", nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.DisposeSessionScratch() })
	data, ok := waitForTestFile(out, 10*time.Second)
	if !ok {
		t.Fatal("the detached command never wrote its environment")
	}
	if strings.Contains(string(data), "EVENER_SCRATCH_DIR=") {
		t.Error("a detached command's environment names EVENER_SCRATCH_DIR, which is deleted when the session ends")
	}
	if !strings.Contains(string(data), "TMPDIR=") {
		t.Error("a detached command's environment lost TMPDIR")
	}
}

// A session that swaps onto a clone keeps the TMPDIR its commands already use,
// so what they cached there stays warm and one directory serves the session. The
// clone owns it from then on: ending the original leaves it, ending the clone
// removes it.
func TestAdoptSessionScratchMovesTheTmpContainer(t *testing.T) {
	original := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() { _ = original.DisposeSessionScratch() })
	tmp := original.unsandboxedTmpDir()
	if tmp == "" {
		t.Fatal("no TMPDIR container minted")
	}
	clone := original.WithWorkingDirectory(t.TempDir())
	t.Cleanup(func() { _ = clone.DisposeSessionScratch() })

	clone.AdoptSessionScratch(original)

	if got := clone.unsandboxedTmpDir(); got != tmp {
		t.Errorf("TMPDIR after the swap = %q, want the original's %q", got, tmp)
	}
	if err := original.DisposeSessionScratch(); err != nil {
		t.Fatalf("dispose the original: %v", err)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Errorf("the original's disposal removed the container it handed over: %v", err)
	}
	if err := clone.DisposeSessionScratch(); err != nil {
		t.Fatalf("dispose the clone: %v", err)
	}
	if _, err := os.Lstat(filepath.Dir(tmp)); !os.IsNotExist(err) {
		t.Errorf("the clone's disposal left the container: %v", err)
	}
}

// A child sharing the launch environment mints a container there while the
// session is away on a clone. Coming back must not change the child's TMPDIR or
// remove the one the session's own running commands use, repeated trips must not
// accumulate containers, and the environment's end removes both.
func TestAdoptSessionScratchKeepsBothTmpContainersInUse(t *testing.T) {
	launch := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() { _ = launch.DisposeSessionScratch() })
	sessionTmp := launch.unsandboxedTmpDir()
	var childTmp string
	for trip := range 3 {
		clone := launch.WithWorkingDirectory(t.TempDir())
		t.Cleanup(func() { _ = clone.DisposeSessionScratch() })
		clone.AdoptSessionScratch(launch)
		if got := clone.unsandboxedTmpDir(); got != sessionTmp {
			t.Fatalf("trip %d: the session's TMPDIR = %q, want %q", trip, got, sessionTmp)
		}
		got := launch.unsandboxedTmpDir()
		if trip == 0 {
			childTmp = got
			if childTmp == "" || childTmp == sessionTmp {
				t.Fatalf("the child's TMPDIR = %q, want one beside the session's %q", childTmp, sessionTmp)
			}
		}
		if got != childTmp {
			t.Fatalf("trip %d: the child's TMPDIR = %q, want %q", trip, got, childTmp)
		}
		launch.AdoptSessionScratch(clone)
		if got := launch.unsandboxedTmpDir(); got != childTmp {
			t.Fatalf("trip %d: the return changed the child's TMPDIR to %q, want %q", trip, got, childTmp)
		}
		if err := clone.DisposeSessionScratch(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(sessionTmp); err != nil {
			t.Fatalf("trip %d: the session's TMPDIR went with the clone: %v", trip, err)
		}
	}
	if err := launch.DisposeSessionScratch(); err != nil {
		t.Fatalf("DisposeSessionScratch: %v", err)
	}
	for _, dir := range []string{sessionTmp, childTmp} {
		if _, err := os.Lstat(filepath.Dir(dir)); !os.IsNotExist(err) {
			t.Errorf("container of %s survived the session's end: %v", dir, err)
		}
	}
}

// A detached command keeps its TMPDIR however many times the session swaps
// environments before it ends.
func TestAdoptedTmpContainerKeepsADetachedCommandsTmp(t *testing.T) {
	original := NewLocalExecutionEnvironment(t.TempDir())
	if !original.DetachSupported() {
		t.Skip("detach unsupported here")
	}
	started, err := original.DetachCommand(context.Background(), "sleep 30", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	killDetachedAtCleanup(t, started)
	tmp := original.unsandboxedTmpDir()
	if tmp == "" {
		t.Fatal("no TMPDIR container minted")
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(tmp)) })
	clone := original.WithWorkingDirectory(t.TempDir())
	clone.AdoptSessionScratch(original)
	if got := clone.unsandboxedTmpDir(); got != tmp {
		t.Errorf("TMPDIR after the swap = %q, want the original's %q", got, tmp)
	}
	for _, env := range []*LocalExecutionEnvironment{original, clone} {
		if err := env.DisposeSessionScratch(); err != nil {
			t.Fatalf("DisposeSessionScratch: %v", err)
		}
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Errorf("detached command's TMPDIR %s removed: %v", tmp, err)
	}
}

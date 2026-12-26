//go:build unix

package execenv

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/gittest"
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
	if got, want := filepath.Clean(clone.SessionScratchDir()), sandbox.SessionScratchDirPath(base, "ROOTY", "ROOTY"); got != want {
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
	scratch := sandbox.SessionScratchDirPath(base, "ROOTZ", "ROOTZ")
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
	reopened, err := sandbox.OpenSessionScratch(base, "ROOTZ", "ROOTZ")
	if err != nil {
		t.Fatalf("the failed EnableSandbox left the scratch's lease held: %v", err)
	}
	_ = reopened.Retain()
}

// sessionShapes are the ways a session's environment is provisioned: a nil
// policy leaves it unsandboxed.
var sessionShapes = []struct {
	name   string
	policy func(t *testing.T, home, lane string) *sandbox.ResolvedPolicy
}{
	{"unsandboxed", func(*testing.T, string, string) *sandbox.ResolvedPolicy { return nil }},
	{"write-blocked", func(*testing.T, string, string) *sandbox.ResolvedPolicy {
		return &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}
	}},
	{"sandboxed", func(t *testing.T, home, lane string) *sandbox.ResolvedPolicy {
		return resolvedAt(t, home, lane, sandbox.ModeWorkspaceWrite)
	}},
}

// namedSessionEnv builds an environment for session sessionID in rootID's tree,
// provisioned as policy says, with its scratch under base.
func namedSessionEnv(t *testing.T, base, lane, rootID, sessionID string, policy *sandbox.ResolvedPolicy) *LocalExecutionEnvironment {
	t.Helper()
	env := NewLocalExecutionEnvironment(lane)
	env.sandboxTmpBase = base
	env.SetScratchIdentity(rootID, sessionID)
	if policy != nil {
		if err := env.EnableSandbox(policy); err != nil {
			t.Fatalf("EnableSandbox: %v", err)
		}
	}
	// Building a command's environment is what provisions an unsandboxed session.
	_ = env.commandEnvironment(nil)
	return env
}

// Scratch is <base>/evener-<uid>/scratch/<root>/<session> and temp is
// <base>/evener-<uid>/tmp/<session>, sandboxed or not.
func TestSessionDirsMatchAcrossSandboxModes(t *testing.T) {
	requireSessionTmpPlatform(t)
	base := resolvedTempBase(t)
	world := canonicalWorldTemp(t)
	wantScratch := sandbox.SessionScratchDirPath(base, "ROOT", "S1")
	wantTmp := filepath.Join(sandbox.UserTempDir(world), "tmp", "S1")
	for _, shape := range sessionShapes {
		t.Run(shape.name, func(t *testing.T) {
			home, lane := t.TempDir(), t.TempDir()
			env := namedSessionEnv(t, base, lane, "ROOT", "S1", shape.policy(t, home, lane))
			t.Cleanup(func() { _ = env.DisposeSessionScratch() })

			var scratch, tmp string
			if env.Wrapper != nil {
				scratch, tmp = env.Wrapper.ScratchDir(), env.Wrapper.TmpDir()
			} else {
				vars := envToMap(env.commandEnvironment(nil))
				scratch, tmp = vars["EVENER_SCRATCH_DIR"], vars["TMPDIR"]
			}
			if scratch != wantScratch || env.SessionScratchDir() != wantScratch {
				t.Errorf("scratch = %q (reported %q), want %q", scratch, env.SessionScratchDir(), wantScratch)
			}
			if tmp != wantTmp {
				t.Errorf("temp = %q, want %q", tmp, wantTmp)
			}
		})
	}
}

// A session's named scratch outlives its end (it goes when the hub archives the
// session) and is reopened on resume; its temp directory, redirected tool caches
// and all, goes with the session.
func TestEndSessionScratchKeepsScratchDropsTemp(t *testing.T) {
	requireSessionTmpPlatform(t)
	for _, shape := range sessionShapes {
		t.Run(shape.name, func(t *testing.T) {
			base := resolvedTempBase(t)
			world := canonicalWorldTemp(t)
			home, lane := t.TempDir(), t.TempDir()
			env := namedSessionEnv(t, base, lane, "ROOTX", "ROOTX", shape.policy(t, home, lane))
			scratch := sandbox.SessionScratchDirPath(base, "ROOTX", "ROOTX")
			tmp := filepath.Join(sandbox.UserTempDir(world), "tmp", "ROOTX")
			cached := filepath.Join(tmp, ".evener-cache", "gocache", "x")
			if err := os.MkdirAll(filepath.Dir(cached), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{filepath.Join(scratch, "notes.md"), filepath.Join(tmp, "f"), cached} {
				if err := os.WriteFile(path, []byte("x"), 0o400); err != nil {
					t.Fatal(err)
				}
			}
			// The Go module cache is read-only, directories included.
			if err := os.Chmod(filepath.Dir(cached), 0o500); err != nil {
				t.Fatal(err)
			}

			if err := env.EndSessionScratch(); err != nil {
				t.Fatalf("EndSessionScratch: %v", err)
			}
			if _, err := os.Stat(filepath.Join(scratch, "notes.md")); err != nil {
				t.Errorf("the session end removed the named scratch's file: %v", err)
			}
			if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
				t.Errorf("the session end kept the temp directory: %v", err)
			}

			next := namedSessionEnv(t, base, lane, "ROOTX", "ROOTX", shape.policy(t, home, lane))
			t.Cleanup(func() { _ = next.DisposeSessionScratch() })
			if got := next.SessionScratchDir(); got != scratch {
				t.Errorf("resumed scratch = %q, want the same %q", got, scratch)
			}
		})
	}
}

// A re-rooted clone of a sandboxed environment shares its directories and owns
// neither; a session that swaps onto it takes ownership of both with it.
func TestSandboxedTempFollowsTheSwap(t *testing.T) {
	requireSessionTmpPlatform(t)
	base := resolvedTempBase(t)
	canonicalWorldTemp(t)
	home, lane := t.TempDir(), t.TempDir()
	original := namedSessionEnv(t, base, lane, "ROOTW", "ROOTW", resolvedAt(t, home, lane, sandbox.ModeWorkspaceWrite))
	t.Cleanup(func() { _ = original.DisposeSessionScratch() })
	tmp := original.Wrapper.TmpDir()
	cloneAt := func() *LocalExecutionEnvironment {
		dir, err := os.MkdirTemp(lane, "clone")
		if err != nil {
			t.Fatal(err)
		}
		clone := original.WithWorkingDirectory(dir)
		if clone.Wrapper == nil || clone.Wrapper.TmpDir() != tmp {
			t.Fatalf("a re-rooted clone must share the temp directory %q", tmp)
		}
		return clone
	}

	bystander := cloneAt()
	if err := bystander.DisposeSessionScratch(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("disposing a clone removed its parent's temp directory: %v", err)
	}

	clone := cloneAt()
	t.Cleanup(func() { _ = clone.DisposeSessionScratch() })
	clone.AdoptSessionScratch(original)
	if err := original.DisposeSessionScratch(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Fatalf("the original's disposal removed the directory it handed over: %v", err)
	}
	if err := clone.DisposeSessionScratch(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Errorf("the clone's disposal left the directory: %v", err)
	}
}

// An environment that could not make a temp directory exports the one it is
// handed later.
func TestAnAdoptedTempDirIsExportedAfterAFailure(t *testing.T) {
	requireSessionTmpPlatform(t)
	env := NewLocalExecutionEnvironment(t.TempDir())
	restore := sandbox.SetWorldTempBasesForTesting(nil)
	failed := env.ownedTmpDir()
	restore()
	if failed != "" {
		t.Fatalf("temp directory with no base to hold it = %q", failed)
	}
	worldTempForTest(t)
	other := NewLocalExecutionEnvironment(t.TempDir())
	want := other.ownedTmpDir()
	env.AdoptSessionScratch(other)
	t.Cleanup(func() { _ = env.DisposeSessionScratch() })
	if got := envToMap(env.commandEnvironment(nil))["TMPDIR"]; want == "" || got != want {
		t.Errorf("TMPDIR = %q, want the adopted directory %q", got, want)
	}
}

// An enforced sandbox needs both directories and keeps neither when it cannot
// have both. A write-blocked environment with no kernel wrapper takes whichever
// it can get.
func TestSandboxNeedsBothDirectories(t *testing.T) {
	requireSessionTmpPlatform(t)
	enforced := func(t *testing.T, env *LocalExecutionEnvironment) error {
		return env.EnableSandbox(resolvedAt(t, t.TempDir(), env.RootDir, sandbox.ModeWorkspaceWrite))
	}
	writeBlocked := &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}

	t.Run("no temp", func(t *testing.T) {
		t.Cleanup(sandbox.SetWorldTempBasesForTesting(nil))
		base := resolvedTempBase(t)
		env := NewLocalExecutionEnvironment(t.TempDir())
		env.sandboxTmpBase = base
		if err := enforced(t, env); err == nil {
			t.Fatal("an enforced sandbox with no temp directory must fail")
		}
		if env.Sandbox != nil || env.Wrapper != nil {
			t.Error("a failed EnableSandbox left the environment half sandboxed")
		}
		left, err := os.ReadDir(filepath.Join(sandbox.UserTempDir(base), "disposable"))
		if err != nil || len(left) != 0 {
			t.Errorf("a failed EnableSandbox left scratch behind: %v %v", left, err)
		}
		if err := env.EnableSandbox(writeBlocked); err != nil {
			t.Fatalf("write-blocked: %v", err)
		}
		t.Cleanup(func() { _ = env.DisposeSessionScratch() })
		if env.SessionScratchDir() == "" {
			t.Error("a write-blocked environment with no temp directory lost its scratch too")
		}
	})

	t.Run("no scratch", func(t *testing.T) {
		world := canonicalWorldTemp(t)
		env := NewLocalExecutionEnvironment(t.TempDir())
		env.sandboxTmpBase = world
		if err := os.Mkdir(sandbox.UserTempDir(world), 0o711); err != nil {
			t.Fatal(err)
		}
		for _, tree := range []string{"scratch", "disposable"} {
			if err := os.WriteFile(filepath.Join(sandbox.UserTempDir(world), tree), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := enforced(t, env); err == nil {
			t.Fatal("an enforced sandbox with no scratch must fail")
		}
		if left, _ := os.ReadDir(filepath.Join(sandbox.UserTempDir(world), "tmp")); len(left) != 0 {
			t.Errorf("a failed EnableSandbox left a temp directory behind: %v", left)
		}
		if err := env.EnableSandbox(writeBlocked); err != nil {
			t.Fatalf("write-blocked: %v", err)
		}
		t.Cleanup(func() { _ = env.DisposeSessionScratch() })
		tmp := envToMap(env.commandEnvironment(nil))["TMPDIR"]
		if !strings.HasPrefix(tmp, sandbox.UserTempDir(world)) {
			t.Errorf("a write-blocked environment with no scratch lost its temp directory too: TMPDIR = %q", tmp)
		}
	})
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
	scratch, tmp := env.unsandboxedScratchDir(), env.ownedTmpDir()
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
	scratch, tmp := env.unsandboxedScratchDir(), env.ownedTmpDir()
	if scratch == "" || tmp == "" {
		t.Fatalf("no scratch/tmp minted: %q %q", scratch, tmp)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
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

// TestDetachedCommandFromAConfinedEnvKeepsItsTMPDIR: a detached command
// outlives the session, so the temp directory it was given must survive the
// disposal that takes the session's scratch.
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
	data := awaitFileContent(t, out)
	tmpdir := string(data)
	if tmpdir == "" {
		t.Fatal("the detached command ran with no TMPDIR")
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpdir) })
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
	data := awaitFileContent(t, out)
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
func TestAdoptSessionScratchMovesTheTempDir(t *testing.T) {
	original := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() { _ = original.DisposeSessionScratch() })
	tmp := original.ownedTmpDir()
	if tmp == "" {
		t.Fatal("no TMPDIR directory minted")
	}
	clone := original.WithWorkingDirectory(t.TempDir())
	t.Cleanup(func() { _ = clone.DisposeSessionScratch() })

	clone.AdoptSessionScratch(original)

	if got := clone.ownedTmpDir(); got != tmp {
		t.Errorf("TMPDIR after the swap = %q, want the original's %q", got, tmp)
	}
	if err := original.DisposeSessionScratch(); err != nil {
		t.Fatalf("dispose the original: %v", err)
	}
	if _, err := os.Stat(tmp); err != nil {
		t.Errorf("the original's disposal removed the directory it handed over: %v", err)
	}
	if err := clone.DisposeSessionScratch(); err != nil {
		t.Fatalf("dispose the clone: %v", err)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Errorf("the clone's disposal left the directory: %v", err)
	}
}

// A child sharing the launch environment mints a temp directory there while the
// session is away on a clone. Coming back must not change the child's TMPDIR or
// remove the one the session's own running commands use, repeated trips must not
// accumulate directories, and the environment's end removes both.
func TestAdoptSessionScratchKeepsBothTempDirsInUse(t *testing.T) {
	launch := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() { _ = launch.DisposeSessionScratch() })
	sessionTmp := launch.ownedTmpDir()
	var childTmp string
	for trip := range 3 {
		clone := launch.WithWorkingDirectory(t.TempDir())
		t.Cleanup(func() { _ = clone.DisposeSessionScratch() })
		clone.AdoptSessionScratch(launch)
		if got := clone.ownedTmpDir(); got != sessionTmp {
			t.Fatalf("trip %d: the session's TMPDIR = %q, want %q", trip, got, sessionTmp)
		}
		got := launch.ownedTmpDir()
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
		if got := launch.ownedTmpDir(); got != childTmp {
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
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Errorf("%s survived the session's end: %v", dir, err)
		}
	}
}

// A detached command keeps its TMPDIR however many times the session swaps
// environments before it ends.
func TestAdoptedTempDirKeepsADetachedCommandsTmp(t *testing.T) {
	original := NewLocalExecutionEnvironment(t.TempDir())
	if !original.DetachSupported() {
		t.Skip("detach unsupported here")
	}
	started, err := original.DetachCommand(context.Background(), "sleep 30", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	killDetachedAtCleanup(t, started)
	tmp := original.ownedTmpDir()
	if tmp == "" {
		t.Fatal("no TMPDIR directory minted")
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	clone := original.WithWorkingDirectory(t.TempDir())
	clone.AdoptSessionScratch(original)
	if got := clone.ownedTmpDir(); got != tmp {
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

// A temp dir inside a git checkout, for scratch, for temp, or because /tmp is
// itself in one, leaves the checkout's status as it was. The session still gets
// both directories there, and outside a checkout nothing is added.
func TestSessionDirsInACheckoutStayOutOfItsStatus(t *testing.T) {
	requireSessionTmpPlatform(t)
	shapes := map[string]func(t *testing.T, home, lane string) *sandbox.ResolvedPolicy{
		"unsandboxed": sessionShapes[0].policy,
		"sandboxed": func(t *testing.T, home, lane string) *sandbox.ResolvedPolicy {
			return resolvedAt(t, home, lane, sandbox.ModeReadOnly)
		},
	}
	for name, policy := range shapes {
		for _, inCheckout := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/checkout=%v", name, inCheckout), func(t *testing.T) {
				home, checkout := resolvedTempBase(t), resolvedTempBase(t)
				if inCheckout {
					gittest.Run(t, checkout, "init", "-q")
				}
				base := openTempBase(t, filepath.Join(checkout, "tmp"))
				t.Setenv("TMPDIR", base)
				t.Cleanup(sandbox.SetWorldTempBasesForTesting([]string{base}))
				env := namedSessionEnv(t, "", checkout, "ROOT", "S1", policy(t, home, checkout))
				t.Cleanup(func() { _ = env.DisposeSessionScratch() })
				scratch := env.SessionScratchDir()
				if scratch != sandbox.SessionScratchDirPath(base, "ROOT", "S1") {
					t.Fatalf("scratch = %q, want it in %q", scratch, base)
				}
				tmp := filepath.Join(sandbox.UserTempDir(base), "tmp", "S1")
				for _, dir := range []string{scratch, tmp} {
					if err := os.WriteFile(filepath.Join(dir, "notes"), nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if inCheckout {
					if status := gittest.Run(t, checkout, "status", "--porcelain", "--untracked-files=all"); status != "" {
						t.Errorf("the session changed the checkout's status:\n%s", status)
					}
				} else if _, err := os.Lstat(filepath.Join(sandbox.UserTempDir(base), ".gitignore")); err == nil {
					t.Error("an ignore file was written outside any checkout")
				}
			})
		}
	}
}

// A search in a session's own directories finds what is there, whichever
// checkout the temp directory lies in.
func TestSearchFindsFilesInSessionDirsInACheckout(t *testing.T) {
	requireSessionTmpPlatform(t)
	for _, engine := range []string{"rg", "native"} {
		t.Run(engine, func(t *testing.T) {
			checkout := resolvedTempBase(t)
			gittest.Run(t, checkout, "init", "-q")
			base := openTempBase(t, filepath.Join(checkout, "tmp"))
			t.Setenv("TMPDIR", base)
			t.Cleanup(sandbox.SetWorldTempBasesForTesting([]string{base}))
			env := namedSessionEnv(t, "", checkout, "ROOT", "S1", nil)
			t.Cleanup(func() { _ = env.DisposeSessionScratch() })
			scratch := env.SessionScratchDir()
			if engine == "native" {
				t.Setenv("PATH", t.TempDir())
			} else if _, err := env.findExecutable("rg"); err != nil {
				t.Skip("no ripgrep on this host")
			}
			for _, dir := range []string{scratch, filepath.Join(sandbox.UserTempDir(base), "tmp", "S1")} {
				if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("needle\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if out, err := env.Grep(context.Background(), "needle", dir, "", false, 10, "content"); err != nil || !strings.Contains(out, "needle") {
					t.Errorf("grep in %s: %q, %v", dir, out, err)
				}
				if found, err := env.Glob(context.Background(), "*.txt", dir); err != nil || len(found) != 1 {
					t.Errorf("glob in %s: %v, %v", dir, found, err)
				}
			}
		})
	}
}

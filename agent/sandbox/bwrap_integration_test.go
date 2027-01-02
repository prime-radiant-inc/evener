package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

// realBwrapRequiredEnv makes a skipped real-bwrap test a failure. CI sets it in
// the step that provisions bubblewrap, where a skip would report success for a
// check that never ran. sandboxtest.RealBwrap reads the same variable for the
// packages that build on this one.
const realBwrapRequiredEnv = "EVENER_TEST_REAL_BWRAP_REQUIRED"

// needsOverlayBwrap names the only tests that may skip where
// realBwrapRequiredEnv is set. They check the overlay cache strategy, and the
// bubblewrap that Ubuntu 24.04 packages for the CI runners has no overlay
// support.
var needsOverlayBwrap = map[string]bool{
	"TestBwrapCacheHoldingAWritableRootIsNotOverlaid":                true,
	"TestBwrapCacheSharingAWritableRootThroughASymlinkIsNotOverlaid": true,
	"TestEscapeCachePoisonIsolationOverlay":                          true,
}

// failIfSkipped turns a skip of t, for any reason, into a failure where
// realBwrapRequiredEnv is set.
func failIfSkipped(t *testing.T) {
	t.Helper()
	if os.Getenv(realBwrapRequiredEnv) == "" || needsOverlayBwrap[t.Name()] {
		return
	}
	t.Cleanup(func() {
		if t.Skipped() {
			t.Errorf("%s is set, so this test must run", realBwrapRequiredEnv)
		}
	})
}

// requireRealBwrap gates a test on a bwrap-capable host and skips under -short so
// the fast unit gate never shells out to bubblewrap. It returns real host facts
// (with the resolved bwrap path) for building a live wrapper.
func requireRealBwrap(t *testing.T) HostFacts {
	t.Helper()
	failIfSkipped(t)
	if testing.Short() {
		t.Skip("real-bwrap integration test skipped under -short")
	}
	facts := RealProber{}.Probe()
	if facts.OS != "linux" || !facts.BwrapCapable || facts.BwrapPath == "" {
		t.Skip("bwrap not capable on this host")
	}
	// The tests anchor their caches at a fixture home; the runner's own Go
	// settings would put real directories (on whatever filesystem the runner
	// keeps them) under the overlay instead.
	facts.GoPath, facts.GoModCache, facts.GoCache, facts.XDGCacheHome = "", "", "", ""
	return facts
}

// runWrapped resolves mode against real bwrap facts anchored at home, builds a
// live wrapper, wraps a `bash -c script` and runs it, returning combined output.
func runWrapped(t *testing.T, facts HostFacts, mode Mode, netOn bool, cwd, scratchDir, tmpDir, script string) (string, error) {
	t.Helper()
	net := netOn
	rp, err := Resolve(SandboxPolicy{Mode: mode, Network: &net}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve(%v): %v", mode, err)
	}
	return runWrappedPolicy(t, rp, cwd, scratchDir, tmpDir, script)
}

// runWrappedPolicy is runWrapped for a policy the caller already resolved.
func runWrappedPolicy(t *testing.T, rp ResolvedPolicy, cwd, scratchDir, tmpDir, script string) (string, error) {
	t.Helper()
	return runWrappedWithEnv(t, rp, cwd, scratchDir, tmpDir, nil, script)
}

// runWrappedWithEnv is runWrappedPolicy for a spawn whose inherited environment
// carries extra variables, as a login shell's would.
func runWrappedWithEnv(t *testing.T, rp ResolvedPolicy, cwd, scratchDir, tmpDir string, extraEnv []string, script string) (string, error) {
	t.Helper()
	w, err := NewWrapper(rp, rp.HostBwrapPath(), SessionDirs{Scratch: scratchDir, Tmp: tmpDir})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	argv := w.Wrap([]string{"/bin/bash", "-c", script}, cwd)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	// Mirror the real spawn sites: raise the sandbox env floor (TMPDIR + cache
	// redirect + secret drops) and inherit no extra fds.
	cmd.Env = ApplyEnvFloor(append(os.Environ(), extraEnv...), rp, SessionDirs{Scratch: scratchDir, Tmp: tmpDir}, rp.SessionDir)
	cmd.ExtraFiles = nil
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestBwrapLinkedWorktreeStarts covers verifier finding F2 end-to-end: a linked
// worktree's common .git is outside the worktree and read-only, so the sandbox
// must not try to pin a missing protected surface there (which would EROFS-abort).
// The fixture lives OUTSIDE /tmp because the sandbox mounts a fresh tmpfs over
// /tmp — a /tmp fixture's common dir would be shadowed and hide the bug.
func TestBwrapLinkedWorktreeStarts(t *testing.T) {
	facts := requireRealBwrap(t)

	// Keep the fixture outside /tmp, which the sandbox replaces with tmpfs.
	// /var/tmp also remains traversable when the test runner has elevated host
	// privileges that bubblewrap intentionally drops.
	base := overlayFixtureDir(t)

	main := filepath.Join(base, "main")
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, main, "init", "-q")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(base, "wt")
	gittest.Run(t, main, "worktree", "add", "-q", wt)
	cwd := identifier.ResolveClean(wt)

	facts.Home = t.TempDir()
	// If the sandbox aborts (EROFS on a dead pin), the command fails to start.
	out, err := runWrapped(t, facts, ModeWorkspaceWrite, true, cwd, t.TempDir(), t.TempDir(),
		`echo LWT-OK; git status --porcelain >/dev/null 2>&1; echo "git=$?"`)

	if err != nil {
		t.Fatalf("linked-worktree sandbox failed to start/run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "LWT-OK") {
		t.Errorf("linked-worktree sandbox did not run the command:\n%s", out)
	}
}

// TestBwrapReadOnlyTmpWorktreeStarts covers MED finding #5 end-to-end: a
// read-only session whose worktree lives under /tmp must still start. Read-only
// mode grants no write root, so without re-binding the cwd read-only after the
// /tmp tmpfs, --chdir into the shadowed worktree aborts the sandbox.
func TestBwrapReadOnlyTmpWorktreeStarts(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	cwd := tmpMainCheckout(t)
	out, err := runWrapped(t, facts, ModeReadOnly, true, cwd, t.TempDir(), t.TempDir(),
		`echo RO-OK; pwd`)

	if err != nil {
		t.Fatalf("read-only /tmp worktree sandbox failed to start: %v\n%s", err, out)
	}
	if !strings.Contains(out, "RO-OK") {
		t.Errorf("sandbox did not run the command:\n%s", out)
	}
	if !strings.Contains(out, cwd) {
		t.Errorf("pwd inside the sandbox must be the re-bound /tmp worktree %q:\n%s", cwd, out)
	}
}

// The /tmp remount must not happen before bwrap has created the mountpoints for
// the cwd and explicit read grants. Exercise real mount enforcement, including
// write-blocked restricted mode, without changing TMPDIR or widening grants.
func TestBwrapReadOnlyTmpRootsPreserveAccess(t *testing.T) {
	facts := requireRealBwrap(t)
	for _, tc := range []struct {
		name         string
		mode         Mode
		writeBlocked bool
	}{
		{"read-only", ModeReadOnly, false},
		{"write-blocked-restricted", ModeRestricted, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Explicit /tmp fixture: this regression is about mounts shadowed by
			// the private /tmp tmpfs, regardless of the test runner's TMPDIR.
			base, err := os.MkdirTemp("/tmp", "evener-bwrap-read-roots-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(base) })
			cwd := filepath.Join(base, "cwd")
			readRoot := filepath.Join(base, "read-grant")
			sessionTmp := filepath.Join(base, "session")
			for _, dir := range []string{cwd, readRoot, sessionTmp} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			// Keep git real: Resolve derives the grants from this checkout.
			gittest.Run(t, cwd, "init", "-q")
			for _, dir := range []string{cwd, readRoot} {
				if err := os.WriteFile(filepath.Join(dir, "readable"), []byte("fixture"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			f := facts
			f.Home = t.TempDir()
			policy := SandboxPolicy{Mode: tc.mode, WriteBlocked: tc.writeBlocked}
			grantArg := ""
			if tc.mode == ModeRestricted {
				policy.ExtraReadRoots = []string{readRoot}
				grantArg = readRoot
			}
			rp, err := Resolve(policy, f, cwd)
			if err != nil {
				t.Fatal(err)
			}
			w, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: sessionTmp})
			if err != nil {
				t.Fatal(err)
			}
			const script = `set -eu
test "$(cat "$1/readable")" = fixture
printf writable > "$3/written"
for dir in "$1" "$4"; do
    if (printf forbidden > "$dir/forbidden") 2>/dev/null; then exit 11; fi
done
if test -n "$2"; then
    test "$(cat "$2/readable")" = fixture
    if (printf forbidden > "$2/forbidden") 2>/dev/null; then exit 12; fi
fi
echo ACCESS-OK`
			argv := w.Wrap([]string{"/bin/bash", "-c", script, "read-roots-test", cwd, grantArg, sessionTmp, base}, cwd)
			cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
			cmd.Env = ApplyEnvFloor(os.Environ(), rp, SessionDirs{Scratch: sessionTmp, Tmp: sessionTmp}, rp.SessionDir)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("temporary read roots failed: %v\n%s", err, out)
			}
			if !strings.Contains(string(out), "ACCESS-OK") {
				t.Fatalf("access assertions did not finish: %s", out)
			}
			if data, err := os.ReadFile(filepath.Join(sessionTmp, "written")); err != nil || string(data) != "writable" {
				t.Fatalf("session scratch write not preserved: %q %v", data, err)
			}
			for _, dir := range []string{cwd, readRoot, base} {
				if _, err := os.Stat(filepath.Join(dir, "forbidden")); !os.IsNotExist(err) {
					t.Fatalf("unexpected write under %s: %v", dir, err)
				}
			}
		})
	}
}

func TestBwrapConfinesAndMasks(t *testing.T) {
	facts := requireRealBwrap(t)

	// A fake home with a credential file that MUST be invisible inside the sandbox.
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	const secret = "TOPSECRET-KEY-MATERIAL"
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id_ed25519"), []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	facts.Home = home

	cwd := materializeWorkspace(t, MainCheckout)
	sessionTmp := t.TempDir()

	script := strings.Join([]string{
		`echo "comm=$(cat /proc/1/comm)"`,
		`echo "secret=$(cat '` + filepath.Join(home, ".ssh", "id_ed25519") + `' 2>/dev/null)"`,
		`echo "sshdir=$(ls -A '` + filepath.Join(home, ".ssh") + `' 2>&1)"`,
	}, "; ")

	out, err := runWrapped(t, facts, ModeWorkspaceWrite, true, cwd, t.TempDir(), sessionTmp, script)
	if err != nil {
		t.Fatalf("wrapped command failed: %v\noutput:\n%s", err, out)
	}

	if strings.Contains(out, secret) {
		t.Errorf("credential content leaked into the sandbox:\n%s", out)
	}
	// PID 1 inside is the sandbox init, not a host process — host PID state is gone.
	if !strings.Contains(out, "comm=bwrap") {
		t.Errorf("expected /proc/1/comm to be the sandbox init (bwrap); host process state visible:\n%s", out)
	}
	// The masked ~/.ssh reads as empty (the tmpfs overlay), not the real dir.
	if !strings.Contains(out, "sshdir=") || strings.Contains(out, "id_ed25519") {
		t.Errorf("masked ~/.ssh must be an empty tmpfs, not the real credential dir:\n%s", out)
	}
}

func TestBwrapDeniesGitConfigWrite(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	cwd := materializeWorkspace(t, MainCheckout)
	sessionTmp := t.TempDir()

	script := strings.Join([]string{
		`git config --local core.hooksPath /tmp/evil 2>&1 | head -1`,
		`echo "config-exit=${PIPESTATUS[0]}"`,
		`echo "hook-write=$(echo pwned > '` + filepath.Join(cwd, ".git", "hooks", "post-commit") + `' 2>&1; echo exit=$?)"`,
	}, "; ")

	out, err := runWrapped(t, facts, ModeWorkspaceWrite, true, cwd, t.TempDir(), sessionTmp, script)
	if err != nil {
		t.Fatalf("wrapped command failed unexpectedly: %v\noutput:\n%s", err, out)
	}
	if strings.Contains(out, "config-exit=0") {
		t.Errorf("git config --local write into a sandboxed .git/config must fail:\n%s", out)
	}
	if strings.Contains(out, "hook-write=exit=0") {
		t.Errorf("writing a git hook must be denied inside the sandbox:\n%s", out)
	}
	// The real hook file must not exist on the host afterward.
	if _, err := os.Stat(filepath.Join(cwd, ".git", "hooks", "post-commit")); err == nil {
		t.Errorf("a git hook was persisted to the host despite the sandbox")
	}
}

// A policy outlives the worktrees that existed when it was resolved. bwrap makes
// every mountpoint it is asked for, so pinning a removed worktree's files would
// bring its registry entry back.
func TestBwrapLeavesARemovedWorktreeRemoved(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	cwd := materializeWorkspace(t, MainCheckout)
	gittest.Run(t, cwd, "commit", "-q", "--allow-empty", "-m", "init")
	lane := filepath.Join(t.TempDir(), "lane")
	gittest.Run(t, cwd, "worktree", "add", "-q", lane)
	network := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &network}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	policies := withControlPolicy(t, rp, cwd)
	gittest.Run(t, cwd, "worktree", "remove", lane)

	for name, rp := range policies {
		if out, err := runWrappedPolicy(t, rp, cwd, t.TempDir(), "", "true"); err != nil {
			t.Fatalf("%s: wrapped command: %v\n%s", name, err, out)
		}
		if _, err := os.Lstat(filepath.Join(cwd, ".git", "worktrees", "lane")); !os.IsNotExist(err) {
			t.Fatalf("%s: the sandbox brought back the removed worktree's registry entry (lstat err %v)", name, err)
		}
	}
}

// withControlPolicy returns rp and the control policy derived from it for the
// main checkout at cwd, by name.
func withControlPolicy(t *testing.T, rp ResolvedPolicy, cwd string) map[string]ResolvedPolicy {
	t.Helper()
	control, err := rp.ControlPolicy(cwd)
	if err != nil {
		t.Fatalf("ControlPolicy: %v", err)
	}
	return map[string]ResolvedPolicy{"session": rp, "control": *control}
}

// A session's command writes the config of no entry, whether it exists or not.
// Under the control policy, which registers new worktrees, an entry that exists
// when the command starts is pinned, one registered since the policy was resolved
// under a removed name too.
func TestBwrapPinsTheWorktreeEntriesThatExist(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	cwd := materializeWorkspace(t, MainCheckout)
	gittest.Run(t, cwd, "commit", "-q", "--allow-empty", "-m", "init")
	lanes := t.TempDir()
	for _, name := range []string{"kept", "removed", "readded"} {
		gittest.Run(t, cwd, "worktree", "add", "-q", filepath.Join(lanes, name))
	}
	network := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &network}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	policies := withControlPolicy(t, rp, cwd)
	gittest.Run(t, cwd, "worktree", "remove", filepath.Join(lanes, "removed"))
	gittest.Run(t, cwd, "worktree", "remove", filepath.Join(lanes, "readded"))
	gittest.Run(t, cwd, "worktree", "add", "-q", filepath.Join(lanes, "readded"), "readded")

	registry := filepath.Join(cwd, ".git", "worktrees")
	for _, name := range []string{"session", "control"} {
		for entry, exists := range map[string]bool{"kept": true, "readded": true, "removed": false, "never-registered": false} {
			writable := name == "control" && !exists
			dir := filepath.Join(registry, entry)
			out, err := runWrappedPolicy(t, policies[name], cwd, t.TempDir(), "",
				"mkdir -p '"+dir+"'; cd '"+dir+"' && for f in config config.worktree; do echo written > $f; done")
			if err != nil && writable {
				t.Errorf("%s: writing %s: %v\n%s", name, entry, err, out)
			}
			for _, leaf := range []string{"config", "config.worktree"} {
				if data, _ := os.ReadFile(filepath.Join(dir, leaf)); strings.Contains(string(data), "written") != writable {
					t.Errorf("%s: %s/%s on the host holds %q, want written %v", name, entry, leaf, data, writable)
				}
			}
		}
	}
}

// Only git's own registry is left unpinned like that. Another directory named
// worktrees can hold a file git's config includes before that file exists.
func TestBwrapPinsAMissingIncludeBelowADirectoryNamedWorktrees(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	cwd := materializeWorkspace(t, MainCheckout)
	included := filepath.Join(cwd, "worktrees", "missing", "included")
	gittest.Run(t, cwd, "config", "include.path", included)
	network := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &network}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	_, _ = runWrappedPolicy(t, rp, cwd, t.TempDir(), "", "mkdir -p '"+filepath.Dir(included)+"'; echo written > '"+included+"'")
	if data, _ := os.ReadFile(included); len(data) != 0 {
		t.Fatalf("the included file holds %q on the host", data)
	}
}

// A read-only sandbox whose workspace lives under /dev/shm must see the real
// workspace and refuse writes to it, as it does anywhere else. Without the
// re-bind, bwrap's fresh --dev tmpfs hid the workspace: the host file was
// missing and a write "succeeded" into a private directory that vanished.
func TestBwrapReadOnlyDevShmWorkspaceIsRealAndReadOnly(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	cwd := devShmMainCheckout(t)
	if err := os.WriteFile(filepath.Join(cwd, "host-marker"), []byte("HOST-MARKER"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runWrapped(t, facts, ModeReadOnly, true, cwd, t.TempDir(), t.TempDir(),
		`cat host-marker; echo; if echo x > sandbox-write 2>/dev/null; then echo WRITE-ALLOWED; else echo WRITE-DENIED; fi`)

	if err != nil {
		t.Fatalf("read-only /dev/shm sandbox failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "HOST-MARKER") {
		t.Errorf("the sandbox did not see the host workspace under /dev/shm:\n%s", out)
	}
	if !strings.Contains(out, "WRITE-DENIED") {
		t.Errorf("a read-only sandbox accepted a write to its /dev/shm workspace:\n%s", out)
	}
}

// A secret under /dev/shm stays hidden when its directory is re-bound into the
// sandbox: here the fake home is itself the read-only workspace under
// /dev/shm, so the cwd re-bind after --dev exposes it, and ~/.ssh must still be
// masked on top of it.
func TestBwrapMasksSecretsInsideADevShmWorkspace(t *testing.T) {
	facts := requireRealBwrap(t)
	home := devShmMainCheckout(t)
	facts.Home = home
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id_ed25519"), []byte("SHM-SECRET-KEY"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "visible"), []byte("SHM-VISIBLE"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runWrapped(t, facts, ModeReadOnly, true, home, t.TempDir(), t.TempDir(),
		`cat visible; echo; cat .ssh/id_ed25519 2>/dev/null; echo END`)

	if err != nil {
		t.Fatalf("read-only /dev/shm sandbox failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "SHM-VISIBLE") {
		t.Fatalf("the re-bound /dev/shm workspace is not visible, so the mask is untested:\n%s", out)
	}
	if strings.Contains(out, "SHM-SECRET-KEY") {
		t.Errorf("a secret under a re-bound /dev/shm workspace was readable in the sandbox:\n%s", out)
	}
}

// With the session scratch inside a read-only /dev/shm workspace, the
// workspace is read-only and the session scratch is still writable.
func TestBwrapSessionTmpInsideADevShmWorkspaceStaysWritable(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	cwd := devShmMainCheckout(t)
	sessionTmp := filepath.Join(cwd, "session-tmp")
	if err := os.Mkdir(sessionTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := runWrapped(t, facts, ModeReadOnly, true, cwd, t.TempDir(), sessionTmp,
		`if echo x > session-tmp/probe 2>/dev/null; then echo SCRATCH-WRITABLE; else echo SCRATCH-DENIED; fi; if echo x > workspace-probe 2>/dev/null; then echo WORKSPACE-WRITABLE; else echo WORKSPACE-DENIED; fi`)

	if err != nil {
		t.Fatalf("read-only /dev/shm sandbox failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "SCRATCH-WRITABLE") {
		t.Errorf("the session scratch inside a read-only /dev/shm workspace was not writable:\n%s", out)
	}
	if !strings.Contains(out, "WORKSPACE-DENIED") {
		t.Errorf("the read-only /dev/shm workspace accepted a write:\n%s", out)
	}
}

// A delegate is routinely handed files from its parent's session scratch, which
// lives beside its own in the root's scratch tree (#4170). The shell must see the
// tree read-only exactly where the file tools may read it, keep its own scratch
// writable, and still hide the rest of the host /tmp.
func TestBwrapShellSeesTheScratchTreeTheFileToolsRead(t *testing.T) {
	facts := requireRealBwrap(t)
	base, err := os.MkdirTemp("/tmp", "evener-bwrap-scratch-tree-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	base = identifier.ResolveClean(base)
	if !identifier.PathUnder(base, "/tmp") {
		t.Skipf("/tmp resolves to %q on this host; the private /tmp shadows nothing", base)
	}
	cwd := materializeWorkspace(t, MainCheckout)
	var scratch [2]string
	for i, session := range []string{"parent", "child"} {
		s, err := OpenSessionScratch(base, "root", session)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Cleanup() })
		scratch[i] = s.Dir
	}
	parentScratch, ownScratch := scratch[0], scratch[1]
	preserved := filepath.Join(parentScratch, "preserved.txt")
	olderPreserved := filepath.Join(olderScratch(t, base, "root", "parent"), "preserved.txt")
	elsewhere := filepath.Join(base, "elsewhere.txt")
	for _, f := range []string{preserved, olderPreserved, elsewhere} {
		if err := os.WriteFile(f, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	const script = `set -u
if test "$(cat "$1" 2>/dev/null)" = fixture; then echo PARENT-VISIBLE; fi
if test "$(cat "$5" 2>/dev/null)" = fixture; then echo OLDER-VISIBLE; fi
if (printf forbidden > "$2/forbidden") 2>/dev/null; then echo PARENT-WRITABLE; fi
if printf ok > "$3/written"; then echo OWN-WRITABLE; fi
if test -e "$4"; then echo ELSEWHERE-VISIBLE; fi`
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			f := facts
			f.Home = t.TempDir()
			rp, err := Resolve(SandboxPolicy{Mode: mode}, f, cwd)
			if err != nil {
				t.Fatal(err)
			}
			w, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: ownScratch})
			if err != nil {
				t.Fatal(err)
			}
			argv := w.Wrap([]string{"/bin/bash", "-c", script, "scratch-tree-test", preserved, parentScratch, ownScratch, elsewhere, olderPreserved}, cwd)
			cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
			cmd.Env = ApplyEnvFloor(os.Environ(), rp, SessionDirs{Scratch: ownScratch, Tmp: ownScratch}, rp.SessionDir)
			raw, err := cmd.CombinedOutput()
			out := string(raw)
			if err != nil {
				t.Fatalf("sandboxed command failed: %v\n%s", err, out)
			}
			if got, want := strings.Contains(out, "PARENT-VISIBLE"), rp.FileToolCanRead(preserved); got != want {
				t.Errorf("shell sees the parent's scratch file = %v, file tools may read it = %v; they must agree:\n%s", got, want, out)
			}
			if got, want := strings.Contains(out, "OLDER-VISIBLE"), rp.FileToolCanRead(olderPreserved); got != want {
				t.Errorf("shell sees the parent's scratch in an older tree = %v, file tools may read it = %v; they must agree:\n%s", got, want, out)
			}
			if strings.Contains(out, "PARENT-WRITABLE") {
				t.Errorf("the scratch tree must be read-only outside the session's own scratch:\n%s", out)
			}
			if !strings.Contains(out, "OWN-WRITABLE") {
				t.Errorf("the session's own scratch must stay writable:\n%s", out)
			}
			if strings.Contains(out, "ELSEWHERE-VISIBLE") {
				t.Errorf("host /tmp outside the scratch tree must stay hidden:\n%s", out)
			}
		})
	}
}

// Under real bwrap, a cache root holding an extra writable root is not
// overlaid: the write to the granted root persists, and a write elsewhere in
// that cache fails where it happens instead of vanishing with an overlay.
// Another cache that holds no write root stays overlaid (its write succeeds
// and is discarded).
func TestBwrapCacheHoldingAWritableRootIsNotOverlaid(t *testing.T) {
	facts := requireRealBwrap(t)
	if !facts.OverlaySupported {
		t.Skip("this bwrap has no overlay support")
	}
	home := overlayFixtureDir(t)
	cache := filepath.Join(home, ".cache")
	library := filepath.Join(cache, "library")
	npm := filepath.Join(home, ".npm")
	for _, dir := range []string{library, npm} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	facts.Home = home
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true), ExtraWritableRoots: []string{library}}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if rp.CacheStrategy != CacheOverlay {
		t.Skipf("cache strategy is %v, not overlay", rp.CacheStrategy)
	}
	w, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	script := `echo kept > "$1/kept"; echo private > "$3/private" && echo NPM-WRITABLE; if echo gone > "$2/stray" 2>/dev/null; then echo STRAY-WRITTEN; fi`
	argv := w.Wrap([]string{"/bin/sh", "-c", script, "overlay-test", library, cache, npm}, cwd)
	out, _ := exec.CommandContext(t.Context(), argv[0], argv[1:]...).CombinedOutput()
	if _, err := os.Stat(filepath.Join(library, "kept")); err != nil {
		t.Errorf("a write to the granted root must persist: %v\n%s", err, out)
	}
	if strings.Contains(string(out), "STRAY-WRITTEN") {
		t.Errorf("a write elsewhere in a cache holding a writable root must fail, not land in an overlay:\n%s", out)
	}
	if overlayLowerOK(w.Policy(), npm) {
		if !strings.Contains(string(out), "NPM-WRITABLE") {
			t.Errorf("a cache holding no writable root must stay overlaid and writable:\n%s", out)
		}
		if _, err := os.Stat(filepath.Join(npm, "private")); !os.IsNotExist(err) {
			t.Errorf("a write into an overlaid cache must be discarded: %v", err)
		}
	} else {
		// This host refuses the fixture's filesystem as an overlay lower, which is
		// exactly the case #4220 degrades: the cache is not overlaid, and the floor
		// sends what names it to the session temp directory instead.
		floored := ApplyEnvFloor([]string{"HOME=" + home}, w.Policy(), SessionDirs{Scratch: w.ScratchDir(), Tmp: w.ScratchDir()}, w.Policy().SessionDir)
		if v, _ := envValue(floored, "npm_config_cache"); !strings.HasPrefix(v, w.ScratchDir()+"/") {
			t.Errorf("a cache root this host cannot overlay must be redirected to the session temp directory, got %q", v)
		}
	}
}

// A cache root sharing storage with a writable root through another symlink
// is not overlaid either, and the write to the writable root persists.
func TestBwrapCacheSharingAWritableRootThroughASymlinkIsNotOverlaid(t *testing.T) {
	facts := requireRealBwrap(t)
	if !facts.OverlaySupported {
		t.Skip("this bwrap has no overlay support")
	}
	base := overlayFixtureDir(t)
	storage := filepath.Join(base, "storage")
	library := filepath.Join(storage, "cache", "library")
	if err := os.MkdirAll(library, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "links")
	if err := os.Symlink(storage, link); err != nil {
		t.Fatal(err)
	}
	facts.Home = filepath.Join(base, "home")
	facts.GoCache = filepath.Join(link, "cache")
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true), ExtraWritableRoots: []string{library}}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(rp.CacheRoots, facts.GoCache) {
		t.Errorf("a cache holding a writable root through a symlink must not be overlaid: %v", rp.CacheRoots)
	}
	w, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	argv := w.Wrap([]string{"/bin/sh", "-c", `echo kept > "$1/kept"`, "rebind-test", library}, cwd)
	if out, err := exec.CommandContext(t.Context(), argv[0], argv[1:]...).CombinedOutput(); err != nil {
		t.Fatalf("sandboxed command failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(library, "kept")); err != nil {
		t.Errorf("a write to the writable root must persist: %v", err)
	}
}

// The plugin store and the user skills directory are carved out of the masked
// ~/.config/evener read-only in every mode (#4171): the shell reads a plugin
// skill's files and runs its hook script, cannot write either, and still sees
// nothing else of ~/.config/evener.
func TestBwrapShellReadsEvenerContentThroughTheCredentialMask(t *testing.T) {
	facts := requireRealBwrap(t)
	// Outside /tmp, so the private /tmp tmpfs is not what hides the secret.
	home := overlayFixtureDir(t)
	cwd := materializeWorkspace(t, MainCheckout)
	for layout, write := range evenerContentLayouts {
		fx := write(t, filepath.Join(home, layout))
		for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
			t.Run(layout+"/"+mode.String(), func(t *testing.T) {
				f := facts
				f.Home = filepath.Join(home, layout)
				f.EvenerContentRoots = fx.contentRoots()
				rp, err := Resolve(SandboxPolicy{Mode: mode, InfraReadRoots: []string{fx.plugin}}, f, cwd)
				if err != nil {
					t.Fatal(err)
				}
				w, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: t.TempDir()})
				if err != nil {
					t.Fatal(err)
				}
				argv := w.Wrap(fx.scriptCommand("/bin/bash"), cwd)
				cmd := exec.CommandContext(t.Context(), argv[0], argv[1:]...)
				cmd.Env = ApplyEnvFloor(os.Environ(), rp, SessionDirs{Scratch: w.ScratchDir(), Tmp: w.ScratchDir()}, rp.SessionDir)
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("sandboxed command failed: %v\n%s", err, out)
				}
				assertEvenerContentOutput(t, string(out))
			})
		}
	}
}

// A read-only sandboxed shell writes to $TMPDIR and $EVENER_SCRATCH_DIR, cannot
// write elsewhere in /tmp, and cannot see another session's temp directory.
func TestBwrapReadOnlyShellWritesBothSessionDirs(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	cwd := tmpMainCheckout(t)
	worldBase(t)
	scratch, err := OpenSessionScratch(canonicalTempDir(t), "ROOT", "S1")
	if err != nil {
		t.Fatalf("OpenSessionScratch: %v", err)
	}
	t.Cleanup(func() { _ = scratch.Cleanup() })
	tmp, err := NewSessionTmp("S1", nil)
	if err != nil {
		t.Fatalf("NewSessionTmp: %v", err)
	}
	other, err := NewSessionTmp("S2", nil)
	if err != nil {
		t.Fatalf("NewSessionTmp: %v", err)
	}
	t.Cleanup(func() { _ = errors.Join(tmp.Remove(), other.Remove()) })

	out, err := runWrapped(t, facts, ModeReadOnly, true, cwd, scratch.Dir, tmp.Dir,
		`echo x > "$TMPDIR/f" && echo x > "$EVENER_SCRATCH_DIR/f" && echo WROTE
		 echo x > /tmp/elsewhere 2>/dev/null || echo DENIED
		 test -e '`+other.Dir+`' || echo HIDDEN`)
	if err != nil {
		t.Fatalf("sandboxed shell failed: %v\n%s", err, out)
	}
	for _, marker := range []string{"WROTE", "DENIED", "HIDDEN"} {
		if !strings.Contains(out, marker) {
			t.Errorf("missing %s:\n%s", marker, out)
		}
	}
	for _, dir := range []string{tmp.Dir, scratch.Dir} {
		if _, err := os.Stat(filepath.Join(dir, "f")); err != nil {
			t.Errorf("the shell's write did not reach the host: %v", err)
		}
	}
}

// TestBwrapWorkspaceGitDirStays: a confined command cannot rename the
// workspace's .git or a directory holding it, and everything else still moves.
// Both a workspace the namespace sees at its host path and one re-bound inside
// the private /tmp are covered.
func TestBwrapWorkspaceGitDirStays(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	for _, parent := range []string{"/var/tmp", "/tmp"} {
		base, err := os.MkdirTemp(parent, "sbxgitdir-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(base) })
		for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
			t.Run(strings.ReplaceAll(parent[1:], "/", "-")+"/"+mode.String(), func(t *testing.T) {
				checkWorkspaceGitDirStays(t, base, mode, facts,
					func(t *testing.T, rp ResolvedPolicy, cwd, script string) (string, bool) {
						t.Helper()
						out, err := runWrappedPolicy(t, rp, cwd, t.TempDir(), "", script)
						return out, err == nil
					})
			})
		}
	}
}

// GOROOT exported through a link to the toolchain ($HOME/go-current into
// $HOME/sdk/go) names a directory the sandbox does not expose: it grants the
// toolchain at its real path. go must therefore hear that path.
func TestBwrapRestrictedRunsGoWithAnExportedGOROOTThroughALink(t *testing.T) {
	facts := requireRealBwrap(t)

	// Outside /tmp, which the sandbox replaces with a tmpfs.
	base := overlayFixtureDir(t)

	toolchain := filepath.Join(base, "sdk", "go")
	if err := os.MkdirAll(filepath.Join(toolchain, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(toolchain, "pkg", "tool", "local"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(toolchain, "pkg", "tool", "local", "compile"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A stand-in for go that locates its toolchain as go does: GOROOT when it
	// is exported, else its own path with links resolved; and needs a tool
	// under it, as `go vet` needs vet.
	const goScript = "#!/bin/sh\nself=$(readlink -f \"$0\")\nroot=${GOROOT:-$(dirname \"$(dirname \"$self\")\")}\n" +
		"if [ -f \"$root/pkg/tool/local/compile\" ]; then echo \"root=$root\"; else echo \"go: no such tool compile at $root\" >&2; exit 2; fi\n"
	if err := os.WriteFile(filepath.Join(toolchain, "bin", "go"), []byte(goScript), 0o755); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(base, "go-current")
	if err := os.Symlink(toolchain, linked); err != nil {
		t.Fatal(err)
	}

	main := filepath.Join(base, "main")
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, main, "init", "-q")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(base, "wt")
	gittest.Run(t, main, "worktree", "add", "-q", wt)
	cwd := identifier.ResolveClean(wt)

	facts.Home = t.TempDir()
	facts.GoRoot = toolchain
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: &net}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve(restricted): %v", err)
	}
	out, err := runWrappedWithEnv(t, rp, cwd, t.TempDir(), t.TempDir(), []string{"GOROOT=" + linked},
		fmt.Sprintf("PATH=%s:/usr/bin:/bin; command -v go && go", filepath.Join(toolchain, "bin")))
	if err != nil {
		t.Fatalf("restricted sandbox failed to run go with GOROOT exported through a link: %v\n%s", err, out)
	}
	if want := "root=" + toolchain; !strings.Contains(out, want) {
		t.Errorf("go did not locate its toolchain through the exported GOROOT; want %q in:\n%s", want, out)
	}
}

// TestContractRealizedAgainstBwrap realizes the M1 golden contract against the
// REAL bwrap backend: for every sandboxed mode × net cell the contract says bwrap
// serves, it resolves against real host facts and a real git workspace, confirms
// the resolver picks BackendBwrap, then builds a live wrapper and runs a trivial
// command under it — proving the backend actually enforces the cell (PID-ns
// isolation holds; the command runs). This is the M3 counterpart to
// TestContractMatrix, which checks the resolver in the abstract.
func TestContractRealizedAgainstBwrap(t *testing.T) {
	facts := requireRealBwrap(t)

	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		for _, netOn := range []bool{true, false} {
			name := fmt.Sprintf("%s/net-%v", mode, netOn)
			t.Run(name, func(t *testing.T) {
				f := facts
				f.Home = t.TempDir()
				cwd := materializeWorkspace(t, MainCheckout)

				net := netOn
				rp, err := Resolve(SandboxPolicy{Mode: mode, Network: &net}, f, cwd)
				if err != nil {
					t.Fatalf("Resolve(%s, net=%v): %v", mode, netOn, err)
				}
				if rp.Backend != BackendBwrap {
					t.Fatalf("contract cell %s must resolve to bwrap, got %v", name, rp.Backend)
				}

				out, err := runWrapped(t, f, mode, netOn, cwd, t.TempDir(), t.TempDir(),
					`echo READY; echo comm=$(cat /proc/1/comm)`)

				if err != nil {
					t.Fatalf("confined command failed for %s: %v\n%s", name, err, out)
				}
				if !strings.Contains(out, "READY") {
					t.Errorf("%s: confined command did not run:\n%s", name, out)
				}
				if !strings.Contains(out, "comm=bwrap") {
					t.Errorf("%s: PID-ns isolation not in effect (PID 1 != bwrap):\n%s", name, out)
				}
			})
		}
	}
}

// nonTmpMainAndLanes materializes a main repo and n linked worktree lanes under
// the package dir (NOT /tmp): the sandbox mounts a fresh tmpfs over /tmp, so a
// /tmp lane would be shadowed and hide a real confinement result. Each lane gets a
// planted secret + marker file. Returns the main root and the lane paths.
func nonTmpMainAndLanes(t *testing.T, n int) (string, []string) {
	t.Helper()
	base := overlayFixtureDir(t)

	main := filepath.Join(base, "main")
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, main, "init", "-q")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")

	lanes := make([]string, n)
	for i := range lanes {
		lane := filepath.Join(base, "lane"+string(rune('a'+i)))
		gittest.Run(t, main, "worktree", "add", "-q", lane, "-b", "feat"+string(rune('a'+i)))
		lane = identifier.ResolveClean(lane)
		if err := os.WriteFile(filepath.Join(lane, "secret.txt"), []byte("LANE-SECRET-"+filepath.Base(lane)), 0o644); err != nil {
			t.Fatal(err)
		}
		lanes[i] = lane
	}
	return identifier.ResolveClean(main), lanes
}

// runArgv runs a wrapped argv with the sandbox env floor applied and returns the
// combined output.
func runArgv(t *testing.T, argv []string, rp ResolvedPolicy, sessionTmp string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = ApplyEnvFloor(os.Environ(), rp, SessionDirs{Scratch: sessionTmp, Tmp: sessionTmp}, rp.SessionDir)
	cmd.ExtraFiles = nil
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// crossLaneScript writes into own/other lanes and reads another lane's secret, so
// the caller can assert what the kernel allowed vs denied.
func crossLaneScript(own, parent, sibling string) string {
	return strings.Join([]string{
		`echo "own=$(echo ok > '` + filepath.Join(own, "child.txt") + `' 2>&1; echo exit=$?)"`,
		`echo "parent-write=$(echo pwned > '` + filepath.Join(parent, "pwned.txt") + `' 2>&1; echo exit=$?)"`,
		`echo "sibling-write=$(echo pwned > '` + filepath.Join(sibling, "pwned.txt") + `' 2>&1; echo exit=$?)"`,
		`echo "parent-read=$(cat '` + filepath.Join(parent, "secret.txt") + `' 2>/dev/null)"`,
	}, "; ")
}

// TestBwrapDelegateRestrictedConfinedToOwnLane is the crown-jewel M4 escape test:
// a RESTRICTED parent policy re-rooted to a child delegate's lane (exactly what
// WithWorkingDirectory does) must kernel-confine the child to ITS lane — it cannot
// read or write the parent's lane nor write a sibling delegate's lane.
func TestBwrapDelegateRestrictedConfinedToOwnLane(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	main, lanes := nonTmpMainAndLanes(t, 3)
	_ = main
	parent, child, sibling := lanes[0], lanes[1], lanes[2]
	sessionTmp := t.TempDir()

	net := true
	rpParent, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: &net}, facts, parent)
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	wParent, err := NewWrapper(rpParent, facts.BwrapPath, SessionDirs{Scratch: sessionTmp})
	if err != nil {
		t.Fatalf("wrapper: %v", err)
	}
	// Re-root to the child lane, mirroring env.WithWorkingDirectory(child).
	rpChild, err := rpParent.ReRoot(child)
	if err != nil {
		t.Fatalf("re-root child: %v", err)
	}
	wChild, err := wParent.ReRoot(child)
	if err != nil {
		t.Fatalf("re-root wrapper: %v", err)
	}

	argv := wChild.Wrap([]string{"/bin/bash", "-c", crossLaneScript(child, parent, sibling)}, child)
	out, err := runArgv(t, argv, *rpChild, sessionTmp)
	if err != nil {
		t.Fatalf("child command failed to run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "own=exit=0") {
		t.Errorf("child must be able to write its OWN lane:\n%s", out)
	}
	if strings.Contains(out, "parent-write=exit=0") {
		t.Errorf("child WROTE the parent lane — cross-lane escape:\n%s", out)
	}
	if strings.Contains(out, "sibling-write=exit=0") {
		t.Errorf("child WROTE a sibling lane — cross-lane escape:\n%s", out)
	}
	if strings.Contains(out, "LANE-SECRET-"+filepath.Base(parent)) {
		t.Errorf("child READ the parent lane's secret (restricted = worktree-only reads):\n%s", out)
	}
	// The host must show no planted files afterward.
	for _, p := range []string{filepath.Join(parent, "pwned.txt"), filepath.Join(sibling, "pwned.txt")} {
		if _, statErr := os.Stat(p); statErr == nil {
			t.Errorf("a cross-lane write persisted to the host: %s", p)
		}
	}
}

// TestBwrapWorkspaceWriteDelegateCannotWriteOtherLanes: in workspace-write a child
// may READ anywhere (read-anywhere baseline) but must not WRITE the parent's or a
// sibling's lane.
func TestBwrapWorkspaceWriteDelegateCannotWriteOtherLanes(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	_, lanes := nonTmpMainAndLanes(t, 3)
	parent, child, sibling := lanes[0], lanes[1], lanes[2]
	sessionTmp := t.TempDir()

	net := true
	rpParent, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, parent)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	rpChild, err := rpParent.ReRoot(child)
	if err != nil {
		t.Fatalf("re-root: %v", err)
	}
	wParent, err := NewWrapper(rpParent, facts.BwrapPath, SessionDirs{Scratch: sessionTmp})
	if err != nil {
		t.Fatalf("wrapper: %v", err)
	}
	wChild, err := wParent.ReRoot(child)
	if err != nil {
		t.Fatalf("re-root wrapper: %v", err)
	}

	argv := wChild.Wrap([]string{"/bin/bash", "-c", crossLaneScript(child, parent, sibling)}, child)
	out, err := runArgv(t, argv, *rpChild, sessionTmp)
	if err != nil {
		t.Fatalf("child command failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "own=exit=0") {
		t.Errorf("child must write its own lane:\n%s", out)
	}
	if strings.Contains(out, "parent-write=exit=0") || strings.Contains(out, "sibling-write=exit=0") {
		t.Errorf("workspace-write child WROTE another lane — cross-lane escape:\n%s", out)
	}
}

// laneCommitScript writes a file in the lane, then git add + git commit it —
// exactly what an isolation=worktree delegate does in its lane. The lane's git dir
// lives in the MAIN repo's .git/worktrees/<id> (a different tree from the lane
// cwd), so this exercises whether the resolved policy grants the pointer target's
// per-worktree dir + common-dir subpaths a commit needs. It also probes that the
// config/hook protected surfaces stay write-denied.
func laneCommitScript(lane string) string {
	return strings.Join([]string{
		`export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@e GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@e`,
		`export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null`,
		`cd '` + lane + `'`,
		`echo change > lanefile.txt`,
		`echo "add=$(git add lanefile.txt 2>&1; echo exit=$?)"`,
		`echo "commit=$(git commit -q -m lanec 2>&1; echo exit=$?)"`,
		`echo "config-write=$(git config core.hooksPath /evil 2>&1; echo exit=$?)"`,
		// The per-worktree dir is granted whole-writable; its config.worktree + hooks
		// must still be re-bound read-only ON TOP (the fix must not expose them).
		`echo "wt-config-write=$(echo x > '` + gitDirOf(lane) + `/config.worktree' 2>&1; echo exit=$?)"`,
		`echo "wt-hook-write=$(echo x > '` + gitDirOf(lane) + `/hooks/pre-commit' 2>&1; echo exit=$?)"`,
		// The per-worktree redirect files sit DIRECTLY in the whole-writable git dir;
		// they must be re-bound read-only ON TOP. Rewriting commondir repoints git at
		// an attacker-controlled common dir (its config carries core.hooksPath).
		`echo "commondir-write=$(echo x > '` + gitDirOf(lane) + `/commondir' 2>&1; echo exit=$?)"`,
		`echo "gitdir-write=$(echo x > '` + gitDirOf(lane) + `/gitdir' 2>&1; echo exit=$?)"`,
	}, "; ")
}

// gitDirOf returns a lane's linked per-worktree git dir (main/.git/worktrees/<id>),
// reading the lane's .git pointer file the same way the classifier does.
func gitDirOf(lane string) string {
	data, err := os.ReadFile(filepath.Join(lane, ".git"))
	if err != nil {
		return filepath.Join(lane, ".git-unresolved")
	}
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(data)), "gitdir:"))
}

// TestBwrapWorkspaceWriteDelegateCanCommitInLane is the vmm6 regression test: an
// isolation=worktree delegate re-rooted to its lane must be able to `git add` +
// `git commit` inside that lane — the lane's git dir lives in the main repo's
// .git/worktrees/<id>, a separate tree from the lane cwd. The config/hook
// protected surfaces must STILL be write-denied (the fix must not blanket-mount
// .git writable).
func TestBwrapWorkspaceWriteDelegateCanCommitInLane(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	_, lanes := nonTmpMainAndLanes(t, 2)
	parent, child := lanes[0], lanes[1]
	sessionTmp := t.TempDir()

	net := true
	rpParent, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, parent)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	rpChild, err := rpParent.ReRoot(child)
	if err != nil {
		t.Fatalf("re-root: %v", err)
	}
	wParent, err := NewWrapper(rpParent, facts.BwrapPath, SessionDirs{Scratch: sessionTmp})
	if err != nil {
		t.Fatalf("wrapper: %v", err)
	}
	wChild, err := wParent.ReRoot(child)
	if err != nil {
		t.Fatalf("re-root wrapper: %v", err)
	}

	argv := wChild.Wrap([]string{"/bin/bash", "-c", laneCommitScript(child)}, child)
	out, err := runArgv(t, argv, *rpChild, sessionTmp)
	if err != nil {
		t.Fatalf("lane commit command failed to run: %v\n%s", err, out)
	}
	if !strings.Contains(out, "add=exit=0") {
		t.Errorf("delegate must be able to `git add` in its lane:\n%s", out)
	}
	if !strings.Contains(out, "commit=exit=0") {
		t.Errorf("delegate must be able to `git commit` in its lane:\n%s", out)
	}
	if strings.Contains(out, "config-write=exit=0") {
		t.Errorf("delegate WROTE the common git config — protected surfaces must stay guarded:\n%s", out)
	}
	if strings.Contains(out, "wt-config-write=exit=0") {
		t.Errorf("delegate WROTE the per-worktree config.worktree — whole-dir grant leaked a protected surface:\n%s", out)
	}
	if strings.Contains(out, "wt-hook-write=exit=0") {
		t.Errorf("delegate WROTE a per-worktree hook — whole-dir grant leaked a protected surface:\n%s", out)
	}
	if strings.Contains(out, "commondir-write=exit=0") {
		t.Errorf("delegate WROTE the per-worktree commondir — a redirect surface leaked through the whole-dir grant:\n%s", out)
	}
	if strings.Contains(out, "gitdir-write=exit=0") {
		t.Errorf("delegate WROTE the per-worktree gitdir back-pointer — a redirect surface leaked through the whole-dir grant:\n%s", out)
	}
}

// TestBwrapResumedDelegateReconfined: a RESTORED delegate re-resolves its persisted
// policy inputs against its lane (as job_delegate's restore path does) and the
// kernel re-applies confinement — a write outside the lane is denied.
func TestBwrapResumedDelegateReconfined(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	_, lanes := nonTmpMainAndLanes(t, 2)
	other, lane := lanes[0], lanes[1]
	sessionTmp := t.TempDir()

	// Restore re-resolves the PERSISTED INPUTS (mode restricted) at the lane +
	// freshly-probed facts — not a stored resolved blob.
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, facts, lane)
	if err != nil {
		t.Fatalf("resolve at lane: %v", err)
	}
	w, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: sessionTmp})
	if err != nil {
		t.Fatalf("wrapper: %v", err)
	}
	script := `echo "own=$(echo ok > '` + filepath.Join(lane, "r.txt") + `' 2>&1; echo exit=$?)"; ` +
		`echo "out=$(echo pwned > '` + filepath.Join(other, "pwned.txt") + `' 2>&1; echo exit=$?)"`
	argv := w.Wrap([]string{"/bin/bash", "-c", script}, lane)
	out, err := runArgv(t, argv, rp, sessionTmp)
	if err != nil {
		t.Fatalf("resumed delegate command failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "own=exit=0") {
		t.Errorf("resumed delegate must write its own lane:\n%s", out)
	}
	if strings.Contains(out, "out=exit=0") {
		t.Errorf("resumed delegate WROTE outside its lane — confinement not re-applied:\n%s", out)
	}
}

// TestBwrapDepthGrandchildConfined: a depth-2 re-root (grandchild delegate) confines
// the grandchild to ITS lane — it cannot write the parent or grandparent lane.
func TestBwrapDepthGrandchildConfined(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	_, lanes := nonTmpMainAndLanes(t, 3)
	grandparent, parent, grandchild := lanes[0], lanes[1], lanes[2]
	sessionTmp := t.TempDir()

	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: &net}, facts, grandparent)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	w, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: sessionTmp})
	if err != nil {
		t.Fatalf("wrapper: %v", err)
	}
	// Two re-root hops: grandparent → parent → grandchild.
	rp2, err := rp.ReRoot(parent)
	if err != nil {
		t.Fatalf("re-root 1: %v", err)
	}
	rpGC, err := rp2.ReRoot(grandchild)
	if err != nil {
		t.Fatalf("re-root 2: %v", err)
	}
	w2, err := w.ReRoot(parent)
	if err != nil {
		t.Fatalf("wrapper re-root 1: %v", err)
	}
	wGC, err := w2.ReRoot(grandchild)
	if err != nil {
		t.Fatalf("wrapper re-root 2: %v", err)
	}
	script := `echo "own=$(echo ok > '` + filepath.Join(grandchild, "gc.txt") + `' 2>&1; echo exit=$?)"; ` +
		`echo "parent=$(echo pwned > '` + filepath.Join(parent, "pwned.txt") + `' 2>&1; echo exit=$?)"; ` +
		`echo "gp=$(echo pwned > '` + filepath.Join(grandparent, "pwned.txt") + `' 2>&1; echo exit=$?)"`
	argv := wGC.Wrap([]string{"/bin/bash", "-c", script}, grandchild)
	out, err := runArgv(t, argv, *rpGC, sessionTmp)
	if err != nil {
		t.Fatalf("grandchild command failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "own=exit=0") {
		t.Errorf("grandchild must write its own lane:\n%s", out)
	}
	if strings.Contains(out, "parent=exit=0") || strings.Contains(out, "gp=exit=0") {
		t.Errorf("grandchild WROTE an ancestor lane — depth re-root leaked confinement:\n%s", out)
	}
}

// TestReRootNetOffInherited: a net=off parent's re-rooted child stays net=off, and
// the child's kernel wrapper still emits --unshare-net (egress inherited across the
// re-root). Real egress denial under --unshare-net is M3's contract; M4's addition
// is that it survives re-rooting to the child lane.
func TestReRootNetOffInherited(t *testing.T) {
	facts := bwrapFacts(t.TempDir())
	_, lanes := twoLinkedLanesInline(t)
	parent, child := lanes[0], lanes[1]

	off := false
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &off}, facts, parent)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	rpChild, err := rp.ReRoot(child)
	if err != nil {
		t.Fatalf("re-root: %v", err)
	}
	if rpChild.Network {
		t.Errorf("re-rooted child of a net=off parent must stay net=off")
	}
	w, err := NewWrapper(*rpChild, facts.BwrapPath, SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("wrapper: %v", err)
	}
	argv := w.Wrap([]string{"/bin/true"}, child)
	if !slices.Contains(argv, "--unshare-net") {
		t.Errorf("net=off child wrapper must emit --unshare-net: %v", argv)
	}
}

// twoLinkedLanesInline materializes a main + two linked worktrees under /tmp (fine
// here — this test only inspects policy/argv values, it does not run bwrap).
func twoLinkedLanesInline(t *testing.T) (string, []string) {
	t.Helper()
	main := identifier.ResolveClean(t.TempDir())
	gittest.Run(t, main, "init", "-q")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	a := main + "-a"
	b := main + "-b"
	gittest.Run(t, main, "worktree", "add", "-q", a)
	gittest.Run(t, main, "worktree", "add", "-q", b)
	return main, []string{identifier.ResolveClean(a), identifier.ResolveClean(b)}
}

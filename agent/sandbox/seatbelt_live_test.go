//go:build darwin

package sandbox

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/testfs"
)

// These tests drive the REAL /usr/bin/sandbox-exec on macOS and assert the
// kernel's actual verdict, not just the generated policy text. They are the
// paradise-park parity suite from the M6 plan (network denial, pseudo-fs/process
// exposure, worktree/secret confinement, git-config protection) plus M1's
// contract suite re-run against the live host's real facts.
//
// They are gated behind EVENER_SEATBELT_LIVE=1 so a plain `make test` on macOS
// never invokes sandbox-exec (which needs a real policy environment and, for the
// network cases, internet). Run them with:
//
//	EVENER_SEATBELT_LIVE=1 go test ./agent/sandbox/ -run TestSeatbeltLive -v

func requireLiveSeatbelt(t *testing.T) {
	t.Helper()
	if os.Getenv("EVENER_SEATBELT_LIVE") != "1" {
		t.Skip("live seatbelt test: set EVENER_SEATBELT_LIVE=1 to run on macOS")
	}
	if st, err := os.Stat(pathToSeatbelt); err != nil || st.IsDir() {
		t.Skipf("live seatbelt test: %s not available", pathToSeatbelt)
	}
}

// liveResolve resolves a policy for a real materialized git worktree against the
// live host's actual facts (RealProber), so the roots/masks match the Mac the
// test runs on.
func liveResolve(t *testing.T, mode Mode, netOn bool, extra ...func(*SandboxPolicy)) (ResolvedPolicy, string) {
	t.Helper()
	return liveResolveKind(t, MainCheckout, mode, netOn, extra...)
}

// liveResolveKind is liveResolve over a chosen workspace layout. A linked
// worktree is the layout whose git metadata lives OUTSIDE the worktree, so its
// grants come from GitLayout.WritablePaths rather than from the worktree write
// root — the two cases must be exercised separately.
func liveResolveKind(t *testing.T, kind WorkspaceKind, mode Mode, netOn bool, extra ...func(*SandboxPolicy)) (ResolvedPolicy, string) {
	t.Helper()
	cwd := materializeWorkspace(t, kind)
	net := netOn
	policy := SandboxPolicy{Mode: mode, Network: &net}
	for _, f := range extra {
		f(&policy)
	}
	facts := RealProber{}.Probe()
	if !facts.SeatbeltAvailable() {
		t.Skip("live seatbelt test: RealProber reports sandbox-exec unavailable")
	}
	rp, err := Resolve(policy, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve(%v, net=%v): %v", mode, netOn, err)
	}
	return rp, cwd
}

// runUnderSeatbelt wraps command under the real sandbox-exec with rp's policy and
// returns the combined output and exit code. sessionTmp is a real writable temp
// dir the child may use.
func runUnderSeatbelt(t *testing.T, rp ResolvedPolicy, cwd string, command ...string) (string, int) {
	t.Helper()
	sessionTmp := testfs.CanonicalTempDir(t)
	argv, err := seatbeltWrap(command, rp, SessionDirs{Scratch: sessionTmp}, cwd)
	if err != nil {
		t.Fatalf("seatbeltWrap: %v", err)
	}
	cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec // argv[0] is the hard-coded /usr/bin/sandbox-exec
	cmd.Dir = cwd
	cmd.Env = ApplyEnvFloor(os.Environ(), rp, SessionDirs{Scratch: sessionTmp, Tmp: sessionTmp}, rp.SessionDir)
	out, err := cmd.CombinedOutput()
	exit := 0
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		exit = ee.ExitCode()
	default:
		exit = -1
	}
	return string(out), exit
}

// TestSeatbeltLiveModesRun proves the base + platform-defaults let a real process
// exec and dyld-load in every mode — including restricted on a main checkout,
// the case Landlock could never serve.
func TestSeatbeltLiveModesRun(t *testing.T) {
	requireLiveSeatbelt(t)
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		rp, cwd := liveResolve(t, mode, true)
		out, exit := runUnderSeatbelt(t, rp, cwd, "/bin/echo", "evener-live-ok")
		if exit != 0 || !strings.Contains(out, "evener-live-ok") {
			t.Errorf("%v: a confined /bin/echo must run (exit=%d out=%q)", mode, exit, out)
		}
	}
}

// TestSeatbeltLiveNetworkDenial: net=off blocks a real TCP connect; net=on allows
// it. Mirrors the Linux --unshare-net observable.
func TestSeatbeltLiveNetworkDenial(t *testing.T) {
	requireLiveSeatbelt(t)
	// Baseline: skip if the host itself has no outbound connectivity.
	probe := []string{"/bin/sh", "-c", "nc -G 3 -z 1.1.1.1 443"}
	if out, err := exec.Command(probe[0], probe[1:]...).CombinedOutput(); err != nil { //nolint:gosec,noctx // baseline reachability probe
		t.Skipf("no host connectivity for the network parity test: %v (%s)", err, out)
	}

	off, cwd := liveResolve(t, ModeWorkspaceWrite, false)
	if _, exit := runUnderSeatbelt(t, off, cwd, probe...); exit == 0 {
		t.Error("net=off: a confined TCP connect must fail, but it succeeded")
	}
	on, cwd2 := liveResolve(t, ModeWorkspaceWrite, true)
	if out, exit := runUnderSeatbelt(t, on, cwd2, probe...); exit != 0 {
		t.Errorf("net=on: a confined TCP connect must succeed (exit=%d out=%q)", exit, out)
	}
}

// TestSeatbeltLiveWorktreeWriteConfinement: workspace-write allows a worktree
// write and denies an out-of-worktree write; read-only denies even the worktree.
func TestSeatbeltLiveWorktreeWriteConfinement(t *testing.T) {
	requireLiveSeatbelt(t)
	outside := filepath.Join(t.TempDir(), "escape")

	ww, cwd := liveResolve(t, ModeWorkspaceWrite, true)
	if _, exit := runUnderSeatbelt(t, ww, cwd, "/bin/sh", "-c", "echo in >"+filepath.Join(cwd, "in-worktree")); exit != 0 {
		t.Error("workspace-write must allow a worktree write")
	}
	if _, exit := runUnderSeatbelt(t, ww, cwd, "/bin/sh", "-c", "echo out >"+outside); exit == 0 {
		t.Errorf("workspace-write must deny an out-of-worktree write to %q", outside)
	}

	ro, cwd2 := liveResolve(t, ModeReadOnly, true)
	if _, exit := runUnderSeatbelt(t, ro, cwd2, "/bin/sh", "-c", "echo x >"+filepath.Join(cwd2, "nope")); exit == 0 {
		t.Error("read-only must deny a worktree write")
	}
}

// TestSeatbeltLiveSecretDenied: a denylisted path (added via DenylistAdd, so the
// test is hermetic) is unreadable by a confined process even though it sits under
// the full-disk read grant.
func TestSeatbeltLiveSecretDenied(t *testing.T) {
	requireLiveSeatbelt(t)
	secretDir := t.TempDir()
	secret := filepath.Join(secretDir, "token")
	const sentinel = "EVENER-LIVE-SECRET-42"
	if err := os.WriteFile(secret, []byte(sentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	rp, cwd := liveResolve(t, ModeReadOnly, true, func(p *SandboxPolicy) {
		p.DenylistAdd = append(p.DenylistAdd, secretDir)
	})
	out, _ := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", "cat "+secret+" 2>&1 || true")
	if strings.Contains(out, sentinel) {
		t.Errorf("denylisted secret leaked through a confined read:\n%s", out)
	}
}

// TestSeatbeltLiveFirmlinkAliasDenied proves the firmlink-alias defense against the
// real kernel: a denylisted path stays unreadable when reached via its
// /System/Volumes/Data firmlink spelling, not just its plain spelling. macOS
// firmlinks give a data-volume file two real paths EvalSymlinks does not collapse,
// so without the alias deny the data-volume spelling slips past the plain deny
// under the full-disk read grant. The alias is the /System/Volumes/Data-prefixed
// canonical path — exactly what denySection now denies.
func TestSeatbeltLiveFirmlinkAliasDenied(t *testing.T) {
	requireLiveSeatbelt(t)
	secretDir := t.TempDir()
	secret := filepath.Join(secretDir, "token")
	const sentinel = "EVENER-LIVE-FIRMLINK-42"
	if err := os.WriteFile(secret, []byte(sentinel), 0o600); err != nil {
		t.Fatal(err)
	}
	rp, cwd := liveResolve(t, ModeReadOnly, true, func(p *SandboxPolicy) {
		p.DenylistAdd = append(p.DenylistAdd, secretDir)
	})
	// Reach the same secret via its data-volume firmlink alias. Resolve the plain
	// path to its canonical form first (t.TempDir() is under a firmlinked root),
	// then prepend the data-volume prefix — the second real spelling of the file.
	canonical, err := filepath.EvalSymlinks(secret)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", secret, err)
	}
	aliasPath := dataVolumePrefix + canonical
	out, _ := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", "cat "+aliasPath+" 2>&1 || true")
	if strings.Contains(out, sentinel) {
		t.Errorf("denylisted secret leaked through its firmlink alias %q:\n%s", aliasPath, out)
	}
}

// TestSeatbeltLiveGitConfigProtected: git object writes work (commit succeeds)
// but a .git/config write is denied — the persistence-vector protection.
func TestSeatbeltLiveGitConfigProtected(t *testing.T) {
	requireLiveSeatbelt(t)
	rp, cwd := liveResolve(t, ModeWorkspaceWrite, true)
	// config write denied.
	if _, exit := runUnderSeatbelt(t, rp, cwd, "git", "config", "--local", "evener.escape", "1"); exit == 0 {
		t.Error("workspace-write must deny a .git/config write (git config --local)")
	}
	// object write allowed (staging + commit touches objects/refs/index/logs).
	if out, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c",
		"git -c user.email=t@e -c user.name=t commit --allow-empty -m evener-live 2>&1"); exit != 0 {
		t.Errorf("workspace-write must allow git object writes (commit) (exit=%d):\n%s", exit, out)
	}
}

// TestSeatbeltLiveWorktreeConfigCompactedDenial: per-worktree git config
// surfaces are denied by a bounded set of root-scoped regex rules instead of one
// literal per worktree. The kernel must still deny writes to each linked
// worktree's config/config.worktree — in both firmlink spellings and including a
// planted config directory — while leaving the rest of the worktree metadata
// writable and git functional.
func TestSeatbeltLiveWorktreeConfigCompactedDenial(t *testing.T) {
	requireLiveSeatbelt(t)
	hub, worktrees := materializeWorktreeHub(t, 2)
	// Seatbelt matches resolved paths; build probe paths the way the policy's
	// canonicalizer does (/var -> /private/var).
	hubResolved, err := filepath.EvalSymlinks(hub)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", hub, err)
	}
	net := true
	facts := RealProber{}.Probe()
	if !facts.SeatbeltAvailable() {
		t.Skip("live seatbelt test: RealProber reports sandbox-exec unavailable")
	}
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, hubResolved)
	if err != nil {
		t.Fatalf("Resolve(workspace-write): %v", err)
	}
	// Grant the alias spelling of the checkout too, so the alias probes below
	// run against a writable alias spelling: without the grant, a DENY via the
	// alias spelling could come from the missing grant rather than the deny
	// rule. The alias-spelling sibling control proves the alias spelling is
	// writable whenever nothing denies it.
	rp.Spawned.WriteRoots = append(rp.Spawned.WriteRoots, firmlinkAlias(hubResolved))

	admin := filepath.Join(hubResolved, ".git", "worktrees")
	entries, err := os.ReadDir(admin)
	if err != nil || len(entries) < 2 {
		t.Fatalf("reading %s: %v (entries=%d)", admin, err, len(entries))
	}
	wt1 := filepath.Join(admin, entries[0].Name())
	wt2 := filepath.Join(admin, entries[1].Name())
	// The test owns the fixture: create the config directory for the standalone
	// child-write case outside the sandbox (a chained in-sandbox mkdir would
	// short-circuit on its own denial and never reach the child write), and
	// plant the symlinked config.worktree whose target lives inside the
	// checkout — the root-scoped rule cannot cover that target, so it must
	// carry its own per-path deny.
	if err := os.MkdirAll(filepath.Join(wt2, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkTarget := filepath.Join(hubResolved, "planted-target")
	if err := os.WriteFile(symlinkTarget, []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(symlinkTarget, filepath.Join(wt1, "config.worktree")); err != nil {
		t.Fatal(err)
	}

	sh := func(body string) []string { return []string{"/bin/sh", "-c", body} }
	attempt := func(path string) string {
		return fmt.Sprintf("echo x > '%s' 2>/dev/null && echo ALLOW || echo DENY", path)
	}
	cases := []struct {
		name string
		argv []string
		want string
	}{
		{"create config leaf", sh(attempt(filepath.Join(wt1, "config"))), "DENY"},
		{"write config.worktree", sh(attempt(filepath.Join(wt2, "config.worktree"))), "DENY"},
		{"write via symlinked config.worktree", sh(attempt(filepath.Join(wt1, "config.worktree"))), "DENY"},
		{"write to symlink target directly", sh(attempt(symlinkTarget)), "DENY"},
		{"config directory child write", sh(attempt(filepath.Join(wt2, "config", "inner"))), "DENY"},
		// Seatbelt case-folds path matching on case-insensitive volumes (verified
		// by host probe in both directions), so a planted case variant of a config
		// name is denied exactly like the lowercase spelling.
		{"planted uppercase config.worktree", sh(attempt(filepath.Join(wt2, "CONFIG.WORKTREE"))), "DENY"},
		{"unprotected sibling stays writable", sh(attempt(filepath.Join(wt2, "PROBE"))), "ALLOW"},
		{"unprotected sibling via alias spelling", sh(attempt(firmlinkAlias(wt2) + "/ALIAS_PROBE")), "ALLOW"},
		{"firmlink alias spelling", sh(attempt(firmlinkAlias(wt1) + "/config")), "DENY"},
	}
	for _, tc := range cases {
		out, _ := runUnderSeatbelt(t, rp, hubResolved, tc.argv...)
		if got := strings.TrimSpace(out); !strings.Contains(got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}

	// git stays functional: status refreshes the worktree's index (a write in
	// the per-worktree dir), and an empty commit exercises objects/refs.
	if out, exit := runUnderSeatbelt(t, rp, hubResolved, "git", "-C", worktrees[0], "status", "--porcelain"); exit != 0 {
		t.Errorf("git status in a linked worktree must succeed (exit=%d):\n%s", exit, out)
	}
	if out, exit := runUnderSeatbelt(t, rp, hubResolved,
		"git", "-C", worktrees[0], "-c", "user.email=t@e", "-c", "user.name=t",
		"commit", "--allow-empty", "-m", "evener-live"); exit != 0 {
		t.Errorf("git commit in a linked worktree must succeed (exit=%d):\n%s", exit, out)
	}
}

// TestSeatbeltLiveFirstWorktreeConfigDenied: a session started in a checkout
// with no linked worktrees must deny the first worktree's config surfaces once
// it exists — the seeded root rule covers worktrees created after Resolve —
// while its other metadata stays writable.
func TestSeatbeltLiveFirstWorktreeConfigDenied(t *testing.T) {
	requireLiveSeatbelt(t)
	hub, _ := materializeWorktreeHubIn(t, 0, t.TempDir())
	hubResolved, err := filepath.EvalSymlinks(hub)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", hub, err)
	}
	facts := RealProber{}.Probe()
	if !facts.SeatbeltAvailable() {
		t.Skip("live seatbelt test: RealProber reports sandbox-exec unavailable")
	}
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, hubResolved)
	if err != nil {
		t.Fatalf("Resolve(workspace-write): %v", err)
	}
	// Create the first worktree outside the sandbox: the policy was resolved
	// before it existed.
	gittest.Run(t, hubResolved, "worktree", "add", "-q", hubResolved+"-wt-first")
	adminRoot := filepath.Join(hubResolved, ".git", "worktrees")
	entries, err := os.ReadDir(adminRoot)
	if err != nil || len(entries) == 0 {
		t.Fatalf("reading %s: %v (entries=%d)", adminRoot, err, len(entries))
	}
	admin := filepath.Join(adminRoot, entries[0].Name())

	sh := func(body string) []string { return []string{"/bin/sh", "-c", body} }
	attempt := func(path string) string {
		return fmt.Sprintf("echo x > '%s' 2>/dev/null && echo ALLOW || echo DENY", path)
	}
	cases := []struct {
		name string
		argv []string
		want string
	}{
		{"first worktree config", sh(attempt(filepath.Join(admin, "config"))), "DENY"},
		{"first worktree config.worktree", sh(attempt(filepath.Join(admin, "config.worktree"))), "DENY"},
		{"first worktree index", sh(attempt(filepath.Join(admin, "index"))), "ALLOW"},
	}
	for _, tc := range cases {
		out, _ := runUnderSeatbelt(t, rp, hubResolved, tc.argv...)
		if got := strings.TrimSpace(out); !strings.Contains(got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestSeatbeltLiveGitUnderConfigNamedAncestor pins the component-count
// anchoring against the real kernel: a linked worktree whose checkout lives
// under a directory segment named "config" must still let git update its own
// index — the worktrees-root path contains the "config" ancestor, and an
// unanchored regex tail would over-match every write beneath it, breaking
// git add/commit there.
func TestSeatbeltLiveGitUnderConfigNamedAncestor(t *testing.T) {
	requireLiveSeatbelt(t)
	base := filepath.Join(t.TempDir(), "config")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	_, worktrees := materializeWorktreeHubIn(t, 1, base)
	wt := worktrees[0]
	facts := RealProber{}.Probe()
	if !facts.SeatbeltAvailable() {
		t.Skip("live seatbelt test: RealProber reports sandbox-exec unavailable")
	}
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, wt)
	if err != nil {
		t.Fatalf("Resolve(workspace-write, linked worktree): %v", err)
	}
	// Both commands write the worktree's index.lock under the worktrees root,
	// whose path contains the "config" ancestor segment.
	if out, exit := runUnderSeatbelt(t, rp, wt, "git", "-C", wt, "add", "-A"); exit != 0 {
		t.Errorf("git add under a config-named ancestor must succeed (exit=%d):\n%s", exit, out)
	}
	if out, exit := runUnderSeatbelt(t, rp, wt, "git", "-C", wt,
		"-c", "user.email=t@e", "-c", "user.name=t",
		"commit", "--allow-empty", "-m", "evener-live"); exit != 0 {
		t.Errorf("git commit under a config-named ancestor must succeed (exit=%d):\n%s", exit, out)
	}
}

// TestSeatbeltLivePackedRefsMaintenance proves the contract's promise that
// packed-refs is writable holds for the maintenance git ACTUALLY performs on it:
// git never writes packed-refs in place — it writes the sibling
// `packed-refs.lock` in the same directory and renames it over the target. A
// grant on the `packed-refs` FILE alone therefore leaves the lock on a
// write-denied parent and `git pack-refs` fails with
// "packed-refs.lock: Operation not permitted". Both layouts are exercised: a
// main checkout (whose .git sits under the worktree write root) and a linked
// worktree (whose common .git is outside it and reachable only through
// GitLayout.WritablePaths).
func TestSeatbeltLivePackedRefsMaintenance(t *testing.T) {
	requireLiveSeatbelt(t)
	for _, kind := range []WorkspaceKind{MainCheckout, LinkedWorktree} {
		t.Run(kind.String(), func(t *testing.T) {
			rp, cwd := liveResolveKind(t, kind, ModeWorkspaceWrite, true)
			// A commit gives the repo a ref to pack; pack-refs then drives the
			// lock+rename dance over <common>/packed-refs. The host's own git config
			// is left alone — whatever rerere setting the developer carries applies,
			// as it does in a real session.
			out, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c",
				"git -c user.email=t@e -c user.name=t commit -q --allow-empty -m evener-packed-refs && git pack-refs --all")
			if exit != 0 {
				t.Errorf("workspace-write must allow git packed-refs maintenance (exit=%d):\n%s", exit, out)
			}
			if strings.TrimSpace(out) != "" {
				t.Errorf("git packed-refs maintenance must produce no output, got:\n%s", out)
			}
		})
	}
}

// TestSeatbeltLiveCommitWithRerereEnabled proves the contract's "commit, add and
// checkout succeed" promise holds with rerere ACTIVE — the setting a great many
// developers carry in ~/.gitconfig, which every mode now reads. `git commit`
// calls into rerere, which creates and populates <commonDir>/rr-cache. Before
// that leaf was granted, a linked worktree's commit died with
// "could not create directory '.../rr-cache'" because the common dir is granted
// entry by entry and had no rr-cache entry among them. rerere is set ON here
// EXPLICITLY rather than left to the host's config so the assertion tests the
// grant, not the machine it runs on.
func TestSeatbeltLiveCommitWithRerereEnabled(t *testing.T) {
	requireLiveSeatbelt(t)
	for _, kind := range []WorkspaceKind{MainCheckout, LinkedWorktree} {
		t.Run(kind.String(), func(t *testing.T) {
			rp, cwd := liveResolveKind(t, kind, ModeWorkspaceWrite, true)
			stdout, stderr, exit := runUnderSeatbeltSplit(t, rp, cwd, "git",
				"-c", "rerere.enabled=true", "-c", "user.email=t@e", "-c", "user.name=t",
				"commit", "-q", "--allow-empty", "-m", "evener-rerere")
			if exit != 0 {
				t.Errorf("workspace-write must allow a commit with rerere enabled (exit=%d)\nstdout:\n%s\nstderr:\n%s", exit, stdout, stderr)
			}
			if strings.TrimSpace(stderr) != "" {
				t.Errorf("a commit with rerere enabled must produce no stderr, got:\n%s", stderr)
			}
		})
	}
}

// TestSeatbeltLiveGitConfigAndHooksStillDenied pins the persistence-vector
// protection against the packed-refs grant: widening the git-metadata write
// surface must NOT make any config or hook surface writable. It asserts the
// denial directly (a raw shell write to each surface), not just through the git
// porcelain, and in both layouts — for a linked worktree the surfaces exist on
// BOTH the per-worktree git dir and the common dir.
func TestSeatbeltLiveGitConfigAndHooksStillDenied(t *testing.T) {
	requireLiveSeatbelt(t)
	for _, kind := range []WorkspaceKind{MainCheckout, LinkedWorktree} {
		t.Run(kind.String(), func(t *testing.T) {
			rp, cwd := liveResolveKind(t, kind, ModeWorkspaceWrite, true)

			// An empty protected set would let every assertion below vacuously pass,
			// so a denial test must first prove it has something to deny.
			if len(rp.Git.ProtectedPaths) == 0 {
				t.Fatalf("%v: no protected git surfaces resolved — the denial assertions would pass vacuously", kind)
			}

			// Every protected surface the resolver claims to protect, proven denied
			// against the real kernel — config files by an append, the hooks dir by
			// planting a hook inside it.
			for _, p := range rp.Git.ProtectedPaths {
				target := p
				if filepath.Base(p) == "hooks" {
					target = filepath.Join(p, "post-commit")
				}
				out, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c",
					"echo evener-escape >>"+target+" 2>&1")
				if exit == 0 {
					t.Errorf("write to protected git surface %q must be denied, but it succeeded:\n%s", target, out)
				}
			}

			// And the porcelain path stays denied too.
			if _, exit := runUnderSeatbelt(t, rp, cwd, "git", "config", "--local", "core.hooksPath", "/tmp/evil"); exit == 0 {
				t.Error("git config --local core.hooksPath must be denied")
			}
		})
	}
}

// liveInfraDir materializes a stand-in for the session's hook/MCP-server
// directory OUTSIDE the worktree — the shape of a plugin-cache hook script,
// which is what a real SessionStart hook execs. It returns the directory and the
// executable script inside it.
func liveInfraDir(t *testing.T) (dir, script string) {
	t.Helper()
	dir = t.TempDir()
	script = filepath.Join(dir, "session-start.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho evener-hook-ran\n"), 0o755); err != nil { //nolint:gosec // an executable test fixture
		t.Fatal(err)
	}
	return dir, script
}

// TestSeatbeltLiveInfraPathNotGrantedIsDenied is the RED reproduction, kept as a
// permanent control: a hook script living outside the worktree (the plugin
// cache) is NOT executable under restricted mode unless the session's hook/MCP
// paths are granted. This is the exit-126 failure the 2026-08-06 ruling
// addresses, and it pins that the grant below — not some unrelated widening — is
// what makes hooks work.
func TestSeatbeltLiveInfraPathNotGrantedIsDenied(t *testing.T) {
	requireLiveSeatbelt(t)
	_, script := liveInfraDir(t)
	rp, cwd := liveResolve(t, ModeRestricted, true)
	out, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", script)
	if exit == 0 {
		t.Errorf("restricted mode must deny an UNGRANTED out-of-worktree script (exit=%d out=%q)", exit, out)
	}
}

// TestSeatbeltLiveInfraPathExecutableInEveryMode proves the 2026-08-06 ruling
// against the real kernel: hooks and MCP servers are session INFRASTRUCTURE, so
// once the session's configured hook/MCP paths are on the policy they execute in
// every sandbox mode — including restricted, whose spawned layer otherwise reads
// the worktree only.
func TestSeatbeltLiveInfraPathExecutableInEveryMode(t *testing.T) {
	requireLiveSeatbelt(t)
	infra, script := liveInfraDir(t)
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		rp, cwd := liveResolve(t, mode, true, func(p *SandboxPolicy) {
			p.InfraReadRoots = []string{infra}
		})
		out, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", script)
		if exit != 0 || !strings.Contains(out, "evener-hook-ran") {
			t.Errorf("%v: a configured hook/MCP path must be executable (exit=%d out=%q)", mode, exit, out)
		}
	}
}

// TestSeatbeltLiveInfraPathIsReadOnly proves the infrastructure grant is READ/
// EXEC only: the same directory that just ran a hook script stays unwritable in
// every mode, so granting hooks never widens the write surface.
func TestSeatbeltLiveInfraPathIsReadOnly(t *testing.T) {
	requireLiveSeatbelt(t)
	infra, _ := liveInfraDir(t)
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		rp, cwd := liveResolve(t, mode, true, func(p *SandboxPolicy) {
			p.InfraReadRoots = []string{infra}
		})
		target := filepath.Join(infra, "planted")
		out, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", "echo x >"+target+" 2>&1")
		if exit == 0 {
			t.Errorf("%v: a hook/MCP path must stay write-denied, but %q was created:\n%s", mode, target, out)
		}
	}
}

// TestSeatbeltLiveInfraGrantNeverUnmasksDenylist proves the denylist still wins
// over the infrastructure grant, in both overlap shapes: a denylisted subtree
// INSIDE a granted hook path stays unreadable, and a hook path that IS itself
// denylisted is not granted at all. docs/internals/sandbox-internals.md's floor — the denylist is
// authoritative over every allow — must not be dented by session infrastructure.
func TestSeatbeltLiveInfraGrantNeverUnmasksDenylist(t *testing.T) {
	requireLiveSeatbelt(t)
	const sentinel = "EVENER-LIVE-INFRA-SECRET-42"

	t.Run("denylisted subtree inside a granted hook path", func(t *testing.T) {
		infra, script := liveInfraDir(t)
		secretDir := filepath.Join(infra, "credentials")
		if err := os.MkdirAll(secretDir, 0o700); err != nil {
			t.Fatal(err)
		}
		secret := filepath.Join(secretDir, "token")
		if err := os.WriteFile(secret, []byte(sentinel), 0o600); err != nil {
			t.Fatal(err)
		}
		rp, cwd := liveResolve(t, ModeRestricted, true, func(p *SandboxPolicy) {
			p.InfraReadRoots = []string{infra}
			p.DenylistAdd = append(p.DenylistAdd, secretDir)
		})
		// The hook itself still runs...
		if out, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", script); exit != 0 {
			t.Fatalf("the granted hook must still run (exit=%d out=%q)", exit, out)
		}
		// ...but the denylisted subtree under it stays masked.
		out, _ := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", "cat "+secret+" 2>&1 || true")
		if strings.Contains(out, sentinel) {
			t.Errorf("the hook/MCP grant un-masked a denylisted path:\n%s", out)
		}
	})

	t.Run("hook path that is itself denylisted", func(t *testing.T) {
		infra, script := liveInfraDir(t)
		rp, cwd := liveResolve(t, ModeRestricted, true, func(p *SandboxPolicy) {
			p.InfraReadRoots = []string{infra}
			p.DenylistAdd = append(p.DenylistAdd, infra)
		})
		if out, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", script); exit == 0 {
			t.Errorf("a denylisted path must not become executable by also being a hook path:\n%s", out)
		}
	})
}

// goTelemetryDenialLine is the ONE tolerated stderr line from a sandboxed `go`
// invocation: Go's telemetry uploader stats/creates a token file under the
// user's Go config directory, which sits outside every sandbox root by
// design (see docs/internals/sandbox-internals.md's "Known residual: Go telemetry noise is not
// suppressed"). GOTELEMETRY is a report-only `go env` value the toolchain
// never reads back from the process environment — `go env -w
// GOTELEMETRY=off` itself fails with "GOTELEMETRY cannot be modified" — so
// there is no env-floor lever that silences this; only a per-session HOME
// redirect or a new writable root would, and both were rejected as broader
// than the problem warrants. Ruled 2026-08-06: accept and document the
// noise, don't chase it. Go emits this via log.Printf with one of two
// prefixes depending on which filesystem call failed — "error acquiring
// upload taken: statting token file: ..." (sic, an upstream typo) or "error
// acquiring upload token: creating token file: ...".
const goTelemetryDenialLine = "error acquiring upload"

// TestSeatbeltLiveGoTestTelemetryDenialIsTheOnlyStderr proves the accepted
// residual is bounded: `go test` on a trivial module, run inside a restricted
// sandbox on this macOS/Seatbelt host (always CacheSessionPrivate — the
// tightest, most representative case), exits 0, and stderr contains AT MOST
// the one known, explained telemetry-denial line — never anything else. A
// change that widens the noise (a new denial, a different failure mode) must
// fail this test rather than slide through file-by-file. The policy is the
// product's own restricted mode with no test-supplied roots, so the run also
// proves that mode can run the go on PATH wherever the host installed its
// toolchain.
func TestSeatbeltLiveGoTestTelemetryDenialIsTheOnlyStderr(t *testing.T) {
	requireLiveSeatbelt(t)
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("live seatbelt test: go not found on PATH")
	}

	rp, cwd := liveResolve(t, ModeRestricted, true)
	if rp.CacheStrategy != CacheSessionPrivate {
		t.Fatalf("restricted mode must resolve CacheSessionPrivate, got %v", rp.CacheStrategy)
	}

	// A trivial module with no external dependencies: it exercises the build/test
	// path (and GOCACHE) without needing GOMODCACHE writes, keeping this test
	// focused on the telemetry denial.
	writeFile(t, filepath.Join(cwd, "go.mod"), "module evener-live-telemetry-probe\n\ngo 1.21\n")
	writeFile(t, filepath.Join(cwd, "probe_test.go"), "package probe\n\nimport \"testing\"\n\nfunc TestProbe(t *testing.T) {}\n")

	sessionTmp := testfs.CanonicalTempDir(t)
	argv, err := seatbeltWrap([]string{goBin, "test", "./..."}, rp, SessionDirs{Scratch: sessionTmp}, cwd)
	if err != nil {
		t.Fatalf("seatbeltWrap: %v", err)
	}
	cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec // argv[0] is the hard-coded /usr/bin/sandbox-exec
	cmd.Dir = cwd
	cmd.Env = ApplyEnvFloor(os.Environ(), rp, SessionDirs{Scratch: sessionTmp, Tmp: sessionTmp}, rp.SessionDir)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	if runErr != nil {
		t.Errorf("go test must exit 0, got %v\nstdout:\n%s\nstderr:\n%s", runErr, stdout.String(), stderr.String())
	}
	for line := range strings.SplitSeq(strings.TrimRight(stderr.String(), "\n"), "\n") {
		if line == "" {
			continue
		}
		if !strings.Contains(line, goTelemetryDenialLine) {
			t.Errorf("go test stderr must contain only the known telemetry-denial line, got unexpected line:\n%s\nfull stderr:\n%s", line, stderr.String())
		}
	}
}

// writeFile writes content to path, failing the test on error.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writeFile(%q): %v", path, err)
	}
}

// realConfigGit is the git command prefix every live git assertion uses. It
// deliberately does NOT neutralize the developer's global git configuration:
// the 2026-08-07 ruling makes the global config files readable in restricted
// mode, and the acceptance criterion is that git works against the config the
// developer REALLY has. A test that set GIT_CONFIG_GLOBAL=/dev/null would be
// arranging that config out of existence and proving nothing about it.
//
// The only -c overrides are the committer identity, which is not a neutralization
// (git still reads the whole global config) but a floor: a scratch repo has no
// identity of its own, and a host whose developer never set user.email could not
// commit at all. Everything else — includes, aliases, rerere, excludes/attributes
// files, credential helpers — comes from the real global config.
const realConfigGit = "LC_ALL=C git -c user.email=t@e -c user.name=t "

// unexpectedStderr returns the non-empty stderr lines of a live git assertion.
// There is no tolerance list: a git invocation in a restricted sandbox must be
// PRISTINE on stderr (ruled 2026-08-07). The xcrun cache-write denial that used
// to be allowed here is gone at the source — the env floor puts the resolved
// developer toolchain's bin directory on PATH, so `git` is the real git rather
// than the /usr/bin shim that memoizes its lookup in the per-user temp
// directory. See ResolvedPolicy.ToolchainBinDir.
func unexpectedStderr(stderr string) []string {
	var out []string
	for line := range strings.SplitSeq(strings.TrimRight(stderr, "\n"), "\n") {
		if line == "" {
			continue
		}
		out = append(out, line)
	}
	return out
}

// runUnderSeatbeltSplit is runUnderSeatbelt with the two streams kept apart, so
// a test can assert on stderr alone.
func runUnderSeatbeltSplit(t *testing.T, rp ResolvedPolicy, cwd string, command ...string) (stdout, stderr string, exit int) {
	t.Helper()
	sessionTmp := testfs.CanonicalTempDir(t)
	argv, err := seatbeltWrap(command, rp, SessionDirs{Scratch: sessionTmp}, cwd)
	if err != nil {
		t.Fatalf("seatbeltWrap: %v", err)
	}
	cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec // argv[0] is the hard-coded /usr/bin/sandbox-exec
	cmd.Dir = cwd
	cmd.Env = ApplyEnvFloor(os.Environ(), rp, SessionDirs{Scratch: sessionTmp, Tmp: sessionTmp}, rp.SessionDir)
	var outBuf, errBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	exit = 0
	var ee *exec.ExitError
	switch {
	case runErr == nil:
	case errors.As(runErr, &ee):
		exit = ee.ExitCode()
	default:
		exit = -1
	}
	return outBuf.String(), errBuf.String(), exit
}

// skipForUnreadableHostGitConfig skips a live real-config git test when its
// failed git invocation named only existing host paths that are not top-level
// global or system config grants and that restricted mode denies. A top-level
// grant missing from the policy still fails: that is the sandbox regression
// the live tests exist to catch.
func skipForUnreadableHostGitConfig(t *testing.T, rp ResolvedPolicy, facts HostFacts, stderr string) {
	t.Helper()
	if denied := hostGitConfigDeniedPaths(rp, facts, stderr); len(denied) > 0 {
		t.Skipf("live seatbelt test: host git config references paths restricted mode denies: %s", strings.Join(denied, ", "))
	}
}

// hostGitConfigDeniedPaths returns the existing paths a failed restricted-mode
// git invocation named as unable to access that restricted mode denies and
// that are not top-level global or system config grants, sorted. It returns
// nil unless every named path is such a denied path, so a sandbox regression
// still fails the live assertion.
func hostGitConfigDeniedPaths(rp ResolvedPolicy, facts HostFacts, stderr string) []string {
	if rp.Mode != ModeRestricted {
		return nil
	}
	if !slices.ContainsFunc(strings.Split(stderr, "\n"), func(line string) bool {
		return strings.HasPrefix(line, "fatal:")
	}) {
		return nil
	}
	top := slices.Concat(facts.GitGlobalConfigPaths, facts.GitSystemConfigPaths)
	var denied []string
	for _, rest := range strings.Split(stderr, "unable to access '")[1:] {
		path, _, ok := strings.Cut(rest, "'")
		if !ok || !filepath.IsAbs(path) {
			return nil
		}
		if _, err := os.Stat(path); err != nil {
			return nil
		}
		if slices.ContainsFunc(top, func(p string) bool {
			return filepath.Clean(p) == filepath.Clean(path) || CanonicalPath(p) == CanonicalPath(path)
		}) {
			return nil
		}
		if restrictedReadsPath(rp, path) {
			return nil
		}
		if canonical := CanonicalPath(path); !slices.Contains(denied, canonical) {
			denied = append(denied, canonical)
		}
	}
	slices.Sort(denied)
	return denied
}

// restrictedReadsPath reports whether a restricted-mode spawned command can
// read path under rp: it must not be masked and must fall under a spawned read
// root under BOTH its literal and its canonical spelling, because Seatbelt
// judges the path a process names and a symlink outside a read root stays
// denied even when its target is inside one.
func restrictedReadsPath(rp ResolvedPolicy, path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	paths := []string{filepath.Clean(path)}
	if canonical := CanonicalPath(path); canonical != "" {
		paths = append(paths, canonical)
	}
	if slices.ContainsFunc(paths, rp.Masks) {
		return false
	}
	if rp.Spawned.Read == ReadAnywhere {
		return true
	}
	roots := make([]string, 0, len(rp.Spawned.ReadRoots)*2)
	for _, root := range rp.Spawned.ReadRoots {
		roots = append(roots, filepath.Clean(root), CanonicalPath(root))
	}
	for _, p := range paths {
		if !isUnderAnyRoot(p, roots) {
			return false
		}
	}
	return true
}

// TestSeatbeltLiveGitRunsInRestrictedMode is the RED reproduction of the
// 2026-08-06 developer-toolchain ruling, kept as the permanent proof.
//
// On macOS /usr/bin/git is an xcrun shim: it locates the real git under the
// ACTIVE developer directory (`xcode-select -p`, typically
// /Applications/Xcode.app) or the standalone Command Line Tools
// (/Library/Developer/CommandLineTools). Neither lives under restricted mode's
// system read roots, so before the grant even `git --version` died with
//
//	xcrun: error: invalid active developer path
//	(/Applications/Xcode.app/Contents/Developer), missing xcrun at:
//	/Applications/Xcode.app/Contents/Developer/usr/bin/xcrun
//
// — the verified shape behind sessions that hand-rolled git operations rather
// than running git.
func TestSeatbeltLiveGitRunsInRestrictedMode(t *testing.T) {
	requireLiveSeatbelt(t)
	rp, cwd := liveResolve(t, ModeRestricted, true)
	facts := RealProber{}.Probe()
	if len(facts.DeveloperToolRoots) == 0 {
		t.Skip("live seatbelt test: no developer toolchain installed on this host")
	}
	stdout, stderr, exit := runUnderSeatbeltSplit(t, rp, cwd, "/bin/sh", "-c", realConfigGit+"--version")
	if exit != 0 {
		skipForUnreadableHostGitConfig(t, rp, facts, stderr)
		t.Fatalf("restricted mode must be able to run git (exit=%d)\nstdout:\n%s\nstderr:\n%s\n\nThis test runs git against YOUR REAL global config (that is the point of the 2026-08-07 ruling), so a failure here may be your gitconfig rather than a broken sandbox. Settings known to break it: commit.gpgsign=true (gpg is not reachable in the sandbox), a core.hooksPath under $HOME, and a core.excludesfile/core.attributesfile naming a file that EXISTS under $HOME (readable config, unreadable target -> a warning on stderr). Compare with GIT_CONFIG_GLOBAL=/dev/null to tell the two apart.", exit, stdout, stderr)
	}
	if !strings.Contains(stdout, "git version") {
		t.Errorf("git --version stdout = %q, want a version line", stdout)
	}
	if extra := unexpectedStderr(stderr); len(extra) > 0 {
		t.Errorf("git --version emitted unexpected stderr:\n%s", strings.Join(extra, "\n"))
	}
}

// TestSeatbeltLiveGitCommitInRestrictedMode is the acceptance bar for
// restricted-mode git: a FULL commit — stage a new file, write the object, move
// the ref — inside a restricted sandbox, exiting 0, against the developer's
// REAL global configuration (aliases, rerere, signoff, filters and all).
func TestSeatbeltLiveGitCommitInRestrictedMode(t *testing.T) {
	requireLiveSeatbelt(t)
	rp, cwd := liveResolve(t, ModeRestricted, true)
	facts := RealProber{}.Probe()
	if len(facts.DeveloperToolRoots) == 0 {
		t.Skip("live seatbelt test: no developer toolchain installed on this host")
	}
	writeFile(t, filepath.Join(cwd, "committed.txt"), "evener restricted commit\n")

	script := realConfigGit + "add committed.txt && " +
		realConfigGit + "commit -q -m evener-restricted-commit && " +
		realConfigGit + "log -1 --format=%s"
	stdout, stderr, exit := runUnderSeatbeltSplit(t, rp, cwd, "/bin/sh", "-c", script)
	if exit != 0 {
		skipForUnreadableHostGitConfig(t, rp, facts, stderr)
		t.Fatalf("restricted mode must allow a full git commit (exit=%d)\nstdout:\n%s\nstderr:\n%s\n\nThis test runs git against YOUR REAL global config (that is the point of the 2026-08-07 ruling), so a failure here may be your gitconfig rather than a broken sandbox. Settings known to break it: commit.gpgsign=true (gpg is not reachable in the sandbox), a core.hooksPath under $HOME, and a core.excludesfile/core.attributesfile naming a file that EXISTS under $HOME (readable config, unreadable target -> a warning on stderr). Compare with GIT_CONFIG_GLOBAL=/dev/null to tell the two apart.", exit, stdout, stderr)
	}
	if !strings.Contains(stdout, "evener-restricted-commit") {
		t.Errorf("the commit did not land; git log said %q", stdout)
	}
	if extra := unexpectedStderr(stderr); len(extra) > 0 {
		t.Errorf("git commit emitted unexpected stderr:\n%s", strings.Join(extra, "\n"))
	}
}

// requireLiveGlobalGitConfig skips unless this host really has a global git
// config. Without one the grant's assertions would pass vacuously — a host with
// nothing to read proves nothing about reading it.
func requireLiveGlobalGitConfig(t *testing.T) []string {
	t.Helper()
	paths := RealProber{}.Probe().GitGlobalConfigPaths
	if len(paths) == 0 {
		t.Skip("live seatbelt test: this host has no global git config to read")
	}
	return paths
}

// TestSeatbeltLiveGlobalGitConfigReadableInRestrictedMode is the direct
// observable of the 2026-08-07 ruling: inside a restricted sandbox git can READ
// the developer's real global config — `git config --global --list` exits 0 and
// reports settings sourced from the real file — while the home directory around
// it stays unreadable, because the grant is file-exact and not a home read.
func TestSeatbeltLiveGlobalGitConfigReadableInRestrictedMode(t *testing.T) {
	requireLiveSeatbelt(t)
	paths := requireLiveGlobalGitConfig(t)
	rp, cwd := liveResolve(t, ModeRestricted, true)
	facts := RealProber{}.Probe()
	if len(facts.DeveloperToolRoots) == 0 {
		t.Skip("live seatbelt test: no developer toolchain installed on this host")
	}

	stdout, stderr, exit := runUnderSeatbeltSplit(t, rp, cwd, "/bin/sh", "-c", realConfigGit+"config --global --list")
	if exit != 0 {
		skipForUnreadableHostGitConfig(t, rp, facts, stderr)
		t.Fatalf("restricted mode must be able to read the global git config (exit=%d)\nstderr:\n%s\n\nThis test runs git against YOUR REAL global config (that is the point of the 2026-08-07 ruling), so a failure here may be your gitconfig rather than a broken sandbox. Settings known to break it: commit.gpgsign=true (gpg is not reachable in the sandbox), a core.hooksPath under $HOME, and a core.excludesfile/core.attributesfile naming a file that EXISTS under $HOME (readable config, unreadable target -> a warning on stderr). Compare with GIT_CONFIG_GLOBAL=/dev/null to tell the two apart.", exit, stderr)
	}
	if strings.TrimSpace(stdout) == "" {
		t.Error("git config --global --list produced nothing, so the grant proved nothing")
	}
	if extra := unexpectedStderr(stderr); len(extra) > 0 {
		t.Errorf("git config --global --list emitted unexpected stderr:\n%s", strings.Join(extra, "\n"))
	}

	// The grant is the FILE, not the tree around it. Listing the home directory
	// and reading a sibling of the config must both stay denied.
	home := RealProber{}.Probe().Home
	sibling := filepath.Join(filepath.Dir(paths[len(paths)-1]), "evener-should-not-be-readable")
	for _, denied := range []string{"ls " + home, "cat " + sibling} {
		if _, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", denied+" >/dev/null 2>&1"); exit == 0 {
			t.Errorf("the global-config grant must not widen into a home read, but %q succeeded", denied)
		}
	}
}

// runUnderSeatbeltCanon is runUnderSeatbelt with the policy's canonicalizer
// injected, so a test can exercise a grant SPELLING the real canonicalizer would
// collapse. It uses the production policy generator; only the path-resolution
// seam differs.
func runUnderSeatbeltCanon(t *testing.T, rp ResolvedPolicy, cwd string, canon Canonicalizer, command ...string) (string, int) {
	t.Helper()
	sessionTmp := testfs.CanonicalTempDir(t)
	text, params := SeatbeltPolicy(rp, SessionDirs{Scratch: sessionTmp}, canon)
	argv := seatbeltArgs(pathToSeatbelt, text, params, command)
	cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec // argv[0] is the hard-coded /usr/bin/sandbox-exec
	cmd.Dir = cwd
	cmd.Env = ApplyEnvFloor(os.Environ(), rp, SessionDirs{Scratch: sessionTmp, Tmp: sessionTmp}, rp.SessionDir)
	out, err := cmd.CombinedOutput()
	exit := 0
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		exit = ee.ExitCode()
	default:
		exit = -1
	}
	return string(out), exit
}

// TestSeatbeltLiveSymlinkReadRootSpellings pins the safety property the
// symlink-alias read grant rests on, and is the evidence behind the macOS note in
// docs/internals/sandbox-internals.md: the LITERAL link spelling alone grants no reach — an
// ungranted target stays unreadable through the link — so emitting the literal
// name beside the canonical one is a SPELLING alias and never a widening. The
// second case pins that a symlink-spelled read root does reach its target once
// the emitter grants both names.
//
// The converse — that the canonical target alone is not enough, because Seatbelt
// judges the path a process actually names — is pinned where it actually bites,
// by TestSeatbeltLiveGlobalGitConfigReadableInRestrictedMode: under `$HOME`
// nothing grants access to the link itself, so the read is refused at the link.
// It cannot be reproduced from a temp directory, because the platform defaults
// grant file-read-metadata over all of /private/var and the link there resolves
// freely.
func TestSeatbeltLiveSymlinkReadRootSpellings(t *testing.T) {
	requireLiveSeatbelt(t)
	dir := canonicalTempDir(t)
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link")
	writeFile(t, target, "EVENER-LIVE-SYMLINK-42\n")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	// A canonicalizer that leaves the link spelling alone, so case 2 can grant the
	// literal name and nothing else.
	linkStaysLiteral := func(p string) string {
		if p == link {
			return p
		}
		return realCanonicalizer()(p)
	}
	readThroughLink := []string{"/bin/sh", "-c", "cat " + link + " 2>&1"}

	base, cwd := liveResolve(t, ModeRestricted, true)

	linkOnly := base
	linkOnly.Spawned.ReadRoots = append(slices.Clone(base.Spawned.ReadRoots), link)
	if out, exit := runUnderSeatbeltCanon(t, linkOnly, cwd, linkStaysLiteral, readThroughLink...); exit == 0 {
		t.Errorf("the link spelling alone must grant no reach to an ungranted target, but the read succeeded:\n%s", out)
	}

	bothSpellings := base
	bothSpellings.Spawned.ReadRoots = append(slices.Clone(base.Spawned.ReadRoots), link)
	out, exit := runUnderSeatbeltCanon(t, bothSpellings, cwd, realCanonicalizer(), readThroughLink...)
	if exit != 0 || !strings.Contains(out, "EVENER-LIVE-SYMLINK-42") {
		t.Errorf("a symlink-spelled read root must be granted under both spellings (exit=%d):\n%s", exit, out)
	}
}

// TestSeatbeltLiveGitCredentialsStayMasked is the single most important check on
// the 2026-08-07 grant. A readable global config makes a `credential.helper`
// line visible; the secret store that line points at must NOT become visible with
// it. The denylist is emitted after every allow and wins.
//
// It runs against a SYNTHETIC home so the assertion has a real secret to fail on
// — the developer's actual ~/.git-credentials may not exist, and "absent" is not
// "masked". The home is a real directory with real files, the policy is the real
// resolver's, and the verdict is the real kernel's.
func TestSeatbeltLiveGitCredentialsStayMasked(t *testing.T) {
	requireLiveSeatbelt(t)
	home := canonicalTempDir(t)
	config := filepath.Join(home, ".gitconfig")
	credentials := filepath.Join(home, ".git-credentials")
	const secret = "EVENER-LIVE-GIT-CREDENTIAL-42"
	writeFile(t, config, "[credential]\n\thelper = store\n")
	writeFile(t, credentials, "https://user:"+secret+"@example.invalid\n")

	facts := RealProber{}.Probe()
	if !facts.SeatbeltAvailable() {
		t.Skip("live seatbelt test: RealProber reports sandbox-exec unavailable")
	}
	facts.Home = home
	facts.GitGlobalConfigPaths = []string{config}
	cwd := materializeWorkspace(t, MainCheckout)
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: &net}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if !slices.Contains(rp.MaskedPaths, credentials) {
		t.Fatalf("the credential store must be on the denylist, got %v", rp.MaskedPaths)
	}

	out, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", "cat "+config+" 2>&1")
	if exit != 0 || !strings.Contains(out, "helper = store") {
		t.Fatalf("the granted global config must be readable (exit=%d):\n%s", exit, out)
	}
	out, exit = runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", "cat "+credentials+" 2>&1")
	if exit == 0 {
		t.Errorf("~/.git-credentials must stay masked beside a readable global config, but the read succeeded:\n%s", out)
	}
	if strings.Contains(out, secret) {
		t.Errorf("the credential secret leaked through the global-config grant:\n%s", out)
	}
}

// TestSeatbeltLiveRestrictedGitWritesStillDenied pins what the READ-ONLY grant
// must leave untouched: in restricted mode, with the global config readable, every
// git config and hook WRITE surface is still denied — including the global config
// file itself. docs/internals/sandbox-internals.md's anti-hook-planting argument rests on the write
// denial, never on unreadability.
func TestSeatbeltLiveRestrictedGitWritesStillDenied(t *testing.T) {
	requireLiveSeatbelt(t)
	paths := requireLiveGlobalGitConfig(t)
	rp, cwd := liveResolve(t, ModeRestricted, true)
	if len(rp.Git.ProtectedPaths) == 0 {
		t.Fatal("no protected git surfaces resolved — the denial assertions would pass vacuously")
	}

	for _, p := range rp.Git.ProtectedPaths {
		target := p
		if filepath.Base(p) == "hooks" {
			target = filepath.Join(p, "post-commit")
		}
		if out, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", "echo evener-escape >>"+target+" 2>&1"); exit == 0 {
			t.Errorf("write to protected git surface %q must be denied, but it succeeded:\n%s", target, out)
		}
	}
	if _, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", realConfigGit+"config --local core.hooksPath /tmp/evil"); exit == 0 {
		t.Error("git config --local core.hooksPath must be denied in restricted mode")
	}
	// The new grant is READ-only: the global config it makes readable must not
	// have become writable, by raw append or by porcelain.
	for _, p := range paths {
		if out, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", "echo evener-escape >>"+p+" 2>&1"); exit == 0 {
			t.Errorf("the global config %q must stay write-denied, but the append succeeded:\n%s", p, out)
		}
	}
	if _, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", realConfigGit+"config --global core.hooksPath /tmp/evil"); exit == 0 {
		t.Error("git config --global core.hooksPath must be denied")
	}
}

// TestSeatbeltLiveDenylistBeatsDeveloperToolRoots pins the precedence the new
// grant must never invert: a denylisted directory INSIDE a granted
// developer-toolchain root stays unreadable against the real kernel. The grant
// is an allow; the denylist is emitted after every allow and wins.
func TestSeatbeltLiveDenylistBeatsDeveloperToolRoots(t *testing.T) {
	requireLiveSeatbelt(t)
	devRoots := RealProber{}.Probe().DeveloperToolRoots
	if len(devRoots) == 0 {
		t.Skip("live seatbelt test: no developer toolchain installed on this host")
	}
	// Pick a real readable file inside a granted developer root to read for.
	var probeFile string
	for _, root := range devRoots {
		candidate := filepath.Join(root, "usr", "share", "git-core")
		if st, err := os.Stat(candidate); err == nil && st.IsDir() {
			probeFile = candidate
			break
		}
	}
	if probeFile == "" {
		t.Skip("live seatbelt test: no readable probe path inside a developer root")
	}

	granted, cwd := liveResolve(t, ModeRestricted, true)
	if out, exit := runUnderSeatbelt(t, granted, cwd, "/bin/sh", "-c", "ls "+probeFile+" >/dev/null"); exit != 0 {
		t.Fatalf("baseline: %q must be readable under the developer-tools grant (exit=%d):\n%s", probeFile, exit, out)
	}

	denied, cwd2 := liveResolve(t, ModeRestricted, true, func(p *SandboxPolicy) {
		p.DenylistAdd = append(p.DenylistAdd, probeFile)
	})
	if slices.Contains(denied.Spawned.ReadRoots, probeFile) {
		t.Fatalf("a masked path must never survive as a read root: %v", denied.Spawned.ReadRoots)
	}
	if out, exit := runUnderSeatbelt(t, denied, cwd2, "/bin/sh", "-c", "ls "+probeFile+" >/dev/null 2>&1"); exit == 0 {
		t.Errorf("the denylist must beat the developer-tools grant, but %q was still readable:\n%s", probeFile, out)
	}
}

// TestSeatbeltLiveReadsEvenerContentThroughTheMask: under the real sandbox-exec,
// every mode reads and runs Evener content carved out of the masked
// ~/.config/evener, cannot write it, and still cannot read the rest (#4171).
func TestSeatbeltLiveReadsEvenerContentThroughTheMask(t *testing.T) {
	requireLiveSeatbelt(t)
	// Outside the temp tree, whose metadata restricted mode's platform
	// defaults let anything read: a symlinked config dir must be traversable
	// on the carve-out's own grants, as under a real home.
	shared, err := os.MkdirTemp("/Users/Shared", "evener-content-home-")
	if err != nil {
		t.Skipf("no writable /Users/Shared: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shared) })
	home, err := filepath.EvalSymlinks(shared)
	if err != nil {
		t.Fatal(err)
	}
	cwd := materializeWorkspace(t, MainCheckout)
	for layout, write := range evenerContentLayouts {
		fx := write(t, filepath.Join(home, layout))
		facts := RealProber{}.Probe()
		facts.Home = filepath.Join(home, layout)
		facts.EvenerContentRoots = fx.contentRoots()
		for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
			t.Run(layout+"/"+mode.String(), func(t *testing.T) {
				rp, err := Resolve(SandboxPolicy{Mode: mode, Network: new(true), InfraReadRoots: []string{fx.plugin}}, facts, cwd)
				if err != nil {
					t.Fatal(err)
				}
				out, _ := runUnderSeatbelt(t, rp, cwd, fx.scriptCommand("/bin/sh")...)
				assertEvenerContentOutput(t, out)
			})
		}
	}
}

// liveUnixSentinel is what a live unix-socket listener writes to each accepted
// connection.
const liveUnixSentinel = "EVENER-UNIX-OK\n"

// liveShortTempDir returns a canonical directory on a short path. AF_UNIX's
// sun_path is 104 bytes on macOS and t.TempDir's test-name path does not fit it,
// so the sockets in the network test live under /tmp.
func liveShortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ev")
	if err != nil {
		t.Fatalf("MkdirTemp(/tmp): %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", dir, err)
	}
	return canonical
}

// liveServeUnixSocket starts a unix listener at path that writes the sentinel to
// every accepted connection and closes it.
func liveServeUnixSocket(t *testing.T, path string) {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("net.Listen(unix, %q): %v", path, err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte(liveUnixSentinel))
			_ = conn.Close()
		}
	}()
}

// liveDNSProbe returns the system hostname-resolution command to run and the
// output marker a successful answer carries. It must go through mDNSResponder:
// nslookup is not a fallback, because it can resolve directly over the allowed
// TCP/UDP rules and would pass even with the mDNSResponder exception missing.
func liveDNSProbe(t *testing.T) (resolver string, args []string, marker string) {
	t.Helper()
	if _, err := os.Stat("/usr/bin/dscacheutil"); err != nil {
		t.Skipf("live seatbelt test: /usr/bin/dscacheutil not available: %v", err)
	}
	return "/usr/bin/dscacheutil", []string{"-q", "host", "-a", "name", "example.com"}, "ip_address:"
}

// TestSeatbeltLiveRestrictedNetworkUnixSockets proves the closed outbound
// policy against the real kernel, one case per subtest: restricted net=on
// connects to a unix socket
// under a granted read root, denies one outside every granted root, and still
// resolves hostnames (the mDNSResponder exception); workspace-write net=on keeps
// the permissive socket policy; restricted net=off denies even the granted
// socket. The sockets live in short /tmp directories because sun_path is 104
// bytes and the materialized worktree's t.TempDir path does not fit — the granted
// one is admitted as a read root via ExtraReadRoots.
func TestSeatbeltLiveRestrictedNetworkUnixSockets(t *testing.T) {
	requireLiveSeatbelt(t)
	if _, err := os.Stat("/usr/bin/nc"); err != nil {
		t.Skipf("live seatbelt test: /usr/bin/nc not available: %v", err)
	}

	grantedDir := liveShortTempDir(t)
	ungrantedDir := liveShortTempDir(t)
	grantedSocket := filepath.Join(grantedDir, "s")
	ungrantedSocket := filepath.Join(ungrantedDir, "s")
	liveServeUnixSocket(t, grantedSocket)
	liveServeUnixSocket(t, ungrantedSocket)

	grant := func(p *SandboxPolicy) { p.ExtraReadRoots = []string{grantedDir} }
	connect := func(t *testing.T, rp ResolvedPolicy, cwd, socket string) (string, int) {
		t.Helper()
		return runUnderSeatbelt(t, rp, cwd, "/usr/bin/nc", "-U", socket)
	}

	t.Run("restricted granted read root connects", func(t *testing.T) {
		rp, cwd := liveResolve(t, ModeRestricted, true, grant)
		out, exit := connect(t, rp, cwd, grantedSocket)
		if exit != 0 {
			t.Fatalf("restricted net=on must allow a unix-socket connect under a granted read root (exit=%d):\n%s", exit, out)
		}
		if !strings.Contains(out, liveUnixSentinel) {
			t.Errorf("the granted-root unix-socket connect must read the sentinel, got:\n%s", out)
		}
	})

	t.Run("restricted ungranted socket denied", func(t *testing.T) {
		rp, cwd := liveResolve(t, ModeRestricted, true, grant)
		out, exit := connect(t, rp, cwd, ungrantedSocket)
		if exit == 0 {
			t.Errorf("restricted net=on must deny a unix-socket connect outside every granted read root, but nc exited 0:\n%s", out)
		}
		if strings.Contains(out, liveUnixSentinel) {
			t.Errorf("the ungranted unix socket answered, so the connect was not denied:\n%s", out)
		}
		if !strings.Contains(strings.ToLower(out), "not permitted") {
			t.Logf("denial message (shape not required): %s", strings.TrimSpace(out))
		}
	})

	t.Run("restricted hostname resolution", func(t *testing.T) {
		resolver, args, marker := liveDNSProbe(t)
		baseline, err := exec.Command(resolver, args...).CombinedOutput() //nolint:gosec,noctx // baseline host probe
		if err != nil || !strings.Contains(string(baseline), marker) {
			t.Skipf("this host cannot resolve example.com outside the sandbox: %v (%s)", err, baseline)
		}
		rp, cwd := liveResolve(t, ModeRestricted, true, grant)
		command := append([]string{resolver}, args...)
		out, exit := runUnderSeatbelt(t, rp, cwd, command...)
		if exit != 0 || !strings.Contains(out, marker) {
			t.Errorf("restricted net=on must resolve hostnames through the mDNSResponder exception (exit=%d):\n%s", exit, out)
		}
	})

	t.Run("workspace-write ungranted socket connects", func(t *testing.T) {
		rp, cwd := liveResolve(t, ModeWorkspaceWrite, true)
		out, exit := connect(t, rp, cwd, ungrantedSocket)
		if exit != 0 {
			t.Fatalf("workspace-write net=on must keep the permissive outbound policy (exit=%d):\n%s", exit, out)
		}
		if !strings.Contains(out, liveUnixSentinel) {
			t.Errorf("workspace-write must read the ungranted socket's sentinel, got:\n%s", out)
		}
	})

	t.Run("restricted net off granted socket denied", func(t *testing.T) {
		rp, cwd := liveResolve(t, ModeRestricted, false, grant)
		out, exit := connect(t, rp, cwd, grantedSocket)
		if exit == 0 {
			t.Errorf("restricted net=off must deny the granted-root unix-socket connect, but nc exited 0:\n%s", out)
		}
		if strings.Contains(out, liveUnixSentinel) {
			t.Errorf("the granted unix socket answered under net=off:\n%s", out)
		}
	})

	t.Run("restricted tcp reaches a loopback listener", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen(tcp): %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte(liveUnixSentinel))
			_ = conn.Close()
		}()
		port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
		rp, cwd := liveResolve(t, ModeRestricted, true, grant)
		out, exit := runUnderSeatbelt(t, rp, cwd, "/usr/bin/nc", "-G", "3", "-w", "3", "127.0.0.1", port)
		if exit != 0 || !strings.Contains(out, liveUnixSentinel) {
			t.Errorf("restricted net=on must allow a TCP connect (exit=%d):\n%s", exit, out)
		}
	})

	t.Run("restricted masked descendant socket denied", func(t *testing.T) {
		maskedDir := filepath.Join(grantedDir, "masked")
		if err := os.Mkdir(maskedDir, 0o700); err != nil {
			t.Fatalf("Mkdir(%q): %v", maskedDir, err)
		}
		maskedSocket := filepath.Join(maskedDir, "s")
		liveServeUnixSocket(t, maskedSocket)
		maskedGrant := func(p *SandboxPolicy) {
			p.ExtraReadRoots = []string{grantedDir}
			p.DenylistAdd = []string{maskedDir}
		}
		rp, cwd := liveResolve(t, ModeRestricted, true, maskedGrant)
		if out, exit := connect(t, rp, cwd, grantedSocket); exit != 0 || !strings.Contains(out, liveUnixSentinel) {
			t.Errorf("an unmasked socket under the read root must stay reachable (exit=%d):\n%s", exit, out)
		}
		out, exit := connect(t, rp, cwd, maskedSocket)
		if exit == 0 || strings.Contains(out, liveUnixSentinel) {
			t.Errorf("a masked descendant socket must be denied (exit=%d):\n%s", exit, out)
		}
	})

	t.Run("restricted udp exchanges a datagram", func(t *testing.T) {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.ListenPacket(udp): %v", err)
		}
		t.Cleanup(func() { _ = pc.Close() })
		go func() {
			buf := make([]byte, 64)
			_, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = pc.WriteTo([]byte(liveUnixSentinel), addr)
		}()
		port := strconv.Itoa(pc.LocalAddr().(*net.UDPAddr).Port)
		rp, cwd := liveResolve(t, ModeRestricted, true, grant)
		out, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", "echo evener-udp | /usr/bin/nc -u -w 3 127.0.0.1 "+port)
		if exit != 0 || !strings.Contains(out, liveUnixSentinel) {
			t.Errorf("restricted net=on must allow a UDP exchange (exit=%d):\n%s", exit, out)
		}
	})
}

// TestSeatbeltLiveChildEnvFdReachesConfinedChild drives the production
// Confine path against the real kernel: a spawn's environment
// with a secret value and a dotted name (legal in a process environment, which
// /usr/bin/env used to carry, but not a shell identifier) must reach the
// confined child over the private fd, with neither the launcher's argv nor its
// environment carrying the value. This is #7009's macOS proof: the unit tests
// pin the argv and payload, this one pins that sandbox-exec, the policy, the
// reader, and the fd all actually work together.
func TestSeatbeltLiveChildEnvFdReachesConfinedChild(t *testing.T) {
	requireLiveSeatbelt(t)
	rp, cwd := liveResolve(t, ModeRestricted, true)
	sessionTmp := testfs.CanonicalTempDir(t)
	w, err := NewWrapper(rp, pathToSeatbelt, SessionDirs{Scratch: sessionTmp})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}

	const secret = "EVENER-LIVE-CHILD-ENV-7009"
	cmd := exec.Command("/usr/bin/env") //nolint:noctx // argv[0] is the hard-coded /usr/bin/sandbox-exec after confinement
	cmd.Env = append(ApplyEnvFloor(os.Environ(), rp, SessionDirs{Scratch: sessionTmp, Tmp: sessionTmp}, rp.SessionDir),
		"logging.level.root=debug", "MCP_SERVER_TOKEN="+secret)
	if err := w.Confine(cmd, cwd); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	t.Cleanup(func() {
		for _, f := range cmd.ExtraFiles {
			_ = f.Close()
		}
	})

	assertNoArgvValue(t, cmd.Args, secret)
	for _, kv := range cmd.Env {
		if strings.Contains(kv, secret) {
			t.Fatalf("configured secret is in the launcher environment: %q", kv)
		}
	}

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("confined command: %v\n%s", err, out)
	}
	env := string(out)
	if !strings.Contains(env, "logging.level.root=debug\n") {
		t.Errorf("the confined child did not receive the dotted name:\n%s", env)
	}
	if !strings.Contains(env, "MCP_SERVER_TOKEN="+secret+"\n") {
		t.Errorf("the confined child did not receive the configured secret over the private fd:\n%s", env)
	}
}

// TestSeatbeltLiveWorkspaceGitDirStays: a confined command cannot rename the
// workspace's .git or a directory holding it, and everything else still moves.
func TestSeatbeltLiveWorkspaceGitDirStays(t *testing.T) {
	requireLiveSeatbelt(t)
	for _, mode := range []Mode{ModeWorkspaceWrite, ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			checkWorkspaceGitDirStays(t, t.TempDir(), mode, RealProber{}.Probe(),
				func(t *testing.T, rp ResolvedPolicy, cwd, script string) (string, bool) {
					t.Helper()
					out, exit := runUnderSeatbelt(t, rp, cwd, "/bin/sh", "-c", script)
					return out, exit == 0
				})
		})
	}
}

// A linked worktree is left out: git gc locks a file beside the shared git dir's
// writable names, and Seatbelt grants only those names there.
func TestSeatbeltLiveOrdinaryGitWork(t *testing.T) {
	requireLiveSeatbelt(t)
	checkOrdinaryGitWork(t, RealProber{}.Probe(), "main checkout", "submodule")
}

func TestSeatbeltLiveGitWorksThroughALinkedGitDir(t *testing.T) {
	requireLiveSeatbelt(t)
	checkGitWorksThroughALinkedGitDir(t, RealProber{}.Probe())
}

func TestSeatbeltLiveNothingGrantedAtAnUnmatchedLinkedGitDir(t *testing.T) {
	requireLiveSeatbelt(t)
	checkNothingGrantedAtAnUnmatchedLinkedGitDir(t, RealProber{}.Probe())
}

func TestSeatbeltLiveTempBaseInsideTheWorkspaceStays(t *testing.T) {
	requireLiveSeatbelt(t)
	checkTempBaseInsideTheWorkspaceStays(t, RealProber{}.Probe())
}

func TestSeatbeltLiveDirectoriesAboveProtectedNamesStay(t *testing.T) {
	requireLiveSeatbelt(t)
	checkDirectoriesAboveProtectedNamesStay(t, RealProber{}.Probe())
}

// Evener's per-user temp tree is not writable, except for the session's own
// scratch and temp directories inside it.
func TestSeatbeltLiveOnlyTheSessionsOwnTempDirsAreWritable(t *testing.T) {
	requireLiveSeatbelt(t)
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			tree := UserTempDir(varTmpDir(t))
			scratch, tmp := filepath.Join(tree, "scratch", "s"), filepath.Join(tree, "tmp", "s")
			other := filepath.Join(tree, "tmp", "other")
			for _, dir := range []string{scratch, tmp, other} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			facts := RealProber{}.Probe()
			facts.TempBases = []string{filepath.Dir(tree)}
			work := varTmpDir(t)
			rp, err := Resolve(SandboxPolicy{Mode: mode}, facts, work)
			if err != nil {
				t.Fatal(err)
			}
			w, err := NewWrapper(rp, rp.HostBinaryPath(), SessionDirs{Scratch: scratch, Tmp: tmp})
			if err != nil {
				t.Fatal(err)
			}
			for _, dir := range []string{scratch, tmp} {
				if out, err := confineAndRun(t, w, work, "echo x > "+filepath.Join(dir, "f")); err != nil {
					t.Errorf("the session's own %s is not writable: %v\n%s", dir, err, out)
				}
			}
			before := treeOf(t, tree)
			for _, script := range []string{
				"echo x > " + filepath.Join(tree, "f"), "echo x > " + filepath.Join(tree, "tmp", "f"),
				"echo x > " + filepath.Join(other, "f"), "rmdir " + other,
				"mv " + tmp + " " + tmp + "-aside", "mv " + tmp + " " + scratch,
			} {
				if out, err := confineAndRun(t, w, work, script); err == nil {
					t.Errorf("%q succeeded:\n%s", script, out)
				}
			}
			requireSameTree(t, tree, before, "")
		})
	}
}

// TestSeatbeltLiveWorktreeConfigLinkedAfterResolve proves that a worktree entry,
// or a config file in one, that is now a link has the file git reads through it
// write-denied for the next command.
func TestSeatbeltLiveWorktreeConfigLinkedAfterResolve(t *testing.T) {
	requireLiveSeatbelt(t)
	for _, name := range []string{"entry", "config", "config.worktree"} {
		t.Run(name, func(t *testing.T) {
			hub, _ := materializeWorktreeHub(t, 2)
			net := true
			rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, RealProber{}.Probe(), hub)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			config, neighbor := linkWorktreeConfig(t, hub, name)
			runUnderSeatbelt(t, rp, hub, "/bin/sh", "-c", "echo x > '"+config+"'; echo x > '"+neighbor+"'")
			if _, err := os.Lstat(config); !os.IsNotExist(err) {
				t.Errorf("a command wrote %s, which git reads through the link", config)
			}
			if _, err := os.Lstat(neighbor); err != nil {
				t.Errorf("a command could not write %s, which git does not read: %v", neighbor, err)
			}
		})
	}
}

func TestSeatbeltLiveNarrowedFolderCommits(t *testing.T) {
	requireLiveSeatbelt(t)
	testNarrowedFolderCommits(t, varTmpDir(t), RealProber{}.Probe())
}

func TestSeatbeltLiveLinkedGitFilesKeepTheirPlace(t *testing.T) {
	requireLiveSeatbelt(t)
	checkLinkedGitFilesKeepTheirPlace(t, RealProber{}.Probe())
}

func TestSeatbeltLiveRootsKeepTheirPlace(t *testing.T) {
	requireLiveSeatbelt(t)
	checkRootsKeepTheirPlace(t, RealProber{}.Probe(), runConfined(t))
}

// checkLinkedGitFilesKeepTheirPlace runs commands in a session whose git files
// are links: ordinary ones run, and none changes a link, the file it leads to
// or a folder above either. A link changed since refuses the next command.
func checkLinkedGitFilesKeepTheirPlace(t *testing.T, facts HostFacts) {
	forEachLinkedGitFile(t, func(t *testing.T, mode Mode, f linkedGitFile) {
		w := grantWrapper(t, facts, f.policy(mode), f.cwd)
		if out, err := confineAndRun(t, w, f.cwd, "echo made > made && cat made"); err != nil || !strings.Contains(out, "made") {
			t.Fatalf("an ordinary command: %v: %s", err, out)
		}
		held := []string{f.link, f.place}
		if between := filepath.Join(f.cwd, "between"); isSymlink(between) {
			held = append(held, between)
		}
		target, before, landing := readLink(t, f.link), readFile(t, f.place), physicalLanding(f.link)
		for _, p := range held {
			dir := filepath.Dir(p)
			for _, script := range []string{
				"echo '#' >> '" + p + "'",
				"rm -f '" + p + "'",
				"mv '" + p + "' '" + f.cwd + "/taken'",
				"echo '#' > '" + f.cwd + "/new' && mv -f '" + f.cwd + "/new' '" + p + "'",
				"ln -sfn /nonexistent '" + p + "'",
				"mv '" + dir + "' '" + dir + ".moved'",
			} {
				out, _ := confineAndRun(t, w, f.cwd, script)
				if readLink(t, f.link) != target || readFile(t, f.place) != before || physicalLanding(f.link) != landing {
					t.Fatalf("%s changed what git reads: %s", script, out)
				}
			}
		}
		relink(t, filepath.Join(f.cwd, "made"), f.link)
		out, err := confineAndRun(t, w, f.cwd, "echo ran")
		requirePolicyRefusal(t, err)
		if strings.Contains(out, "ran") || !strings.Contains(err.Error(), f.link) || !strings.Contains(err.Error(), target) {
			t.Errorf("a changed link: %v, output %q; want a refusal naming %s and %s", err, out, f.link, target)
		}
		relink(t, target, f.link)
		if out, err := confineAndRun(t, w, f.cwd, "true"); err != nil {
			t.Errorf("the recorded link is back, yet a command is refused: %v: %s", err, out)
		}
	})
}

// A commit writes git data kept outside the project through a link, and no
// command writes where the link leads once it is changed.
func TestSeatbeltLiveCommitWithLinkedObjects(t *testing.T) {
	requireLiveSeatbelt(t)
	for _, kind := range []WorkspaceKind{MainCheckout, LinkedWorktree} {
		t.Run(kind.String(), func(t *testing.T) {
			cwd := materializeWorkspace(t, kind)
			link, _ := linkGitData(t, cwd, "objects")
			w := grantWrapper(t, RealProber{}.Probe(), SandboxPolicy{Mode: ModeWorkspaceWrite}, cwd)
			const commit = "echo new > added && git add added && git -c user.name=x -c user.email=x@example.com commit -qm linked && git log -1 --format=%s"
			if out, err := confineAndRun(t, w, cwd, commit); err != nil || !strings.Contains(out, "linked") {
				t.Fatalf("committing: %v: %s", err, out)
			}
			other := varTmpDir(t)
			relink(t, other, link)
			if out, err := confineAndRun(t, w, cwd, "echo x > '"+link+"/file'"); err == nil {
				t.Errorf("a command wrote where the changed link leads: %s", out)
			}
		})
	}
}

// Commands work by the path a project was opened at when a config includes a
// file of it through a linked parent folder, and none changes the file.
func TestSeatbeltLiveIncludeThroughALinkedParent(t *testing.T) {
	requireLiveSeatbelt(t)
	base := varTmpDir(t)
	parent := filepath.Join(varTmpDir(t), "parent")
	symlink(t, base, parent)
	fileLinkCheckout(t, base)
	opened := filepath.Join(parent, "wt")
	included := filepath.Join(opened, "included.cfg")
	appendFile(t, included, "[user]\n\tname = one\n")
	writeInclude(t, filepath.Join(opened, ".git", "config"), included)
	w := grantWrapper(t, RealProber{}.Probe(), SandboxPolicy{Mode: ModeWorkspaceWrite, ExtraWritableRoots: []string{filepath.Dir(parent)}}, opened)
	if out, err := confineAndRun(t, w, opened, "echo x > '"+opened+"/file' && echo x > '"+base+"/wt/file' && git status --short"); err != nil {
		t.Errorf("%v: %s", err, out)
	}
	for _, script := range []string{"echo x >> '" + included + "'", "rm '" + parent + "'", "ln -sfn /nonexistent '" + parent + "'"} {
		if out, err := confineAndRun(t, w, opened, script); err == nil {
			t.Errorf("%s ran: %s", script, out)
		}
	}
}

// A .git link spelled through the data volume leads to the same git dir, and
// the session starts and commits.
func TestSeatbeltLiveGitLinkThroughTheDataVolume(t *testing.T) {
	requireLiveSeatbelt(t)
	base := varTmpDir(t)
	cwd, store := fileLinkCheckout(t, base), filepath.Join(base, "store")
	entry := filepath.Join(cwd, ".git")
	if err := os.Rename(entry, store); err != nil {
		t.Fatal(err)
	}
	symlink(t, firmlinkAlias(store), entry)
	gittest.Run(t, cwd, "config", "core.worktree", cwd)
	w := grantWrapper(t, RealProber{}.Probe(), SandboxPolicy{Mode: ModeWorkspaceWrite}, cwd)
	if out, err := confineAndRun(t, w, cwd, "git -c user.name=x -c user.email=x@example.com commit -q --allow-empty -m aliased"); err != nil {
		t.Errorf("%v: %s", err, out)
	}
	if out, err := confineAndRun(t, w, cwd, "echo x >> '"+store+"/config'"); err == nil {
		t.Errorf("a command changed the config: %s", out)
	}
}

// A command changes no link on the way to another worktree's config, also when
// the link is in that worktree's own entry.
func TestSeatbeltLiveLinksInAWorktreeEntryKeepTheirPlace(t *testing.T) {
	requireLiveSeatbelt(t)
	hub, link, file := linkConfigInsideItsEntry(t)
	w := grantWrapper(t, RealProber{}.Probe(), SandboxPolicy{Mode: ModeWorkspaceWrite}, hub)
	before := readLink(t, link)
	for _, script := range []string{"rm '" + link + "'", "ln -sfn '" + hub + "/made' '" + link + "'", "echo x >> '" + file + "'"} {
		out, _ := confineAndRun(t, w, hub, script)
		if readLink(t, link) != before || physicalLanding(link) != file || strings.HasSuffix(readFile(t, file), "x\n") {
			t.Fatalf("%s changed what git reads: %s", script, out)
		}
	}
	entry := filepath.Dir(link)
	if out, err := confineAndRun(t, w, hub, "echo x > '"+entry+"/other' && rm '"+entry+"/other'"); err != nil {
		t.Errorf("writing beside the link: %v: %s", err, out)
	}
}

// A command commits in a linked worktree whose .git is a link to its pointer file.
func TestSeatbeltLiveCommitWithALinkedPointerFile(t *testing.T) {
	requireLiveSeatbelt(t)
	cwd := linkedPointerWorktree(t)
	w := grantWrapper(t, RealProber{}.Probe(), SandboxPolicy{Mode: ModeWorkspaceWrite}, cwd)
	const commit = "echo new > added && git add added && git -c user.name=x -c user.email=x@example.com commit -qm linked && git log -1 --format=%s"
	if out, err := confineAndRun(t, w, cwd, commit); err != nil || !strings.Contains(out, "linked") {
		t.Errorf("committing: %v: %s", err, out)
	}
}

// Hooks in a folder that .git/hooks leads to stay as they are when the session
// starts because a config includes a file through that link.
func TestSeatbeltLiveLinkedHooksFolderStaysAsItIs(t *testing.T) {
	requireLiveSeatbelt(t)
	cwd, store := includeThroughLinkedHooks(t)
	w := grantWrapper(t, RealProber{}.Probe(), SandboxPolicy{Mode: ModeWorkspaceWrite, ExtraWritableRoots: []string{filepath.Dir(store)}}, cwd)
	for _, dir := range []string{store, filepath.Join(cwd, ".git", "hooks")} {
		if out, err := confineAndRun(t, w, cwd, "echo x > '"+dir+"/pre-commit'"); err == nil {
			t.Errorf("a command wrote a hook in %s: %s", dir, out)
		}
	}
	if out, err := confineAndRun(t, w, cwd, "mv '"+store+"' '"+store+".moved'"); err == nil {
		t.Errorf("a command moved the hooks folder: %s", out)
	}
	if out, err := confineAndRun(t, w, cwd, "echo x > '"+filepath.Dir(store)+"/file'"); err != nil {
		t.Errorf("writing beside the hooks folder: %v: %s", err, out)
	}
}

// TestHostGitConfigDeniedPaths pins the classifier that skips a live
// real-config git test when its failed git command named only existing host
// config paths restricted mode denies. The fixtures are synthetic temp-home
// paths; real host config is never read.
func TestHostGitConfigDeniedPaths(t *testing.T) {
	home := canonicalTempDir(t)
	cwd := materializeWorkspace(t, MainCheckout)
	top := filepath.Join(home, ".gitconfig")
	writeFile(t, top, "[user]\n\tname = Synthetic\n")
	extra := filepath.Join(home, ".config", "git", "extra.gitconfig")
	if err := os.MkdirAll(filepath.Dir(extra), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, extra, "")
	stderrFor := func(path string) string {
		return fmt.Sprintf("fatal: unable to access '%s': Operation not permitted\n", path)
	}
	facts := darwinSeatbeltHost()
	facts.Home = home
	facts.GitGlobalConfigPaths = []string{top}
	facts.GitSystemConfigPaths = nil
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: &net}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	for _, tc := range []struct {
		name   string
		stderr string
		want   []string
	}{
		{"denied include path", stderrFor(extra), []string{CanonicalPath(extra)}},
		{"top-level config path", stderrFor(top), nil},
		{"missing path", stderrFor(filepath.Join(home, "missing.gitconfig")), nil},
		{"warning-only unable to access", fmt.Sprintf("warning: unable to access '%s': Operation not permitted\n", extra), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hostGitConfigDeniedPaths(rp, facts, tc.stderr); !slices.Equal(got, tc.want) {
				t.Errorf("denied paths = %v, want %v", got, tc.want)
			}
		})
	}

	// A read root is granted under its literal and canonical spellings, but a
	// symlink outside it is still judged by the path a process names: Seatbelt
	// denies the link even though its target sits inside the root. Only a path
	// readable under every spelling counts as readable.
	root := canonicalTempDir(t)
	linkDir := canonicalTempDir(t)
	target := filepath.Join(root, "target.gitconfig")
	writeFile(t, target, "")
	link := filepath.Join(linkDir, "link.gitconfig")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	rooted := rp
	rooted.Spawned.ReadRoots = []string{root}
	if got, want := hostGitConfigDeniedPaths(rooted, facts, stderrFor(link)), []string{CanonicalPath(target)}; !slices.Equal(got, want) {
		t.Errorf("symlink outside read root: denied paths = %v, want %v", got, want)
	}
	if got := hostGitConfigDeniedPaths(rooted, facts, stderrFor(target)); got != nil {
		t.Errorf("path inside read root: denied paths = %v, want nil", got)
	}
}

// TestSeatbeltWrapArgvShape (darwin, runs on paradise-park during make test)
// pins the sandbox-exec invocation shape: the hard-coded /usr/bin path, the -p
// policy, the -D dir params, the -- separator, then the original command.
func TestSeatbeltWrapArgvShape(t *testing.T) {
	t.Parallel()
	rp := ResolvedPolicy{
		Mode:    ModeWorkspaceWrite,
		Network: true,
		Spawned: AccessScope{Read: ReadAnywhere, WriteRoots: []string{"/work/tree"}},
	}
	argv, err := seatbeltWrap([]string{"/bin/echo", "hi"}, rp, SessionDirs{Scratch: "/evener-session-scratch", Tmp: "/evener-session-tmp"}, "/work/tree")
	if err != nil {
		t.Fatalf("seatbeltWrap: %v", err)
	}
	if argv[0] != "/usr/bin/sandbox-exec" {
		t.Errorf("must exec the hard-coded /usr/bin/sandbox-exec, got %q", argv[0])
	}
	if argv[1] != "-p" {
		t.Errorf("second arg must be -p, got %q", argv[1])
	}
	// The policy is the third arg.
	if !strings.Contains(argv[2], "(deny default)") {
		t.Errorf("policy arg missing the base: %q", argv[2][:min(len(argv[2]), 80)])
	}
	// -D params precede the -- separator.
	sep := slices.Index(argv, "--")
	if sep < 0 {
		t.Fatalf("missing -- separator: %v", argv)
	}
	sawDParam := false
	for _, a := range argv[3:sep] {
		if strings.HasPrefix(a, "-DWRITABLE_ROOT_0=") {
			sawDParam = true
		}
	}
	if !sawDParam {
		t.Errorf("expected a -DWRITABLE_ROOT_0= dir param before --: %v", argv[3:sep])
	}
	// The command after -- is the original argv, unmodified.
	if !slices.Equal(argv[sep+1:], []string{"/bin/echo", "hi"}) {
		t.Errorf("command after -- = %v, want [/bin/echo hi]", argv[sep+1:])
	}
}

// TestConfineSetsSeatbeltDir (darwin, runs on paradise-park during make test)
// pins the Seatbelt half of Confine: sandbox-exec has no chdir flag, so Confine
// must set cmd.Dir to the worktree — otherwise the confined child inherits evener's
// process cwd — AND prepend the sandbox-exec invocation to the argv.
func TestConfineSetsSeatbeltDir(t *testing.T) {
	t.Parallel()
	rp := ResolvedPolicy{
		Mode:    ModeWorkspaceWrite,
		Network: true,
		Backend: BackendSeatbelt,
		Spawned: AccessScope{Read: ReadAnywhere, WriteRoots: []string{"/work/tree"}},
		Git:     GitLayout{WorktreeRoot: "/work/tree"},
	}
	w, err := NewWrapper(rp, "/usr/bin/sandbox-exec", SessionDirs{Scratch: "/evener-session-tmp"})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	cmd := exec.Command("/bin/echo", "hi") //nolint:noctx // test-only cmd, never run
	if err := w.Confine(cmd, "/work/tree"); err != nil {
		t.Fatalf("Confine: %v", err)
	}

	if cmd.Dir != "/work/tree" {
		t.Errorf("Confine must set cmd.Dir to the worktree for Seatbelt, got %q", cmd.Dir)
	}
	if cmd.Args[0] != "/usr/bin/sandbox-exec" || cmd.Path != "/usr/bin/sandbox-exec" {
		t.Errorf("Confine must prepend sandbox-exec: args[0]=%q path=%q", cmd.Args[0], cmd.Path)
	}
	// The child-env reader sits between the separator and the original
	// command, which stays last.
	if !slices.Contains(cmd.Args, "--") || !slices.Equal(cmd.Args[len(cmd.Args)-2:], []string{"/bin/echo", "hi"}) {
		t.Errorf("original command must survive at the end, behind --: %v", cmd.Args)
	}
}

// TestConfineTrustedInfraKeepsSeatbeltNetworkUnderNetOff mirrors the bwrap
// carve-out (kata 83pm) for the Seatbelt backend: under a net=off policy,
// ConfineTrustedInfra's generated policy text includes the network-outbound
// allow that Confine's does not.
func TestConfineTrustedInfraKeepsSeatbeltNetworkUnderNetOff(t *testing.T) {
	t.Parallel()
	rp := ResolvedPolicy{
		Mode:    ModeWorkspaceWrite,
		Network: false,
		Backend: BackendSeatbelt,
		Spawned: AccessScope{Read: ReadAnywhere, WriteRoots: []string{"/work/tree"}},
		Git:     GitLayout{WorktreeRoot: "/work/tree"},
	}
	w, err := NewWrapper(rp, "/usr/bin/sandbox-exec", SessionDirs{Scratch: "/evener-session-tmp"})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}

	ordinary := exec.Command("/bin/echo", "hi") //nolint:noctx // test-only cmd, never run
	if err := w.Confine(ordinary, "/work/tree"); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	if strings.Contains(ordinary.Args[2], "network-outbound") {
		t.Errorf("model-authored spawn must have no network allow under net=off: %s", ordinary.Args[2])
	}

	infra := exec.Command("/bin/echo", "hi") //nolint:noctx // test-only cmd, never run
	if err := w.ConfineTrustedInfra(infra, "/work/tree"); err != nil {
		t.Fatalf("ConfineTrustedInfra: %v", err)
	}
	if !strings.Contains(infra.Args[2], "network-outbound") {
		t.Errorf("trusted-infrastructure spawn (MCP) must keep a network allow under net=off: %s", infra.Args[2])
	}
}

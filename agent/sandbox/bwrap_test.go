//go:build linux

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

// buildBwrapArgv is only ever driven on Linux (bubblewrap is the Linux backend),
// and these tests assert exact bind paths against t.TempDir(). On macOS TempDir
// lives under /var, a symlink the kernel canonicalizes to /private/var, so the
// argv builder correctly emits the canonical spelling while the byte-exact
// assertions expect the /var spelling — a spurious failure for a Linux-only code
// path. Constrain the file to linux so it neither compiles nor runs on darwin.
// tmpInfraRoot is a hook/MCP-server directory under /tmp itself, whatever
// TMPDIR says. The /tmp re-bind under test exists only for a root the
// sandbox's fresh /tmp tmpfs would shadow, and with the gate's TMPDIR
// elsewhere (on /dev/shm or /var/tmp), t.TempDir() no longer lands under /tmp.
func tmpInfraRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "sbx-tmp-infra-")
	if err != nil {
		t.Skipf("this host offers no writable /tmp for the infra root: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root = identifier.ResolveClean(root)
	if !identifier.PathUnder(root, "/tmp") {
		// /tmp is a symlink here (to /var/tmp, say): the sandbox's /tmp
		// tmpfs does not shadow the resolved path, so there is no /tmp-based
		// infra root this host can offer.
		t.Skipf("/tmp resolves to %q on this host; no shadowed infra root exists", root)
	}
	return root
}

// A read-only session whose worktree lives under /tmp: the /tmp tmpfs shadows the
// cwd, so without a re-bind --chdir aborts the sandbox. Read-only mode grants no
// write root to save the cwd, so it must be re-bound read-only AFTER the tmpfs.
func TestBuildBwrapArgvReadOnlyRebindsTmpCwd(t *testing.T) {
	home := t.TempDir()
	cwd := tmpMainCheckout(t)
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeReadOnly, Network: &net}, bwrapFacts(home), cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	args := buildBwrapArgv(rp, SessionDirs{Scratch: "/tmp/evener-session"}, cwd)

	tmpfsIdx := seqIndex(args, "--tmpfs", "/tmp")
	rebindIdx := seqIndex(args, "--ro-bind", cwd, cwd)
	if rebindIdx < 0 {
		t.Fatalf("read-only cwd under /tmp must be re-bound read-only: %v", args)
	}
	if tmpfsIdx < 0 || rebindIdx < tmpfsIdx {
		t.Errorf("cwd re-bind (idx %d) must come after the /tmp tmpfs (idx %d): %v", rebindIdx, tmpfsIdx, args)
	}
}

func TestBuildBwrapArgvRequiredArguments(t *testing.T) {
	// The default fixture host lacks overlay → session-private cache → no overlay
	// mounts in the argv (the env floor redirects the cache vars instead).
	t.Parallel()
	rp, cwd, home := resolveFixture(t, ModeWorkspaceWrite, true)
	if rp.CacheStrategy != CacheSessionPrivate {
		t.Fatalf("no-overlay host must use session-private cache, got %v", rp.CacheStrategy)
	}
	off, offCwd, _ := resolveFixture(t, ModeWorkspaceWrite, false)
	restricted, restrictedCwd, _ := resolveFixture(t, ModeRestricted, true)
	tmp := t.TempDir()
	baseArgs := buildBwrapArgv(rp, SessionDirs{}, cwd)
	cfg := filepath.Join(cwd, ".git", "config")
	hooks := filepath.Join(cwd, ".git", "hooks")
	ssh := filepath.Join(home, ".ssh")
	creds := filepath.Join(home, ".git-credentials")

	tests := []struct {
		name           string
		args           []string
		requiredSeqs   [][]string
		forbiddenSeqs  [][]string
		requiredFlags  []string
		forbiddenFlags []string
	}{
		{
			name: "base hardening",
			args: buildBwrapArgv(rp, SessionDirs{Scratch: "/tmp/evener-session"}, cwd),
			requiredFlags: []string{
				"--unshare-user", "--unshare-pid", "--die-with-parent", "--new-session",
			},
			requiredSeqs: [][]string{
				{"--proc", "/proc"}, {"--dev", "/dev"}, {"--chdir", cwd},
			},
			forbiddenFlags: []string{"--"},
		},
		{
			name:          "fresh proc mount",
			args:          baseArgs,
			requiredSeqs:  [][]string{{"--proc", "/proc"}},
			forbiddenSeqs: [][]string{{"--ro-bind", "/proc", "/proc"}, {"--tmpfs", "/proc"}},
		},
		{
			name:          "read-anywhere root",
			args:          baseArgs,
			requiredSeqs:  [][]string{{"--ro-bind", "/", "/"}, {"--bind", cwd, cwd}},
			forbiddenSeqs: [][]string{{"--tmpfs", "/"}},
		},
		{
			name: "restricted tmpfs root",
			args: buildBwrapArgv(restricted, SessionDirs{}, restrictedCwd),
			requiredSeqs: [][]string{
				{"--tmpfs", "/"},
				{"--ro-bind", "/usr", "/usr"},
				{"--bind", restrictedCwd, restrictedCwd},
			},
			forbiddenSeqs: [][]string{{"--ro-bind", "/", "/"}},
		},
		{
			name: "masks secrets",
			args: baseArgs,
			requiredSeqs: [][]string{
				{"--tmpfs", ssh},
				{"--ro-bind", "/dev/null", creds},
			},
		},
		{
			name: "protects git config",
			args: baseArgs,
			requiredSeqs: [][]string{
				{"--ro-bind", cfg, cfg},
				{"--ro-bind", hooks, hooks},
			},
		},
		{
			name:          "network off",
			args:          buildBwrapArgv(off, SessionDirs{}, offCwd),
			requiredFlags: []string{"--unshare-net"},
		},
		{
			name:           "network on",
			args:           baseArgs,
			forbiddenFlags: []string{"--unshare-net"},
		},
		{
			name:           "session-private cache has no overlay",
			args:           buildBwrapArgv(rp, SessionDirs{Scratch: "/tmp/s"}, cwd),
			forbiddenFlags: []string{"--overlay-src"},
		},
		{
			name:          "session tmp",
			args:          buildBwrapArgv(rp, SessionDirs{Scratch: tmp}, cwd),
			requiredSeqs:  [][]string{{"--tmpfs", "/tmp"}, {"--bind", tmp, tmp}},
			forbiddenSeqs: [][]string{{"--remount-ro", "/tmp"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, seq := range tc.requiredSeqs {
				if !hasSeq(tc.args, seq...) {
					t.Errorf("%s: missing argument sequence %q: %v", tc.name, seq, tc.args)
				}
			}
			for _, seq := range tc.forbiddenSeqs {
				if hasSeq(tc.args, seq...) {
					t.Errorf("%s: unexpected argument sequence %q: %v", tc.name, seq, tc.args)
				}
			}
			for _, flag := range tc.requiredFlags {
				if !slices.Contains(tc.args, flag) {
					t.Errorf("%s: missing flag %q: %v", tc.name, flag, tc.args)
				}
			}
			for _, flag := range tc.forbiddenFlags {
				if slices.Contains(tc.args, flag) {
					t.Errorf("%s: unexpected flag %q: %v", tc.name, flag, tc.args)
				}
			}
		})
	}
}

// Under the control policy the files of every worktree stay protected in a
// registry that cannot be listed.
func TestBuildBwrapArgvProtectsWorktreesItCannotList(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists any directory")
	}
	rp, cwd, _ := resolveFixture(t, ModeWorkspaceWrite, true)
	registry := filepath.Join(cwd, ".git", "worktrees")
	cfg := filepath.Join(registry, "lane", "config.worktree")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	control, err := rp.ControlPolicy(cwd)
	if err != nil {
		t.Fatal(err)
	}
	control.Git.ProtectedPaths = append(control.Git.ProtectedPaths, cfg)
	if err := os.Chmod(registry, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(registry, 0o755) })

	if args := buildBwrapArgv(*control, SessionDirs{}, cwd); !hasSeq(args, "--ro-bind", cfg, cfg) {
		t.Errorf("worktree config %q must be read-only: %v", cfg, args)
	}
}

// The workspace's git dir is a mountpoint covered by the writable worktree bind:
// it cannot be renamed, and its contents stay writable.
func TestBuildBwrapArgvPinsGitDirBeneathWorktree(t *testing.T) {
	rp, cwd, _ := resolveFixture(t, ModeWorkspaceWrite, true)
	args := buildBwrapArgv(rp, SessionDirs{}, cwd)

	gitDir := filepath.Join(cwd, ".git")
	pin := seqIndex(args, "--ro-bind", gitDir, gitDir)
	if pin < 0 {
		t.Fatalf("git dir %q must be a mountpoint: %v", gitDir, args)
	}
	if !hasSeq(args[pin:], "--bind", cwd, cwd) {
		t.Errorf("worktree %q must be bound writable over the pinned git dir: %v", cwd, args)
	}
	// A workspace under /tmp is re-bound read-only before its writable bind.
	if hasSeq(args[seqIndex(args, "--bind", cwd, cwd):], "--ro-bind", cwd, cwd) {
		t.Errorf("write root %q is a mountpoint already and needs no pin: %v", cwd, args)
	}
}

// A workspace inside the session scratch is writable in every mode, so its git
// dir keeps its place there too.
func TestBuildBwrapArgvPinsGitDirInsideTheSessionScratch(t *testing.T) {
	rp, cwd, _ := resolveFixture(t, ModeReadOnly, true)
	scratch := filepath.Dir(cwd)
	args := buildBwrapArgv(rp, SessionDirs{Scratch: scratch}, cwd)

	for _, dir := range []string{cwd, filepath.Join(cwd, ".git")} {
		pin := seqIndex(args, "--ro-bind", dir, dir)
		if pin < 0 {
			t.Fatalf("%q must be a mountpoint: %v", dir, args)
		}
		if !hasSeq(args[pin:], "--bind", scratch, scratch) {
			t.Errorf("session scratch %q must be bound writable over %q: %v", scratch, dir, args)
		}
	}
}

// Git replaces .git/index and packed-refs by renaming a new file over them, which
// the kernel refuses when the old one is a mountpoint, so git metadata inside the
// worktree bind gets no bind of its own. Neither does metadata that is a link out
// of the worktree.
func TestBuildBwrapArgvGivesGitMetadataNoBindOfItsOwn(t *testing.T) {
	rp, cwd, _ := resolveFixture(t, ModeWorkspaceWrite, true)
	gitDir := filepath.Join(cwd, ".git")
	index := filepath.Join(gitDir, "index")
	if err := os.WriteFile(index, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	logs := filepath.Join(gitDir, "logs")
	if err := os.Symlink(t.TempDir(), logs); err != nil {
		t.Fatal(err)
	}
	args := buildBwrapArgv(rp, SessionDirs{}, cwd)

	for _, p := range []string{index, logs} {
		if !slices.Contains(rp.Spawned.WriteRoots, p) {
			t.Fatalf("fixture: %q must be a write root: %v", p, rp.Spawned.WriteRoots)
		}
		if hasSeq(args, "--bind", p, p) {
			t.Errorf("%q must not be a mountpoint: %v", p, args)
		}
	}
}

// A linked worktree's git dir lies beneath the shared common dir, so the
// directory between them is a mountpoint covered by the common dir's bind. The
// files git replaces in the common dir are not mountpoints.
func TestBuildBwrapArgvPinsLinkedWorktreeGitDir(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, LinkedWorktree, ModeWorkspaceWrite)
	packedRefs := filepath.Join(rp.Git.CommonDir, "packed-refs")
	if err := os.WriteFile(packedRefs, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(rp.Spawned.WriteRoots, packedRefs) {
		t.Fatalf("fixture: %q must be a write root: %v", packedRefs, rp.Spawned.WriteRoots)
	}
	args := buildBwrapArgv(rp, SessionDirs{}, cwd)

	for _, p := range []string{rp.Git.GitDir, filepath.Dir(rp.Git.GitDir)} {
		pin := seqIndex(args, "--ro-bind", p, p)
		if pin < 0 {
			t.Fatalf("%q must be a mountpoint: %v", p, args)
		}
		if !hasSeq(args[pin:], "--bind", rp.Git.CommonDir, rp.Git.CommonDir) {
			t.Errorf("common dir %q must be bound writable over %q: %v", rp.Git.CommonDir, p, args)
		}
	}
	if hasSeq(args, "--bind", packedRefs, packedRefs) {
		t.Errorf("%q is covered by the common dir bind and must not be a mountpoint: %v", packedRefs, args)
	}
}

// TestBuildBwrapArgvLinkedWorktreeNoDeadPin covers verifier finding F2: a linked
// worktree's common .git lives OUTSIDE the worktree and is only read-granted, so a
// missing protected surface there (config.worktree) must NOT be pinned — pinning
// it makes bwrap try to create a mountpoint under the read-only common dir (EROFS)
// and abort the whole sandbox, which would break evener's primary workflow.
func TestBuildBwrapArgvLinkedWorktreeNoDeadPin(t *testing.T) {
	requireGit(t)
	home := t.TempDir()
	cwd := materializeWorkspace(t, LinkedWorktree)
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, bwrapFacts(home), cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	args := buildBwrapArgv(rp, SessionDirs{Scratch: "/tmp/s"}, cwd)

	// No protected surface may be pinned via /dev/null under a read-only parent.
	// The effective roots — not the resolved ones — decide: the argv now binds the
	// common dir writable at directory level, so a pin inside it lands on a
	// writable mount; a pin outside every effective write root would still EROFS.
	commonDir := rp.Git.CommonDir
	effective := bwrapWriteRoots(rp)
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "--ro-bind" && args[i+1] == "/dev/null" {
			target := args[i+2]
			if identifier.PathUnder(target, commonDir) && !isUnderAnyRoot(target, effective) {
				t.Errorf("dead pin under read-only common dir would EROFS-abort the sandbox: %q", target)
			}
		}
	}
}

func TestBuildBwrapArgvMasksDaemonSockets(t *testing.T) {
	if !pathExists("/run/docker.sock") {
		t.Skip("no /run/docker.sock on this host to mask")
	}
	// A socket reached through a symlink is masked at the mount target.
	target, err := filepath.EvalSymlinks("/run/docker.sock")
	if err != nil {
		t.Fatal(err)
	}
	rp, cwd, _ := resolveFixture(t, ModeWorkspaceWrite, true)
	args := buildBwrapArgv(rp, SessionDirs{}, cwd)
	if !hasSeq(args, "--ro-bind", "/dev/null", target) {
		t.Errorf("the docker daemon socket must be masked (connect() escape vector): %v", args)
	}
}

func TestBuildBwrapArgvMasksSymlinkedSecret(t *testing.T) {
	// Verifier finding F3: a symlinked credential dir must be masked at its real
	// target (as a directory), not misclassified and aborted.
	home := t.TempDir()
	realSSH := filepath.Join(home, "real-ssh")
	if err := os.MkdirAll(realSSH, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realSSH, filepath.Join(home, ".ssh")); err != nil {
		t.Fatal(err)
	}
	cwd := materializeWorkspace(t, MainCheckout)
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, bwrapFacts(home), cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	args := buildBwrapArgv(rp, SessionDirs{}, cwd)
	// The mask lands on the resolved real dir with a tmpfs (dir), never a
	// /dev/null file-bind over the symlink (which bwrap refuses).
	if !hasSeq(args, "--tmpfs", realSSH) {
		t.Errorf("symlinked ~/.ssh must be masked at its real target with a tmpfs: %v", args)
	}
	if hasSeq(args, "--ro-bind", "/dev/null", filepath.Join(home, ".ssh")) {
		t.Errorf("a symlinked secret dir must not be file-bound (bwrap aborts): %v", args)
	}
}

func TestBuildBwrapArgvCacheOverlay(t *testing.T) {
	// Overlay is a pure-argv concern here (no bwrap run), so this validates the
	// overlay branch even though this host's bwrap lacks overlay support.
	home := t.TempDir()
	for _, d := range []string{".cache", ".cargo"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cwd := materializeWorkspace(t, MainCheckout)
	facts := HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true}
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if rp.CacheStrategy != CacheOverlay {
		t.Fatalf("workspace-write on an overlay-capable host must use overlay, got %v", rp.CacheStrategy)
	}
	args := buildBwrapArgv(rp, SessionDirs{Scratch: "/tmp/s"}, cwd)
	cache := filepath.Join(home, ".cache")
	if !hasSeq(args, "--overlay-src", cache, "--tmp-overlay", cache) {
		t.Errorf("expected a read-real/write-private overlay for %q: %v", cache, args)
	}
}

// A custom GOPATH's pkg tree (its module cache and checksum database) gets the
// read-real/write-private overlay, not the default $HOME/go/pkg (#4188).
func TestBuildBwrapArgvOverlaysTheHostGoPath(t *testing.T) {
	home := t.TempDir()
	goPkg := filepath.Join(t.TempDir(), "pkg")
	if err := os.MkdirAll(goPkg, 0o755); err != nil {
		t.Fatal(err)
	}
	cwd := materializeWorkspace(t, MainCheckout)
	facts := HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true, GoPath: filepath.Dir(goPkg)}
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if args := buildBwrapArgv(rp, SessionDirs{Scratch: "/tmp/s"}, cwd); !hasSeq(args, "--overlay-src", goPkg, "--tmp-overlay", goPkg) {
		t.Errorf("expected a read-real/write-private overlay for the GOPATH pkg %q: %v", goPkg, args)
	}
}

// A cache root whose filesystem refuses an unprivileged overlay lower (an
// EINVAL that would abort the WHOLE sandbox, failing every spawn) is left out of
// the argv, while a healthy root keeps its overlay (#4220).
func TestBuildBwrapArgvLeavesOutAnUnoverlayableCacheRoot(t *testing.T) {
	home := t.TempDir()
	good, bad := filepath.Join(home, "gocache"), filepath.Join(home, "modcache")
	for _, d := range []string{good, bad} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cwd := materializeWorkspace(t, MainCheckout)
	facts := HostFacts{
		OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true,
		GoCache: good, GoModCache: bad,
		OverlayLowerOK: func(root string) bool { return root != bad },
	}
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: "/tmp/s"})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(liveCacheRoots(w.Policy()), bad) {
		t.Fatalf("a cache root the overlay cannot mount must not be served: %v", liveCacheRoots(w.Policy()))
	}
	if !slices.Contains(liveCacheRoots(w.Policy()), good) {
		t.Fatalf("a healthy cache root must still be served: %v", liveCacheRoots(w.Policy()))
	}
	args := buildBwrapArgv(w.Policy(), w.SessionDirs(), cwd)
	if hasSeq(args, "--overlay-src", bad, "--tmp-overlay", bad) {
		t.Errorf("one unoverlayable root must be left out (its EINVAL aborts every spawn): %v", args)
	}
	if !hasSeq(args, "--overlay-src", good, "--tmp-overlay", good) {
		t.Errorf("a healthy cache root must keep its overlay: %v", args)
	}
}

// TestBuildBwrapArgvReadOnlySessionTmp pins the fix for the read-only-mode /tmp
// leak: session_prompts.go promises "all other writes are denied" under
// ModeReadOnly, but the /tmp tmpfs was left fully writable. /tmp must be
// remounted read-only AFTER the session tmp is bound writable inside it, so the
// scratch dir stays writable while everything else under /tmp is not.
func TestBuildBwrapArgvReadOnlySessionTmp(t *testing.T) {
	rp, cwd, _ := resolveFixture(t, ModeReadOnly, true)
	tmp := t.TempDir()
	args := buildBwrapArgv(rp, SessionDirs{Scratch: tmp}, cwd)

	bindIdx := seqIndex(args, "--bind", tmp, tmp)
	if bindIdx < 0 {
		t.Fatalf("expected the session tmp %q bound writable: %v", tmp, args)
	}
	remountIdx := seqIndex(args, "--remount-ro", "/tmp")
	if remountIdx < 0 {
		t.Fatalf("expected /tmp remounted read-only in read-only mode: %v", args)
	}
	if remountIdx < bindIdx {
		t.Errorf("--remount-ro /tmp (at %d) must come AFTER the session tmp bind (at %d): %v", remountIdx, bindIdx, args)
	}
}

// TestBuildBwrapArgvBindsInfraReadRoots pins the Linux half of the 2026-08-06
// ruling: the session's hook/MCP-server paths reach the bwrap argv as a
// read-only bind (never a writable --bind), so a hook script in the plugin cache
// execs under restricted mode on Linux exactly as it does under Seatbelt. bwrap
// needs no special case — it binds every Spawned.ReadRoot — and this test is what
// stops that from regressing.
func TestBuildBwrapArgvBindsInfraReadRoots(t *testing.T) {
	home := t.TempDir()
	infra := tmpInfraRoot(t)
	cwd := materializeWorkspace(t, MainCheckout)
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: &net, InfraReadRoots: []string{infra}}, bwrapFacts(home), cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
	if seqIndex(args, "--ro-bind", infra, infra) < 0 {
		t.Errorf("hook/MCP root %q must be bound read-only, got argv:\n%v", infra, args)
	}
	if seqIndex(args, "--bind", infra, infra) >= 0 {
		t.Errorf("hook/MCP root %q must never be bound WRITABLE, got argv:\n%v", infra, args)
	}
}

// TestBuildBwrapArgvRebindsInfraReadRootsUnderPrivateTmpInReadAnywhereModes pins
// the sandbox-monotonicity half of the 2026-08-06 ruling for #6208: a configured
// hook/MCP-server directory under /tmp is executable under ModeRestricted, but
// under ModeReadOnly and ModeWorkspaceWrite the private --tmpfs /tmp shadowed it
// even though those modes read anywhere. The re-bind candidates come from
// Spawned.ReadRoots, so the ReadAnywhere modes must carry the InfraReadRoots
// grant too, or the infra root vanishes inside the sandbox.
func TestBuildBwrapArgvRebindsInfraReadRootsUnderPrivateTmpInReadAnywhereModes(t *testing.T) {
	home := t.TempDir()
	infra := tmpInfraRoot(t)
	cwd := materializeWorkspace(t, MainCheckout)
	net := true
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite} {
		rp, err := Resolve(SandboxPolicy{Mode: mode, Network: &net, InfraReadRoots: []string{infra}}, bwrapFacts(home), cwd)
		if err != nil {
			t.Fatalf("Resolve(%v): %v", mode, err)
		}
		if !slices.Contains(rp.Spawned.ReadRoots, infra) {
			t.Errorf("%v: spawned read roots must carry the hook/MCP grant %q (masked paths are filtered later), got %v", mode, infra, rp.Spawned.ReadRoots)
		}
		args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
		if seqIndex(args, "--ro-bind", infra, infra) < 0 {
			t.Errorf("%v: hook/MCP root %q under /tmp must be re-bound read-only, got argv:\n%v", mode, infra, args)
		}
		if seqIndex(args, "--bind", infra, infra) >= 0 {
			t.Errorf("%v: hook/MCP root %q must never be bound WRITABLE, got argv:\n%v", mode, infra, args)
		}
	}
}

// A read-only cwd under /dev/shm sits beneath the fresh --dev tmpfs, which
// would otherwise replace it with an empty private directory: writes "succeed"
// and vanish, and the real workspace is unreadable. It must be re-bound
// read-only after --dev, exactly as a /tmp cwd is after the /tmp tmpfs.
func TestBuildBwrapArgvReadOnlyRebindsDevShmCwd(t *testing.T) {
	cwd := devShmMainCheckout(t)
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeReadOnly, Network: &net}, bwrapFacts(t.TempDir()), cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	args := buildBwrapArgv(rp, SessionDirs{Scratch: "/tmp/evener-session"}, cwd)
	devIdx := seqIndex(args, "--dev", "/dev")
	rebindIdx := seqIndex(args, "--ro-bind", cwd, cwd)
	if rebindIdx < 0 || devIdx < 0 || rebindIdx < devIdx {
		t.Fatalf("read-only cwd under /dev/shm must be re-bound read-only after --dev (dev idx %d, rebind idx %d): %v", devIdx, rebindIdx, args)
	}
}

// maskHandledByNamespace skips explicit masks only where a namespace mount
// already hides the path. /dev/shm is not such a path: a read root under it is
// re-bound after --dev, so its secrets need their masks.
func TestMaskHandledByNamespaceExemptsOnlyTrulyHiddenPaths(t *testing.T) {
	for path, handled := range map[string]bool{
		"/proc":                      true,
		"/dev":                       true,
		"/dev/mem":                   true,
		"/dev/fd":                    true,
		"/dev/shm":                   false,
		"/dev/shm/work/.ssh":         false,
		"/fixture-home/someone/.ssh": false,
		"/dev/shmother/x":            true,
		"/tmp/work/.ssh":             false,
	} {
		if got := maskHandledByNamespace(path); got != handled {
			t.Errorf("maskHandledByNamespace(%q) = %v, want %v", path, got, handled)
		}
	}
}

// /dev/shm itself, granted as the cwd, is shadowed by --dev exactly like a
// directory beneath it, so it is re-bound read-only after --dev too.
func TestBuildBwrapArgvReadOnlyRebindsDevShmItself(t *testing.T) {
	if info, err := os.Stat("/dev/shm"); err != nil || !info.IsDir() || identifier.ResolveClean("/dev/shm") != "/dev/shm" {
		t.Skip("this host has no /dev/shm directory of its own")
	}
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeReadOnly, Network: &net}, bwrapFacts(t.TempDir()), "/dev/shm")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	args := buildBwrapArgv(rp, SessionDirs{Scratch: "/tmp/evener-session"}, "/dev/shm")
	devIdx := seqIndex(args, "--dev", "/dev")
	rebindIdx := seqIndex(args, "--ro-bind", "/dev/shm", "/dev/shm")
	if rebindIdx < 0 || devIdx < 0 || rebindIdx < devIdx {
		t.Fatalf("a read-only /dev/shm cwd must be re-bound after --dev (dev idx %d, rebind idx %d): %v", devIdx, rebindIdx, args)
	}
}

// A read-only root re-bound after --dev can contain the session tmp (a
// /dev/shm workspace whose TMPDIR, and so session scratch, lives beneath it).
// Its read-only mount must not cover the writable session tmp bound earlier:
// the session tmp is bound again after the re-binds, so it stays writable.
func TestBuildBwrapArgvSessionTmpStaysWritableUnderAReboundRoot(t *testing.T) {
	cwd := devShmMainCheckout(t)
	sessionTmp := filepath.Join(cwd, "session-tmp")
	if err := os.Mkdir(sessionTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeReadOnly, Network: &net}, bwrapFacts(t.TempDir()), cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	args := buildBwrapArgv(rp, SessionDirs{Scratch: sessionTmp}, cwd)
	rebindIdx := seqIndex(args, "--ro-bind", cwd, cwd)
	lastSessionBind := -1
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "--bind" && args[i+1] == sessionTmp && args[i+2] == sessionTmp {
			lastSessionBind = i
		}
	}
	if rebindIdx < 0 || lastSessionBind < rebindIdx {
		t.Fatalf("the writable session tmp must be bound after the read-only re-bind of its ancestor (rebind idx %d, last session bind idx %d): %v", rebindIdx, lastSessionBind, args)
	}
}

// The read-anywhere modes re-bind the root session's scratch tree read-only
// under the private /tmp, with the session's own scratch bound writable on top;
// restricted mode, whose file tools cannot read the tree, binds only its own
// scratch (#4170).
func TestBuildBwrapArgvScratchTreeFollowsFileToolReads(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "sbx-scratch-tree-")
	if err != nil {
		t.Skipf("this host offers no writable /tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	base = identifier.ResolveClean(base)
	if !identifier.PathUnder(base, "/tmp") {
		t.Skipf("/tmp resolves to %q on this host; the private /tmp shadows nothing", base)
	}
	tree := filepath.Join(UserTempDir(base), scratchTreeName, "root")
	own := filepath.Join(tree, "child")
	if err := os.MkdirAll(own, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			rp, cwd, _ := resolveFixture(t, mode, true)
			args := buildBwrapArgv(rp, SessionDirs{Scratch: own}, cwd)
			treeIdx := seqIndex(args, "--ro-bind", tree, tree)
			if mode == ModeRestricted {
				if treeIdx >= 0 {
					t.Errorf("restricted mode must not expose the scratch tree: %v", args)
				}
				return
			}
			if treeIdx < 0 {
				t.Fatalf("the scratch tree %q must be re-bound read-only: %v", tree, args)
			}
			if !hasSeq(args[treeIdx:], "--bind", own, own) {
				t.Errorf("the session's own scratch must be bound writable after the tree: %v", args)
			}
		})
	}
}

// A configured Go cache directory that does not exist yet has no lower to
// overlay, and bwrap cannot create its mount target in the read-only tree. The
// wrapper creates it (empty, as the go command itself would) so it is overlaid
// rather than left read-only under a GOMODCACHE still pointing at it.
func TestNewWrapperCreatesAMissingCacheRootSoItIsOverlaid(t *testing.T) {
	home := t.TempDir()
	modCache := filepath.Join(t.TempDir(), "absent", "modcache")
	facts := HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true, GoModCache: modCache}
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	if fi, err := os.Stat(modCache); err != nil || !fi.IsDir() {
		t.Fatalf("the missing cache root must be created: %v", err)
	}
	if args := buildBwrapArgv(w.policy, w.dirs, cwd); !hasSeq(args, "--overlay-src", modCache, "--tmp-overlay", modCache) {
		t.Errorf("the created cache root must be overlaid: %v", args)
	}
}

// A configured cache "root" that is a file cannot be overlaid; overlayfs would
// reject it and abort the sandbox, so it is skipped (and never created over).
func TestBuildBwrapArgvSkipsANonDirectoryCacheRoot(t *testing.T) {
	file := filepath.Join(t.TempDir(), "gocache-is-a-file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	facts := HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true, GoCache: file}
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	if args := buildBwrapArgv(w.policy, w.dirs, cwd); slices.Contains(args, file) {
		t.Errorf("a non-directory cache root must not be overlaid: %v", args)
	}
}

// A cache root holding a persistent writable location (an extra writable
// root, existing or not yet created, or a linked worktree's shared git
// metadata) is not overlaid at all: an overlay would take the spawn's writes
// there into its discarded layer. The writable location is bound as usual.
func TestBuildBwrapArgvDoesNotOverlayACacheHoldingAWriteRoot(t *testing.T) {
	overlayFacts := func(home string) HostFacts {
		return HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true}
	}
	notOverlaid := func(t *testing.T, args []string, cache string) {
		t.Helper()
		if seqIndex(args, "--overlay-src", cache, "--tmp-overlay", cache) >= 0 {
			t.Errorf("the cache root %q holds a writable root and must not be overlaid: %v", cache, args)
		}
	}

	home := t.TempDir()
	cache := filepath.Join(home, ".cache")
	library := filepath.Join(cache, "library")
	if err := os.MkdirAll(library, 0o755); err != nil {
		t.Fatal(err)
	}
	cwd := materializeWorkspace(t, MainCheckout)
	for _, w := range []string{library, filepath.Join(cache, "not-yet")} {
		rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true), ExtraWritableRoots: []string{w}}, overlayFacts(home), cwd)
		if err != nil {
			t.Fatal(err)
		}
		args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
		notOverlaid(t, args, cache)
		if w == library && !hasSeq(args, "--bind", library, library) {
			t.Errorf("the writable root must be bound: %v", args)
		}
	}

	linked := materializeWorkspace(t, LinkedWorktree)
	mainRepo := strings.TrimSuffix(linked, "-wt")
	facts := overlayFacts(t.TempDir())
	facts.XDGCacheHome = mainRepo
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, facts, linked)
	if err != nil {
		t.Fatal(err)
	}
	notOverlaid(t, buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, linked), mainRepo)
}

// A cache root removed on the host after the wrapper was built (go clean
// -modcache outside the sandbox) is recreated at the next spawn and overlaid
// again, as at wrapper creation.
func TestWrapRecreatesACacheRootRemovedSinceTheWrapperWasBuilt(t *testing.T) {
	gocache := filepath.Join(t.TempDir(), "gocache")
	if err := os.MkdirAll(gocache, 0o755); err != nil {
		t.Fatal(err)
	}
	facts := HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true, GoCache: gocache}
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(gocache); err != nil {
		t.Fatal(err)
	}
	argv := w.Wrap([]string{"/bin/true"}, cwd)
	if fi, err := os.Stat(gocache); err != nil || !fi.IsDir() {
		t.Fatalf("the removed cache root must be recreated at spawn: %v", err)
	}
	if !hasSeq(argv, "--overlay-src", gocache, "--tmp-overlay", gocache) {
		t.Errorf("the recreated cache root must be overlaid: %v", argv)
	}
}

// A cache root whose symlinked parent was retargeted into the worktree after
// resolution is not overlaid at the next spawn: its overlay would swallow
// edits to the workspace there.
func TestWrapSkipsACacheRootRetargetedIntoTheWorktree(t *testing.T) {
	base := overlayFixtureDir(t)
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(realDir, "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}
	gocache := filepath.Join(link, "cache")
	facts := HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true, GoCache: gocache}
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewWrapper(rp, facts.BwrapPath, SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(w.Policy().CacheRoots, gocache) {
		t.Fatalf("fixture: the cache root must be served at first: %v", w.Policy().CacheRoots)
	}
	inWorktree := filepath.Join(cwd, "sub")
	if err := os.MkdirAll(filepath.Join(inWorktree, "cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(inWorktree, link); err != nil {
		t.Fatal(err)
	}
	if argv := w.Wrap([]string{"/bin/true"}, cwd); slices.Contains(argv, gocache) {
		t.Errorf("a cache root now resolving inside the worktree must not be overlaid: %v", argv)
	}
}

// overlayFixture resolves a workspace-write policy on an overlay-capable host.
func overlayFixture(t *testing.T, facts HostFacts) (ResolvedPolicy, string) {
	t.Helper()
	facts.OS, facts.BwrapPath, facts.BwrapCapable, facts.OverlaySupported = "linux", "/usr/bin/bwrap", true, true
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	return rp, cwd
}

// A cache root whose real location lies inside another's is served by the
// outer overlay alone at each spawn (a nested overlay is a mountpoint go clean
// -modcache cannot remove), but one merely spelled under another that links
// elsewhere (~/.cache/go-build -> /ssd/go-build) keeps its own overlay.
func TestLiveCacheRootsServeNestedOnesThroughTheOuterOverlay(t *testing.T) {
	home := overlayFixtureDir(t)
	modcache := filepath.Join(home, "go", "pkg", "mod")
	elsewhere := filepath.Join(overlayFixtureDir(t), "go-build")
	for _, d := range []string{modcache, filepath.Join(home, ".cache"), elsewhere} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gocache := filepath.Join(home, ".cache", "go-build")
	if err := os.Symlink(elsewhere, gocache); err != nil {
		t.Fatal(err)
	}
	rp, _ := overlayFixture(t, HostFacts{Home: home, GoModCache: modcache, GoCache: gocache})
	live := liveCacheRoots(rp)
	if slices.Contains(live, modcache) || !slices.Contains(live, filepath.Join(home, "go", "pkg")) {
		t.Errorf("a nested GOMODCACHE must be served by its parent's overlay alone: %v", live)
	}
	if !slices.Contains(live, gocache) {
		t.Errorf("a GOCACHE linked out of ~/.cache must keep its own overlay: %v", live)
	}
}

// A cache root whose symlinked parent was retargeted after resolution so the
// root now resolves to a shared tree (a temp root, /) fails the shared-tree
// guard at the next spawn and is not overlaid.
func TestLiveCacheRootsReapplyTheSharedTreeGuard(t *testing.T) {
	base := overlayFixtureDir(t)
	disk := filepath.Join(base, "disk")
	if err := os.MkdirAll(filepath.Join(disk, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "current")
	if err := os.Symlink(disk, link); err != nil {
		t.Fatal(err)
	}
	gocache := filepath.Join(link, "tmp")
	rp, _ := overlayFixture(t, HostFacts{Home: t.TempDir(), GoCache: gocache})
	if !slices.Contains(liveCacheRoots(rp), gocache) {
		t.Fatalf("fixture: the cache root must be served at first: %v", liveCacheRoots(rp))
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", link); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(liveCacheRoots(rp), gocache) {
		t.Errorf("a cache root now resolving to /tmp must not be overlaid: %v", liveCacheRoots(rp))
	}
}

// A cache root that could not be made a directory at wrapper creation stays
// in the policy, so it is served once it becomes available.
func TestWrapperKeepsACacheRootUnavailableAtCreation(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "volume")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	gocache := filepath.Join(blocker, "gocache")
	rp, _ := overlayFixture(t, HostFacts{Home: t.TempDir(), GoCache: gocache})
	w, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(liveCacheRoots(w.Policy()), gocache) {
		t.Fatalf("an unavailable cache root must not be overlaid")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(gocache, 0o755); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(liveCacheRoots(w.Policy()), gocache) {
		t.Errorf("a cache root that became available must be overlaid: %v", w.Policy().CacheRoots)
	}
}

// bwrap's private /tmp hides a cache root spelled under /tmp, so such a root
// cannot serve another cache that merely resolves inside it: that other root
// keeps its own overlay.
func TestLiveCacheRootsDoNotNestUnderARootSpelledInTmp(t *testing.T) {
	store := overlayFixtureDir(t)
	gocache := filepath.Join(store, "go-build")
	if err := os.MkdirAll(gocache, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "cache-link") // under /tmp in the Linux harness
	if err := os.Symlink(store, link); err != nil {
		t.Fatal(err)
	}
	if !identifier.PathUnder(link, "/tmp") {
		t.Skip("the test temp dir is not under /tmp here")
	}
	rp, _ := overlayFixture(t, HostFacts{Home: t.TempDir(), XDGCacheHome: link, GoCache: gocache})
	if !slices.Contains(liveCacheRoots(rp), gocache) {
		t.Errorf("a cache resolving inside a /tmp-spelled root must keep its own overlay: %v", liveCacheRoots(rp))
	}
}

// A cache root that was an ordinary directory at resolution but has since been
// replaced by a link through a private mount is not overlaid at the next
// spawn: its overlay would no longer sit over the storage it names.
func TestLiveCacheRootsDropARootLaterLinkedThroughAPrivateMount(t *testing.T) {
	store := overlayFixtureDir(t)
	dirInTmp, err := os.MkdirTemp("/tmp", "evener-cache-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dirInTmp) })
	gocache := filepath.Join(dirInTmp, "gocache")
	if err := os.MkdirAll(gocache, 0o755); err != nil {
		t.Fatal(err)
	}
	if linksThroughPrivateMount(gocache) {
		t.Skip("/tmp is itself a link on this host")
	}
	rp, _ := overlayFixture(t, HostFacts{Home: overlayFixtureDir(t), GoCache: gocache})
	if !slices.Contains(liveCacheRoots(rp), gocache) {
		t.Fatalf("fixture: the ordinary /tmp cache root must be served at first: %v", liveCacheRoots(rp))
	}
	if err := os.Remove(gocache); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(store, gocache); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(liveCacheRoots(rp), gocache) {
		t.Errorf("a cache root now linked through /tmp must not be overlaid: %v", liveCacheRoots(rp))
	}
}

// The plugin store is re-bound read-only after the tmpfs that masks
// ~/.config/evener, so the carve-out wins over the mask (#4171).
func TestBuildBwrapArgvRebindsEvenerContentAfterTheMask(t *testing.T) {
	home := t.TempDir()
	config := filepath.Join(home, ".config", "evener")
	store := filepath.Join(config, "plugins")
	if err := os.MkdirAll(store, 0o755); err != nil {
		t.Fatal(err)
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{store}
	cwd := materializeWorkspace(t, MainCheckout)
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			rp, err := Resolve(SandboxPolicy{Mode: mode, Network: new(true)}, facts, cwd)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
			maskIdx := seqIndex(args, "--tmpfs", config)
			bindIdx := seqIndex(args[maskIdx+1:], "--ro-bind", store, store)
			if maskIdx < 0 || bindIdx < 0 {
				t.Fatalf("the store %q must be re-bound read-only after the mask of %q: %v", store, config, args)
			}
			if seqIndex(args, "--bind", store, store) >= 0 {
				t.Errorf("the store must never be bound writable: %v", args)
			}
		})
	}
}

// Inside the carve-out, an installed copy's .git (where a cloned plugin keeps
// its remote URL) is masked again after the read-only re-bind.
func TestBuildBwrapArgvMasksGitInsideEvenerContent(t *testing.T) {
	home := t.TempDir()
	cache := filepath.Join(home, ".config", "evener", "plugins", "cache")
	gitDir := filepath.Join(cache, "mkt", "plugin", "abc", ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{cache}
	cwd := materializeWorkspace(t, MainCheckout)
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			rp, err := Resolve(SandboxPolicy{Mode: mode, Network: new(true)}, facts, cwd)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
			bindIdx := seqIndex(args, "--ro-bind", cache, cache)
			if bindIdx < 0 || seqIndex(args[bindIdx:], "--tmpfs", gitDir) < 0 {
				t.Errorf("%q must be masked after the carve-out's re-bind: %v", gitDir, args)
			}
		})
	}
}

// bwrap masks a .git at any depth inside the carve-out, matching the file
// tools and Seatbelt. A tree too large to inspect fully at spawn stays masked
// for spawned processes rather than being re-granted with .git entries unseen.
func TestBuildBwrapArgvMasksDeepGitAndSkipsUninspectableRoots(t *testing.T) {
	home := t.TempDir()
	skills := filepath.Join(home, ".config", "evener", "skills")
	deepGit := filepath.Join(skills, "a", "b", "c", "d", "e", ".git")
	if err := os.MkdirAll(deepGit, 0o755); err != nil {
		t.Fatal(err)
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{skills}
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeReadOnly, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd); !hasSeq(args, "--tmpfs", deepGit) {
		t.Errorf("a deep .git %q must be masked: %v", deepGit, args)
	}

	if _, complete := gitDirsUnder(skills, 3); complete {
		t.Errorf("a tree larger than the walk budget must be reported incomplete, so its root is not re-granted")
	}
}

// A subdirectory the walk cannot list may still hide a .git reachable by name,
// so a root with one is reported incomplete and is not re-granted.
func TestGitDirsUnderReportsAnUnlistableSubtreeIncomplete(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can list any directory")
	}
	root := t.TempDir()
	hidden := filepath.Join(root, "plugin", "hidden")
	if err := os.MkdirAll(filepath.Join(hidden, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(hidden, 0o311); err != nil { // search but no read
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(hidden, 0o755) })
	if _, complete := gitDirsUnder(root, gitWalkBudget); complete {
		t.Error("a walk that could not list a subdirectory must be reported incomplete")
	}
}

// With ~/.config/evener a symlink, the carve-out is listed under both
// spellings, which resolve to one directory. It is bound once, and its .git
// masks land after every carve-out bind, so no later bind covers them.
func TestBuildBwrapArgvMasksGitAfterEveryBindOfASymlinkedCarveOut(t *testing.T) {
	home := clean(t.TempDir())
	realConfig := filepath.Join(clean(t.TempDir()), "real-evener")
	realCache := filepath.Join(realConfig, "plugins", "cache")
	realGit := filepath.Join(realCache, "mkt", "plugin", "abc", ".git")
	if err := os.MkdirAll(realGit, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realConfig, filepath.Join(home, ".config", "evener")); err != nil {
		t.Fatal(err)
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{filepath.Join(home, ".config", "evener", "plugins", "cache")}
	cwd := materializeWorkspace(t, MainCheckout)
	for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
		t.Run(mode.String(), func(t *testing.T) {
			rp, err := Resolve(SandboxPolicy{Mode: mode, Network: new(true)}, facts, cwd)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
			binds, lastBind := 0, -1
			for i := 0; i+2 < len(args); i++ {
				if args[i] == "--ro-bind" && args[i+1] == realCache && args[i+2] == realCache {
					binds++
					lastBind = i
				}
			}
			if binds != 1 {
				t.Errorf("the carve-out must be bound once, got %d binds: %v", binds, args)
			}
			if lastBind < 0 || seqIndex(args[lastBind:], "--tmpfs", realGit) < 0 {
				t.Errorf("%q must be masked after the carve-out's last bind: %v", realGit, args)
			}
		})
	}
}

// A .git that is a symlink is never masked at its target outside the
// carve-out (a skill's .git pointing at the workspace's .git, or at /, would
// hide that instead): one pointing outside leaves the carve-out masked for
// spawned processes, and one pointing inside is masked at its target.
func TestGitDirsUnderJudgesSymlinkedGitEntries(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	inside := filepath.Join(root, "store", "real.git")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(inside, filepath.Join(root, "a", ".git")); err != nil {
		t.Fatal(err)
	}
	found, complete := gitDirsUnder(root, gitWalkBudget)
	resolvedInside, _ := filepath.EvalSymlinks(inside)
	if !complete || !slices.Contains(found, resolvedInside) {
		t.Errorf("a .git linked inside the carve-out must be masked at its target %q: %v (complete=%v)", resolvedInside, found, complete)
	}
	if err := os.MkdirAll(filepath.Join(root, "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "b", ".git")); err != nil {
		t.Fatal(err)
	}
	if _, complete := gitDirsUnder(root, gitWalkBudget); complete {
		t.Errorf("a .git linked outside the carve-out must leave it uninspectable, so it stays masked")
	}
}

// The walk budget bounds directory reads themselves, not only visited
// entries, so one huge directory is not read and sorted whole at each spawn.
func TestGitDirsUnderStopsReadingAHugeDirectoryAtTheBudget(t *testing.T) {
	root := t.TempDir()
	for i := range 40 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%02d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	reads := 0
	old := gitReadDirChunk
	gitReadDirChunk = func(f *os.File, n int) ([]os.DirEntry, error) {
		reads++
		return f.ReadDir(n)
	}
	t.Cleanup(func() { gitReadDirChunk = old })
	if _, complete := gitDirsUnder(root, 10); complete {
		t.Fatalf("a directory past the budget must be reported incomplete")
	}
	if reads > 2 {
		t.Errorf("the walk must stop reading once the budget is spent, read %d chunks", reads)
	}
}

// In a read-anywhere mode a carve-out's symlinked spelling under /tmp is
// hidden by the private /tmp, so it is recreated as a link too.
func TestBuildBwrapArgvRecreatesACarveOutSpellingUnderTmp(t *testing.T) {
	home, err := os.MkdirTemp("/tmp", "evener-home-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	realConfig := overlayFixtureDir(t)
	if err := os.MkdirAll(filepath.Join(realConfig, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realConfig, filepath.Join(home, ".config", "evener")); err != nil {
		t.Fatal(err)
	}
	skills := filepath.Join(home, ".config", "evener", "skills")
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{skills}
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeReadOnly, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	resolved, _ := filepath.EvalSymlinks(skills)
	if args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd); !hasSeq(args, "--symlink", resolved, skills) {
		t.Errorf("a carve-out spelled under /tmp must be recreated as a link in read-anywhere modes: %v", args)
	}
}

// With Evener's config mask removed by the user, the carve-out is still bound
// (restricted mode needs the read grant) but its .git is not masked: nothing
// masks that directory any more.
func TestBuildBwrapArgvLeavesGitUnmaskedWithoutTheConfigMask(t *testing.T) {
	home := t.TempDir()
	skills := filepath.Join(home, ".config", "evener", "skills")
	gitDir := filepath.Join(skills, "mine", ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{skills}
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true), DenylistRemove: []string{".config/evener"}}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(rp.FileTool.ReadRoots, skills) {
		t.Errorf("the skills read grant must stay when the config mask is removed: %v", rp.FileTool.ReadRoots)
	}
	args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
	if !hasSeq(args, "--ro-bind", skills, skills) {
		t.Errorf("restricted mode must still bind the skills dir: %v", args)
	}
	if hasSeq(args, "--tmpfs", gitDir) {
		t.Errorf("a .git the user unmasked must not be masked: %v", args)
	}
}

// A carve-out spelling already exposed by the read-only re-bind of a /tmp cwd
// gets no link of its own (creating one over the existing path would make
// bubblewrap fail).
func TestBuildBwrapArgvSkipsALinkForASpellingTheCwdBindExposes(t *testing.T) {
	cwd := tmpMainCheckout(t)
	realConfig := overlayFixtureDir(t)
	if err := os.MkdirAll(filepath.Join(realConfig, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	xdg := filepath.Join(cwd, ".xdg")
	if err := os.MkdirAll(xdg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realConfig, filepath.Join(xdg, "evener")); err != nil {
		t.Fatal(err)
	}
	skills := filepath.Join(xdg, "evener", "skills")
	facts := bwrapFacts(t.TempDir())
	facts.EvenerConfigRoot = filepath.Join(xdg, "evener")
	facts.EvenerContentRoots = []string{skills}
	rp, err := Resolve(SandboxPolicy{Mode: ModeReadOnly, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(rp.UnmaskedRoots, skills) {
		t.Skipf("fixture: the skills dir is not carved out here: %v", rp.UnmaskedRoots)
	}
	if args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd); slices.Contains(args, "--symlink") {
		t.Errorf("a spelling the cwd bind already exposes must get no link: %v", args)
	}
}

// With Evener's config mask removed, nothing masks the carve-out's .git, so a
// tree the walk cannot vouch for (here a .git linked outside it) is still
// bound: the walk only decides what to mask, and there is nothing to mask.
func TestBuildBwrapArgvBindsAnUninspectableCarveOutWithoutTheConfigMask(t *testing.T) {
	home := t.TempDir()
	skills := filepath.Join(home, ".config", "evener", "skills")
	if err := os.MkdirAll(filepath.Join(skills, "mine"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(skills, "mine", ".git")); err != nil {
		t.Fatal(err)
	}
	facts := bwrapFacts(home)
	facts.EvenerContentRoots = []string{skills}
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: new(true), DenylistRemove: []string{".config/evener"}}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd); !hasSeq(args, "--ro-bind", skills, skills) {
		t.Errorf("an unmasked carve-out must be bound even when its walk is incomplete: %v", args)
	}
}

// The minimal --dev hides /dev/shm as the private tmpfs hides /tmp, so a
// carve-out spelled there through a link is recreated in read-anywhere modes.
func TestBuildBwrapArgvRecreatesACarveOutSpellingUnderDevShm(t *testing.T) {
	xdg, err := os.MkdirTemp("/dev/shm", "evener-xdg-")
	if err != nil {
		t.Skipf("no writable /dev/shm: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(xdg) })
	realConfig := overlayFixtureDir(t)
	if err := os.MkdirAll(filepath.Join(realConfig, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realConfig, filepath.Join(xdg, "evener")); err != nil {
		t.Fatal(err)
	}
	skills := filepath.Join(xdg, "evener", "skills")
	facts := bwrapFacts(t.TempDir())
	facts.EvenerConfigRoot = filepath.Join(xdg, "evener")
	facts.EvenerContentRoots = []string{skills}
	cwd := materializeWorkspace(t, MainCheckout)
	rp, err := Resolve(SandboxPolicy{Mode: ModeReadOnly, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(rp.UnmaskedRoots, skills) {
		t.Fatalf("fixture: the skills dir is not carved out here: %v", rp.UnmaskedRoots)
	}
	resolved, _ := filepath.EvalSymlinks(skills)
	if args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd); !hasSeq(args, "--symlink", resolved, skills) {
		t.Errorf("a carve-out spelled under /dev/shm must be recreated as a link in read-anywhere modes: %v", args)
	}
}

// A sandboxed shell writes to its own scratch and temp and nothing else in the
// temp tree: the root's scratch tree is re-exposed read-only for read-anywhere
// modes, and no other session's temp directory is.
func TestBwrapBindsBothSessionDirs(t *testing.T) {
	user := UserTempDir("/tmp")
	scratch := filepath.Join(user, "scratch", "ROOT", "S1")
	tmp := filepath.Join(user, "tmp", "S1")
	rp := ResolvedPolicy{Mode: ModeReadOnly, Backend: BackendBwrap, Spawned: AccessScope{Read: ReadAnywhere}}
	argv := buildBwrapArgv(rp, SessionDirs{Scratch: scratch, Tmp: tmp}, "")

	var writable, readOnly []string
	for i := 0; i+2 < len(argv); i++ {
		switch argv[i] {
		case "--bind":
			writable = append(writable, argv[i+1])
		case "--ro-bind":
			readOnly = append(readOnly, argv[i+1])
		}
	}
	if want := []string{scratch, tmp}; !slices.Equal(writable, want) {
		t.Errorf("writable binds = %v, want %v", writable, want)
	}
	for _, path := range readOnly {
		if path != "/" && identifier.PathUnder(tmp, path) {
			t.Errorf("read-only bind %q exposes the temp tree", path)
		}
	}
}

// A read root holding the temp directory is re-bound read-only over it, so the
// writable bind has to be repeated after that mount.
func TestBwrapKeepsTempWritableUnderAReadRoot(t *testing.T) {
	root := t.TempDir()
	if !identifier.PathUnder(root, "/tmp") {
		t.Skip("only a read root under /tmp is re-bound")
	}
	tmp := filepath.Join(root, "tmp", "S1")
	rp := ResolvedPolicy{Mode: ModeRestricted, Backend: BackendBwrap, Spawned: AccessScope{Read: ReadWorktreeOnly, ReadRoots: []string{root}}}
	argv := buildBwrapArgv(rp, SessionDirs{Tmp: tmp}, "")

	lastMount := func(flag, path string) int {
		at := -1
		for i := 0; i+2 < len(argv); i++ {
			if argv[i] == flag && argv[i+1] == path && argv[i+2] == path {
				at = i
			}
		}
		return at
	}
	readOnly, writable := lastMount("--ro-bind", root), lastMount("--bind", tmp)
	if readOnly < 0 || writable < readOnly {
		t.Errorf("temp's writable bind at %d must follow the read root's read-only bind at %d: %v", writable, readOnly, argv)
	}
}

// TestBuildBwrapArgvBindsALinkedDirectoryRoot: a read root that is a link to a
// DIRECTORY keeps the bind it always had. On a merged-usr host /bin, /sbin and
// /lib are links into /usr, and recreating those as links changed every
// restricted sandbox on such a host. Only a link to a single file is recreated.
func TestBuildBwrapArgvBindsALinkedDirectoryRoot(t *testing.T) {
	base := t.TempDir()
	usr := filepath.Join(base, "usr")
	if err := os.MkdirAll(usr, 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(base, "bin")
	if err := os.Symlink(usr, bin); err != nil {
		t.Fatal(err)
	}

	rp, cwd, _ := resolveFixture(t, ModeRestricted, true)
	rp.Spawned.ReadRoots = append(rp.Spawned.ReadRoots, usr, bin)
	args := buildBwrapArgv(rp, SessionDirs{}, cwd)

	if !hasSeq(args, "--ro-bind", bin, bin) {
		t.Errorf("a read root that links to a directory must be bound at its path: %v", args)
	}
	if hasSeq(args, "--symlink", usr, bin) {
		t.Errorf("a read root that links to a directory must not be recreated as a link: %v", args)
	}
}

// These cover the cache overlay's lower in the argv alone: this host's
// bubblewrap cannot mount an unprivileged overlay, so no sandbox runs here.

func overlayPolicy(t *testing.T, home, goModCache string) ResolvedPolicy {
	t.Helper()
	cwd := materializeWorkspace(t, MainCheckout)
	facts := HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true, GoModCache: goModCache}
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if rp.CacheStrategy != CacheOverlay {
		t.Fatalf("test premise: cache strategy = %v, want overlay", rp.CacheStrategy)
	}
	return rp
}

// A cache root reached through a link is overlaid from where it resolved when
// the policy was built, even once the link points elsewhere.
func TestBuildBwrapArgvOverlaysACacheRootFromItsRecordedLocation(t *testing.T) {
	home := varTmpDir(t)
	recorded, other := filepath.Join(varTmpDir(t), "modcache"), filepath.Join(varTmpDir(t), "elsewhere")
	for _, d := range []string{recorded, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	spelled := filepath.Join(home, "gomod")
	if err := os.Symlink(recorded, spelled); err != nil {
		t.Fatal(err)
	}
	rp := overlayPolicy(t, home, spelled)
	relink(t, other, spelled)
	args := buildBwrapArgv(rp, SessionDirs{Scratch: "/tmp/s"}, rp.Git.WorktreeRoot)
	if !hasSeq(args, "--overlay-src", recorded, "--tmp-overlay", spelled) {
		t.Fatalf("want the overlay of %s from its recorded location %s: %v", spelled, recorded, args)
	}
}

// A cache root is served by whether its recorded location can be an overlay
// lower, wherever its link points by now. One that is not served leaves the go
// cache in the session's own directory.
func TestACacheRootIsJudgedAtItsRecordedLocation(t *testing.T) {
	for name, tc := range map[string]struct {
		lowers func(recorded, other string) string // the only place an overlay works on, or anywhere
		change func(t *testing.T, recorded string)
		served bool
	}{
		"recorded works": {func(recorded, _ string) string { return recorded }, func(*testing.T, string) {}, true},
		"only new works": {func(_, other string) string { return other }, func(*testing.T, string) {}, false},
		"recorded gone": {nil, func(t *testing.T, recorded string) {
			if err := os.Remove(recorded); err != nil {
				t.Fatal(err)
			}
		}, false},
		"recorded is a link": {nil, func(t *testing.T, recorded string) {
			relink(t, varTmpDir(t), recorded)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			home := varTmpDir(t)
			recorded, other := filepath.Join(varTmpDir(t), "modcache"), filepath.Join(varTmpDir(t), "elsewhere")
			for _, d := range []string{recorded, other} {
				if err := os.Mkdir(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			spelled := filepath.Join(home, "gomod")
			symlink(t, recorded, spelled)
			rp := overlayPolicy(t, home, spelled)
			relink(t, other, spelled)
			tc.change(t, recorded)
			rp.resolveHost.OverlayLowerOK = func(root string) bool {
				return tc.lowers == nil || resolveExistingPrefix(root) == tc.lowers(recorded, other)
			}
			if got := slices.Contains(liveCacheRoots(rp), spelled); got != tc.served {
				t.Errorf("overlaid = %v, want %v", got, tc.served)
			}
			dirs := SessionDirs{Scratch: "/session-scratch", Tmp: "/session-tmp"}
			env := ApplyEnvFloor([]string{"HOME=" + home, "GOMODCACHE=" + spelled}, rp, dirs, rp.Git.WorktreeRoot)
			cache, _ := envValue(env, "GOMODCACHE")
			if kept := cache == spelled; kept != tc.served {
				t.Errorf("GOMODCACHE = %q, want it kept: %v", cache, tc.served)
			}
			if !tc.served && !isUnder(cache, dirs.Tmp) {
				t.Errorf("GOMODCACHE = %q, want it in the session's %s", cache, dirs.Tmp)
			}
		})
	}
}

// A cache root that resolves inside a masked path is not overlaid.
func TestCacheRootResolvingIntoAMaskIsNotServed(t *testing.T) {
	home := varTmpDir(t)
	masked := filepath.Join(home, ".ssh", "modcache")
	if err := os.MkdirAll(masked, 0o755); err != nil {
		t.Fatal(err)
	}
	spelled := filepath.Join(home, "gomod")
	if err := os.Symlink(masked, spelled); err != nil {
		t.Fatal(err)
	}
	rp := overlayPolicy(t, home, spelled)
	if !slices.Contains(rp.CacheRoots, spelled) {
		t.Fatalf("test premise: %s is not a cache root: %v", spelled, rp.CacheRoots)
	}
	if live := liveCacheRoots(rp); slices.Contains(live, spelled) {
		t.Fatalf("a cache root resolving into ~/.ssh is overlaid: %v", live)
	}
}

// An overlay lower that is now a link refuses the command.
func TestOverlaySourceThatIsNowALinkRefuses(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "cache")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	_, err := openBindSources(ResolvedPolicy{}, []string{"--overlay-src", link, "--tmp-overlay", link})
	if _, refused := errors.AsType[*RefusalError](err); !refused {
		t.Fatalf("openBindSources = %v, want a refusal", err)
	}
}

// A bubblewrap command gets the same number of arguments, mount checks, walked
// names and opened sources however many linked worktrees the repository has and
// wherever they are, in the main checkout and in a linked worktree, whether or not
// git reads per-worktree config files.
func TestBwrapSpawnDoesNotScaleWithWorktrees(t *testing.T) {
	t.Parallel()
	type cost struct{ args, checks, walked, opened int }
	type repository struct {
		hub   string
		lanes []string
	}
	build := func(t *testing.T, n int, inside, worktreeConfig bool) repository {
		hub, lanes := materializeWorktrees(t, n, inside)
		if worktreeConfig {
			gittest.Run(t, hub, "config", "extensions.worktreeConfig", "true")
			for _, lane := range lanes {
				config := filepath.Join(hub, ".git", "worktrees", filepath.Base(lane), "config.worktree")
				if err := os.WriteFile(config, []byte("[probe]\n\tvalue = x\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		return repository{hub, lanes}
	}
	measure := func(t *testing.T, mode Mode, r repository, linked bool) cost {
		n, cwd := len(r.lanes), r.hub
		if linked {
			cwd = r.lanes[0]
		}
		net := true
		rp, err := Resolve(SandboxPolicy{Mode: mode, Network: &net}, bwrapFacts(t.TempDir()), cwd)
		if err != nil {
			t.Fatalf("Resolve(n=%d): %v", n, err)
		}
		w := &Wrapper{policy: rp, binaryPath: "/usr/bin/bwrap"}
		if err := w.checkSpawn(rp.spawnNames()); err != nil {
			t.Fatalf("checkSpawn(n=%d): %v", n, err)
		}
		argv := buildBwrapArgv(rp, SessionDirs{}, cwd)
		ids, err := openBindSources(rp, argv)
		if err != nil {
			t.Fatalf("openBindSources(n=%d): %v", n, err)
		}
		return cost{args: len(argv), checks: len(mountChecks(argv, ids)), walked: walkedNames(rp), opened: len(ids)}
	}
	for place, inside := range worktreePlaces {
		for _, worktreeConfig := range []bool{false, true} {
			few, many := build(t, 2, inside, worktreeConfig), build(t, 9, inside, worktreeConfig)
			for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
				for name, linked := range map[string]bool{"main checkout": false, "linked worktree": true} {
					t.Run(fmt.Sprintf("%s/%s/%s/worktree config %v", mode, name, place, worktreeConfig), func(t *testing.T) {
						if small, large := measure(t, mode, few, linked), measure(t, mode, many, linked); small != large {
							t.Errorf("2 worktrees cost %+v, 9 cost %+v", small, large)
						}
					})
				}
			}
		}
	}
}

// registryFixture is a repository with two linked worktrees, one inside the main
// checkout and one beside it.
type registryFixture struct {
	facts                HostFacts
	main, inside, beside string
}

func newRegistryFixture(t *testing.T) registryFixture {
	t.Helper()
	f := registryFixture{facts: requireRealBwrap(t)}
	f.facts.Home = t.TempDir()
	base := varTmpDir(t)
	f.main = filepath.Join(base, "main")
	if err := os.Mkdir(f.main, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, f.main, "init", "-q")
	for name, content := range map[string]string{"f": "start\n", ".gitignore": ".worktrees/\n"} {
		if err := os.WriteFile(filepath.Join(f.main, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, f.main, "add", "f", ".gitignore")
	gittest.Run(t, f.main, "commit", "-qm", "start")
	f.inside, f.beside = filepath.Join(f.main, ".worktrees", "inside"), filepath.Join(base, "beside")
	gittest.Run(t, f.main, "worktree", "add", "-q", f.inside, "-b", "inside")
	gittest.Run(t, f.main, "worktree", "add", "-q", f.beside, "-b", "beside")
	return f
}

func (f registryFixture) registry() string { return filepath.Join(f.main, ".git", "worktrees") }

func (f registryFixture) entry(lane string) string {
	return filepath.Join(f.registry(), filepath.Base(lane))
}

func (f registryFixture) wrapper(t *testing.T, cwd string, writable ...string) *Wrapper {
	t.Helper()
	return grantWrapper(t, f.facts, SandboxPolicy{Mode: ModeWorkspaceWrite, ExtraWritableRoots: writable}, cwd)
}

const gitIdentity = `export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com
`

func requireRuns(t *testing.T, w *Wrapper, cwd, script string) {
	t.Helper()
	if out, err := confineAndRun(t, w, cwd, "set -e\n"+gitIdentity+script); err != nil {
		t.Fatalf("the command failed: %v\n%s", err, out)
	}
}

func requireFails(t *testing.T, w *Wrapper, cwd, script string) {
	t.Helper()
	if out, err := confineAndRun(t, w, cwd, gitIdentity+script); err == nil {
		t.Errorf("%q succeeded\n%s", script, out)
	}
}

// From the main checkout, a command does its own git work and works on files in
// other worktrees, but changes nothing git keeps about those worktrees.
func TestBwrapMainCheckoutLeavesOtherWorktreesEntriesAlone(t *testing.T) {
	f := newRegistryFixture(t)
	w := f.wrapper(t, f.main)
	requireRuns(t, w, f.main, `
git checkout -qb topic
echo one >> f && git commit -qam one
git checkout -q -
echo two > g && git add g && git commit -qm two
git rebase -q topic
git branch -qD topic
test "$(git worktree list | wc -l)" = 3
git gc -q --auto
cd .worktrees/inside
git status --short && git log --oneline
echo edited >> f
git diff --stat | grep -q f
`)
	before := treeOf(t, f.registry())
	for _, lane := range []string{f.inside, f.beside} {
		entry := f.entry(lane)
		for _, name := range []string{"config", "config.worktree", "commondir", "gitdir", "HEAD", "index", "locked"} {
			requireFails(t, w, f.main, "echo x > "+filepath.Join(entry, name))
		}
		requireFails(t, w, f.main, "rm -f "+filepath.Join(entry, "commondir"))
		requireFails(t, w, f.main, "mv "+entry+" aside")
	}
	requireFails(t, w, f.main, "ln -s /nowhere "+filepath.Join(f.registry(), "added"))
	requireFails(t, w, f.main, "mv "+f.registry()+" aside")
	requireSameTree(t, f.registry(), before, "after the refused writes")
}

// In a linked worktree a command commits and rebases through its own entry,
// whose config and pointer files stay read-only, as every other entry does.
func TestBwrapLinkedWorktreeWritesOnlyItsOwnEntry(t *testing.T) {
	f := newRegistryFixture(t)
	w := f.wrapper(t, f.inside)
	requireRuns(t, w, f.inside, `
echo one >> f && git commit -qam one
git checkout -qb topic
echo two > g && git add g && git commit -qm two
git checkout -q inside
echo three > h && git add h && git commit -qm three
git rebase -q topic
test "$(git log --oneline | wc -l)" = 4
`)
	own, other := f.entry(f.inside), f.entry(f.beside)
	for _, name := range []string{"config", "config.worktree", "commondir", "gitdir", "hooks/pre-commit"} {
		requireFails(t, w, f.inside, "echo x > "+filepath.Join(own, name))
	}
	requireFails(t, w, f.inside, "mv "+own+" "+own+"-moved")
	for _, name := range []string{"HEAD", "commondir"} {
		requireFails(t, w, f.inside, "echo x > "+filepath.Join(other, name))
	}
}

// Git's cleanup works in both kinds of checkout: the automatic one a commit
// starts packs the repository and prints nothing, and a full one succeeds. Git
// settings the command's environment already carries still apply.
func TestBwrapGitCleansUpBesideAReadOnlyRegistry(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "probe.value")
	t.Setenv("GIT_CONFIG_VALUE_0", "kept")
	const packs = `ls "$(git rev-parse --git-common-dir)/objects/pack" | grep -c 'pack$'`
	for _, name := range []string{"main checkout", "linked worktree"} {
		t.Run(name, func(t *testing.T) {
			f := newRegistryFixture(t)
			cwd := f.main
			if name == "linked worktree" {
				cwd = f.inside
			}
			// Git also prunes entries whose worktree has been gone for months.
			entry := filepath.Join(f.main, ".git", "worktrees", filepath.Base(f.beside))
			longAgo := time.Now().AddDate(-1, 0, 0)
			if err := errors.Join(os.Rename(f.beside, f.beside+"-gone"),
				os.Chtimes(filepath.Join(entry, "gitdir"), longAgo, longAgo),
				os.Chtimes(filepath.Join(entry, "index"), longAgo, longAgo)); err != nil {
				t.Fatal(err)
			}
			w := f.wrapper(t, cwd)
			requireRuns(t, w, cwd, `
for i in 1 2 3; do echo $i >> f; git commit -qam $i; git repack -dq; done
test "$(`+packs+`)" -gt 1
echo auto >> f
said=$(git -c gc.autoPackLimit=1 -c gc.autoDetach=false commit -qam auto 2>&1)
test -z "$said" || { echo "$said"; exit 1; }
test "$(`+packs+`)" = 1
git gc -q
test "$(git config probe.value)" = kept
`)
		})
	}
}

// A repository without linked worktrees, or whose last one is removed while the
// session runs, starts its next command, and that command cannot add an entry.
func TestBwrapCommandsRunWithoutAWorktreeRegistry(t *testing.T) {
	f := newRegistryFixture(t)
	w := f.wrapper(t, f.main)
	requireRuns(t, w, f.main, "git status --short")
	gittest.Run(t, f.main, "worktree", "remove", "--force", f.inside)
	gittest.Run(t, f.main, "worktree", "remove", "--force", f.beside)
	if _, err := os.Lstat(f.registry()); !os.IsNotExist(err) {
		t.Fatalf("git kept the registry after the last worktree: %v", err)
	}
	for _, w := range []*Wrapper{w, f.wrapper(t, f.main)} {
		requireRuns(t, w, f.main, "echo x >> f && git commit -qam next")
		requireFails(t, w, f.main, "mkdir -p "+filepath.Join(f.registry(), "added"))
		if err := os.Remove(f.registry()); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
}

// A registry that disappears after the check is still held as an empty
// read-only directory, never as a file.
func TestBwrapHoldsTheNameOfAMissingRegistry(t *testing.T) {
	t.Parallel()
	hub, _ := materializeWorktreeHub(t, 0)
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite}, bwrapFacts(t.TempDir()), hub)
	if err != nil {
		t.Fatal(err)
	}
	registry := worktreeRegistry(rp.Git.CommonDir)
	if pathExists(registry) {
		t.Fatalf("%s exists", registry)
	}
	if argv := buildBwrapArgv(rp, SessionDirs{}, hub); !hasSeq(argv, "--tmpfs", registry, "--remount-ro", registry) {
		t.Errorf("the missing registry is not held: %q", argv)
	}
}

// Adding a worktree by hand in a sandboxed command fails and leaves the
// repository as usable as before.
func TestBwrapAddingAWorktreeByHandLeavesTheRepositoryUsable(t *testing.T) {
	f := newRegistryFixture(t)
	w := f.wrapper(t, f.main)
	requireFails(t, w, f.main, "git worktree add -q -b byhand .worktrees/byhand")
	requireRuns(t, w, f.main, `test "$(git worktree list | wc -l)" = 3
echo x >> f && git commit -qam next
git fsck --no-dangling`)
	gittest.Run(t, f.main, "worktree", "add", "-q", filepath.Join(f.main, ".worktrees", "later"), "-b", "later")
	requireRuns(t, w, f.main, `test "$(git worktree list | wc -l)" = 4`)
}

// The control policy, which evener's own worktree operations run under, keeps
// the registry writable and the config files of each entry read-only.
func TestBwrapControlPolicyKeepsTheRegistryWritable(t *testing.T) {
	f := newRegistryFixture(t)
	w := f.wrapper(t, f.inside)
	rp := w.Policy()
	control, err := rp.ControlPolicy(f.main)
	if err != nil {
		t.Fatal(err)
	}
	cw, err := w.WithPolicy(*control)
	if err != nil {
		t.Fatal(err)
	}
	requireRuns(t, cw, f.main, `
git worktree add -q --lock -b made .worktrees/made
git worktree unlock .worktrees/made
git worktree lock .worktrees/inside
git worktree unlock .worktrees/inside
`)
	for _, name := range []string{"config", "config.worktree"} {
		requireFails(t, cw, f.main, "echo x > "+filepath.Join(f.entry(f.beside), name))
	}
}

// A writable root the user chose inside the registry stays writable, and
// choosing the registry itself keeps all of it so.
func TestBwrapKeepsRegistryRootsTheUserChoseWritable(t *testing.T) {
	f := newRegistryFixture(t)
	commit := "echo x >> .worktrees/inside/f && git -C .worktrees/inside commit -qam next"
	requireFails(t, f.wrapper(t, f.main), f.main, commit)

	w := f.wrapper(t, f.main, f.entry(f.inside))
	requireRuns(t, w, f.main, commit)
	requireFails(t, w, f.main, "echo x > "+filepath.Join(f.entry(f.beside), "HEAD"))

	w = f.wrapper(t, f.main, f.registry())
	requireRuns(t, w, f.main, commit)
	requireFails(t, w, f.main, "echo x > "+filepath.Join(f.entry(f.beside), "config"))
}

// A policy derived for a repository inside the workspace keeps the registry of
// the repository it came from read-only, however it is reached.
func TestBwrapNestedRepositoryInheritsTheReadOnlyRegistry(t *testing.T) {
	f := newRegistryFixture(t)
	nested := filepath.Join(f.main, "nested")
	gittest.Run(t, f.main, "clone", "-q", f.main, nested)
	w, err := f.wrapper(t, f.main, f.main).ReRoot(nested)
	if err != nil {
		t.Fatal(err)
	}
	requireRuns(t, w, nested, "echo x >> f && git commit -qam next")
	requireFails(t, w, nested, "echo x > "+filepath.Join(f.entry(f.inside), "HEAD"))
	requireFails(t, w, nested, "mkdir "+filepath.Join(nested, ".git", "worktrees", "added"))
}

// TestOpenBeneathRetriesAnInterruptedOpen: an openat2 interrupted by a signal is
// retried, so the caller sees the open's real outcome.
func TestOpenBeneathRetriesAnInterruptedOpen(t *testing.T) {
	orig := openat2
	t.Cleanup(func() { openat2 = orig })
	calls := 0
	openat2 = func(int, string, *unix.OpenHow) (int, error) {
		calls++
		if calls == 1 {
			return -1, unix.EINTR
		}
		return -1, fs.ErrNotExist
	}
	if _, err := OpenBeneath(-1, "missing", unix.O_RDONLY, 0); !errors.Is(err, fs.ErrNotExist) || calls != 2 {
		t.Fatalf("OpenBeneath = %v after %d calls, want ErrNotExist after a retry", err, calls)
	}
}

// onOpen runs after once each no-symlink open has returned, with the path it
// was given.
func onOpen(t *testing.T, after func(path string)) {
	t.Helper()
	orig := openat2
	t.Cleanup(func() { openat2 = orig })
	openat2 = func(dirfd int, path string, how *unix.OpenHow) (int, error) {
		fd, err := orig(dirfd, path, how)
		after(path)
		return fd, err
	}
}

// Before each command evener opens a submodule's git dir twice, however many
// protected names it holds: once to check them and once to record what
// bubblewrap must mount.
func TestSubmoduleCostsAFixedNumberOfOpens(t *testing.T) {
	requireGit(t)
	opens := 0
	onOpen(t, func(string) { opens++ })
	measure := func(submodules ...string) int {
		w, cwd := submoduleWrapper(t, bwrapFacts(t.TempDir()), submodules...)
		cmd := exec.Command("/usr/bin/true")
		opens = 0
		if err := w.Confine(cmd, cwd); err != nil {
			t.Fatal(err)
		}
		_ = Admit(context.Background(), cmd)
		return opens
	}
	if got := measure("a", "b", "c", "d") - measure("a"); got != 3*2 {
		t.Errorf("three more submodules cost %d opens, want %d", got, 3*2)
	}
}

// A submodule whose protected name is a link, or lies behind one, refuses the
// command.
func TestConfineRefusesALinkedSubmoduleName(t *testing.T) {
	requireGit(t)
	for place, opened := range map[string]string{
		"modules":               "modules",
		"modules/second":        "second",
		"modules/second/config": "second",
	} {
		t.Run(place, func(t *testing.T) {
			w, cwd := submoduleWrapper(t, bwrapFacts(t.TempDir()), "first", "second")
			linked := false
			onOpen(t, func(path string) {
				if !linked && filepath.Base(path) == opened {
					linked = true
					replaceWithLink(t, filepath.Join(w.policy.Git.CommonDir, place))
				}
			})
			cmd := exec.Command("/usr/bin/true")
			err := w.Confine(cmd, cwd)
			_ = Admit(context.Background(), cmd)
			if !linked {
				t.Fatalf("the check opened no directory named %s", opened)
			}
			requirePolicyRefusal(t, err)
		})
	}
}

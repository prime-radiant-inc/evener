package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

// These tests drive the BWRAP argv builder and its git-surface preparation from
// any build host: bwrapFacts reports OS "linux" (Resolve keys on HostFacts.OS,
// not runtime.GOOS), and every asserted path comes from a canonicalized fixture,
// so darwin's /var → /private/var firmlink cannot make them spurious. Nothing
// here starts bubblewrap; they pin policy assembly and argv structure.

func gitSurfaceFixture(t *testing.T, kind WorkspaceKind, mode Mode) (ResolvedPolicy, string) {
	t.Helper()
	home := identifier.ResolveClean(t.TempDir())
	cwd := materializeWorkspace(t, kind)
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: mode, Network: &net}, bwrapFacts(home), cwd)
	if err != nil {
		t.Fatalf("Resolve(%v, %v): %v", kind, mode, err)
	}
	return rp, cwd
}

func mustWrapper(t *testing.T, rp ResolvedPolicy) *Wrapper {
	t.Helper()
	w, err := NewWrapper(rp, "/usr/bin/bwrap", t.TempDir())
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	return w
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// TestRestrictedBwrapOmitsMainCheckoutSubmodulePointer is a PR #8899 review
// regression: a linked worktree's common dir contains a submodule initialized in
// the main checkout, but that checkout's submodule .git pointer is outside the
// lane's grants. It must not be protected (and therefore mounted) at all.
func TestRestrictedBwrapOmitsMainCheckoutSubmodulePointer(t *testing.T) {
	requireGit(t)
	base := clean(t.TempDir())
	upstream := filepath.Join(base, "upstream")
	main := filepath.Join(base, "main")
	gittest.Run(t, base, "init", "-q", "upstream")
	gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, base, "init", "-q", "main")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, main, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, "sub")
	lane := filepath.Join(base, "lane")
	gittest.Run(t, main, "worktree", "add", "-q", lane)
	lane = clean(lane)
	main = clean(main)
	home := clean(t.TempDir())
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: &net}, bwrapFacts(home), lane)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	external := filepath.Join(main, "sub", ".git")
	if slices.Contains(rp.Git.ProtectedPaths, external) {
		t.Errorf("linked worktree protects a pointer outside its grants: %q", external)
	}
	args := buildBwrapArgv(rp, "", lane)
	if hasSeq(args, "--ro-bind", external, external) {
		t.Errorf("restricted bwrap args mount a pointer outside the session's grants: %v", args)
	}
}

// A session's resolved policy is static, so a submodule removed after resolution
// must not be pinned as an empty .git file on the next sandboxed command. Missing
// config/hook surfaces keep their existing pinning behavior.
func TestBwrapSkipsMissingSubmodulePointer(t *testing.T) {
	requireGit(t)
	base := clean(t.TempDir())
	upstream := filepath.Join(base, "upstream")
	super := filepath.Join(base, "super")
	gittest.Run(t, base, "init", "-q", "upstream")
	gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, base, "init", "-q", "super")
	gittest.Run(t, super, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, "sub")
	super = clean(super)
	home := clean(t.TempDir())
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, bwrapFacts(home), super)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	pointer := filepath.Join(super, "sub", ".git")
	mustContain(t, rp.Git.ProtectedPaths, pointer, "ProtectedPaths (submodule pointer at resolve)")
	if err := os.Remove(pointer); err != nil {
		t.Fatalf("remove submodule pointer: %v", err)
	}
	args := buildBwrapArgv(rp, "", super)
	if hasSeq(args, "--ro-bind", "/dev/null", pointer) {
		t.Errorf("missing submodule pointer must not be pinned: %v", args)
	}
	missingConfig := filepath.Join(super, ".git", "config.worktree")
	mustContain(t, rp.Git.ProtectedPaths, missingConfig, "ProtectedPaths (missing config.worktree)")
	if !hasSeq(args, "--ro-bind", "/dev/null", missingConfig) {
		t.Errorf("missing config surfaces must keep their existing pinning: %v", args)
	}
}

// A linked worktree's bwrap common-dir bind is writable, so a sibling lane's
// submodule metadata under .git/worktrees/<id>/modules must be protected too.
// The sibling checkout's own .git pointer stays outside the active checkout.
func TestLinkedWorktreeProtectsSiblingSubmoduleMetadata(t *testing.T) {
	requireGit(t)
	base := clean(t.TempDir())
	upstream := filepath.Join(base, "upstream")
	main := filepath.Join(base, "main")
	gittest.Run(t, base, "init", "-q", "upstream")
	gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, base, "init", "-q", "main")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	laneA := filepath.Join(base, "lane-a")
	laneB := filepath.Join(base, "lane-b")
	gittest.Run(t, main, "worktree", "add", "-q", laneA)
	gittest.Run(t, main, "worktree", "add", "-q", laneB)
	gittest.Run(t, laneB, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, "sub")
	laneA = clean(laneA)
	laneB = clean(laneB)
	main = clean(main)
	home := clean(t.TempDir())
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, bwrapFacts(home), laneA)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	siblingConfig := filepath.Join(main, ".git", "worktrees", "lane-b", "modules", "sub", "config")
	siblingHooks := filepath.Join(main, ".git", "worktrees", "lane-b", "modules", "sub", "hooks")
	mustContain(t, rp.Git.ProtectedPaths, siblingConfig, "ProtectedPaths (sibling submodule config)")
	mustContain(t, rp.Git.ProtectedPaths, siblingHooks, "ProtectedPaths (sibling submodule hooks)")
	args := buildBwrapArgv(rp, "", laneA)
	if !hasSeq(args, "--ro-bind", siblingConfig, siblingConfig) {
		t.Errorf("sibling submodule config must be re-bound read-only: %v", args)
	}
	if !hasSeq(args, "--ro-bind", siblingHooks, siblingHooks) {
		t.Errorf("sibling submodule hooks must be re-bound read-only: %v", args)
	}
	if slices.Contains(rp.Git.ProtectedPaths, filepath.Join(laneB, "sub", ".git")) {
		t.Errorf("sibling checkout pointer must stay outside the active checkout: %q", filepath.Join(laneB, "sub", ".git"))
	}
}

// A worktree registry that is a symlink out of the authorized write root must
// not let pinning or preparation create files at the link target.
func TestGitSurfacesRefuseSymlinkedWorktreeRegistry(t *testing.T) {
	requireGit(t)
	base := clean(t.TempDir())
	main := filepath.Join(base, "main")
	gittest.Run(t, base, "init", "-q", "main")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(outside, "lane"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(main, ".git", "worktrees")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(main, ".git", "worktrees")); err != nil {
		t.Fatal(err)
	}
	main = clean(main)
	home := clean(t.TempDir())
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, bwrapFacts(home), main)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	escaped := filepath.Join(main, ".git", "worktrees", "lane", "commondir")
	args := buildBwrapArgv(rp, "", main)
	if hasSeq(args, "--ro-bind", "/dev/null", escaped) {
		t.Errorf("missing surface behind a symlinked registry must not be pinned: %v", args)
	}
	if err := prepareGitSurfaces(rp); err != nil {
		t.Fatalf("prepareGitSurfaces: %v", err)
	}
	if pathExists(filepath.Join(outside, "lane", "commondir")) {
		t.Errorf("preparation escaped the authorized write root through the symlinked registry")
	}
}

// requireMountOrder asserts that first appears in args before second.
func requireMountOrder(t *testing.T, args []string, first, second []string, label string) {
	t.Helper()
	i, j := seqIndex(args, first...), seqIndex(args, second...)
	if i < 0 {
		t.Errorf("%s: missing %v", label, first)
	}
	if j < 0 {
		t.Errorf("%s: missing %v", label, second)
	}
	if i >= 0 && j >= 0 && i > j {
		t.Errorf("%s: %v must precede %v", label, first, second)
	}
}

// A redirect file's writable ancestor directories must be pinned as
// mountpoints before the file itself is made read-only; otherwise a sandboxed
// process can rename an ancestor out from under the read-only mount.
func TestBwrapRedirectMountsHaveStableAncestors(t *testing.T) {
	requireGit(t)
	main, laneA, _ := twoLinkedLanes(t)
	upstreamBase := clean(t.TempDir())
	upstream := filepath.Join(upstreamBase, "upstream")
	gittest.Run(t, upstreamBase, "init", "-q", "upstream")
	gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, laneA, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, "sub")
	main, laneA = clean(main), clean(laneA)
	home := clean(t.TempDir())
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, bwrapFacts(home), laneA)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	args := buildBwrapArgv(rp, "", laneA)

	// Submodule pointer: its writable parent must be a mountpoint first.
	subDir := filepath.Join(laneA, "sub")
	pointer := filepath.Join(subDir, ".git")
	requireMountOrder(t, args,
		[]string{"--bind", subDir, subDir},
		[]string{"--ro-bind", pointer, pointer},
		"submodule pointer ancestor")

	// Linked-worktree redirect files: the shared worktrees dir must be pinned.
	worktreesRoot := filepath.Dir(rp.Git.GitDir)
	for _, leaf := range []string{"commondir", "gitdir"} {
		redirect := filepath.Join(rp.Git.GitDir, leaf)
		requireMountOrder(t, args,
			[]string{"--bind", worktreesRoot, worktreesRoot},
			[]string{"--ro-bind", redirect, redirect},
			"linked worktree "+leaf+" ancestor")
	}

	// Ordinary checkout write roots keep their writable binds.
	if !hasSeq(args, "--bind", laneA, laneA) {
		t.Errorf("lane worktree write root must stay writable: %v", args)
	}
	if !hasSeq(args, "--bind", rp.Git.CommonDir, rp.Git.CommonDir) {
		t.Errorf("common dir write grant must stay writable: %v", args)
	}

	// Trusted worktree removal must not inherit ancestor pins for lane registry
	// dirs; its control policy already drops their protected paths.
	control, err := rp.ControlPolicy(main)
	if err != nil {
		t.Fatalf("ControlPolicy: %v", err)
	}
	controlArgs := buildBwrapArgv(*control, "", main)
	laneGitDir := filepath.Join(main, ".git", "worktrees", filepath.Base(laneA))
	if hasSeq(controlArgs, "--bind", laneGitDir, laneGitDir) {
		t.Errorf("control policy must not pin the lane registry dir: %v", controlArgs)
	}
	if hasSeq(controlArgs, "--ro-bind", filepath.Join(laneGitDir, "commondir"), filepath.Join(laneGitDir, "commondir")) {
		t.Errorf("control policy must leave lane registry files removable: %v", controlArgs)
	}
}

// A missing include target is still pinned when its existing ancestor is
// beneath an authorized write root. A directory that escapes the root through
// a symlink is not a missing directory and must not be pinned.
func TestBwrapPinsMissingIncludeTargetWithAbsentParent(t *testing.T) {
	requireGit(t)
	base := clean(t.TempDir())
	main := filepath.Join(base, "main")
	gittest.Run(t, base, "init", "-q", "main")
	target := filepath.Join(main, "missing", "dir", "included.cfg")
	appendFile(t, filepath.Join(main, ".git", "config"), "\n[include]\n\tpath = ../missing/dir/included.cfg\n")
	main = clean(main)
	home := clean(t.TempDir())
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, bwrapFacts(home), main)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	args := buildBwrapArgv(rp, "", main)
	if !hasSeq(args, "--ro-bind", "/dev/null", target) {
		t.Errorf("missing include target under an existing ancestor must stay pinned: %v", args)
	}

	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(main, "escape")); err != nil {
		t.Fatal(err)
	}
	escapeTarget := filepath.Join(main, "escape", "included.cfg")
	appendFile(t, filepath.Join(main, ".git", "config"), "\n[include]\n\tpath = ../escape/included.cfg\n")
	rp, err = Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, bwrapFacts(home), main)
	if err != nil {
		t.Fatalf("Resolve with symlink escape: %v", err)
	}
	args = buildBwrapArgv(rp, "", main)
	if hasSeq(args, "--ro-bind", "/dev/null", escapeTarget) {
		t.Errorf("include target behind a symlink escape must not be pinned: %v", args)
	}
}

// TestWritableBwrapOmitsRemovedSubmodulePointer is a PR #8899 review regression:
// git rm removes the submodule checkout but leaves its module git dir and
// core.worktree. Protecting the missing .git path would make bwrap materialize an
// empty file there. Initialized submodule pointers stay protected.
func TestWritableBwrapOmitsRemovedSubmodulePointer(t *testing.T) {
	requireGit(t)
	base := clean(t.TempDir())
	upstream := filepath.Join(base, "upstream")
	super := filepath.Join(base, "super")
	gittest.Run(t, base, "init", "-q", "upstream")
	gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, base, "init", "-q", "super")
	gittest.Run(t, super, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, "keep")
	gittest.Run(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, "gone")
	gittest.Run(t, super, "rm", "-q", "-f", "gone")
	super = clean(super)
	home := clean(t.TempDir())
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, bwrapFacts(home), super)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	keep := filepath.Join(super, "keep", ".git")
	gone := filepath.Join(super, "gone", ".git")
	mustContain(t, rp.Git.ProtectedPaths, keep, "ProtectedPaths (initialized submodule pointer)")
	if slices.Contains(rp.Git.ProtectedPaths, gone) {
		t.Errorf("removed submodule pointer must not be protected: %q", gone)
	}
	args := buildBwrapArgv(rp, "", super)
	if !hasSeq(args, "--ro-bind", keep, keep) {
		t.Errorf("initialized submodule pointer must stay protected: %v", args)
	}
	if hasSeq(args, "--ro-bind", "/dev/null", gone) {
		t.Errorf("removed submodule pointer must not be pinned: %v", args)
	}
	if pathExists(gone) {
		t.Errorf("removed submodule path must stay absent: %q", gone)
	}
}

// A main checkout has no commondir, and it sits under the worktree write root —
// so bubblewrap used to pin it with /dev/null and leave an EMPTY commondir behind,
// which git treats as fatal for that repo forever. Wrapper construction must
// instead create it holding ".", the self-referential common dir a git dir
// without the file already means.
func TestPrepareGitSurfacesCreatesCommondirForMainCheckout(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, MainCheckout, ModeWorkspaceWrite)
	commondir := filepath.Join(cwd, ".git", "commondir")
	if pathExists(commondir) {
		t.Fatalf("fixture precondition: a main checkout must start without %s", commondir)
	}

	mustWrapper(t, rp)

	if got := readFile(t, commondir); got != ".\n" {
		t.Errorf("pre-created commondir = %q, want %q", got, ".\n")
	}
	// The prepared surface must be pinned over ITSELF, never over /dev/null —
	// a /dev/null pin is what materialized the empty file in the first place.
	args := buildBwrapArgv(rp, t.TempDir(), cwd)
	if !hasSeq(args, "--ro-bind", commondir, commondir) {
		t.Errorf("commondir must be re-bound read-only over itself: %v", args)
	}
	if hasSeq(args, "--ro-bind", "/dev/null", commondir) {
		t.Errorf("commondir must never be pinned with a /dev/null bind: %v", args)
	}
}

// The surfaces evener does NOT prepare must be left strictly alone: preparation is
// a write into the user's real .git, so it is confined to the one surface whose
// empty residue is fatal.
func TestPrepareGitSurfacesTouchesOnlyCommondir(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, MainCheckout, ModeWorkspaceWrite)
	gitDir := filepath.Join(cwd, ".git")

	mustWrapper(t, rp)

	for _, leaf := range []string{"config.worktree", "gitdir"} {
		if pathExists(filepath.Join(gitDir, leaf)) {
			t.Errorf("%s must not be pre-created: it has no correct inert content and its empty residue is harmless", leaf)
		}
	}
	// No staging file may be left behind in the user's .git.
	entries, err := os.ReadDir(gitDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".evener-sandbox-") {
			t.Errorf("preparation left a staging file behind: %s", e.Name())
		}
	}
}

// Preparation must never modify a surface that already exists — truncating a real
// commondir (or any protected file) would be its own corruption bug.
func TestPrepareGitSurfacesNeverModifiesExistingFile(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, MainCheckout, ModeWorkspaceWrite)
	commondir := filepath.Join(cwd, ".git", "commondir")
	const sentinel = "../weird-but-not-ours\n"
	if err := os.WriteFile(commondir, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(cwd, ".git", "config")
	before := readFile(t, config)

	if err := prepareGitSurfaces(rp); err != nil {
		t.Fatalf("prepareGitSurfaces: %v", err)
	}

	if got := readFile(t, commondir); got != sentinel {
		t.Errorf("existing commondir was rewritten: got %q, want %q", got, sentinel)
	}
	if got := readFile(t, config); got != before {
		t.Errorf("existing config was rewritten: got %q, want %q", got, before)
	}
}

// Concurrent sessions starting on the same repo race to claim the same surface.
// The claim is a hardlink, so exactly one wins and the losers succeed on EEXIST —
// and the name never appears with partial content.
func TestPrepareGitSurfacesIsConcurrencySafe(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, MainCheckout, ModeWorkspaceWrite)
	commondir := filepath.Join(cwd, ".git", "commondir")

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() {
			errs[i] = prepareGitSurfaces(rp)
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent prepare %d: %v", i, err)
		}
	}
	if got := readFile(t, commondir); got != ".\n" {
		t.Errorf("after concurrent preparation commondir = %q, want %q", got, ".\n")
	}
}

// A read-only session pins nothing (no write root can reach a protected surface),
// so it must write nothing into the user's .git either.
func TestPrepareGitSurfacesSkipsReadOnlyMode(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, MainCheckout, ModeReadOnly)
	mustWrapper(t, rp)
	if pathExists(filepath.Join(cwd, ".git", "commondir")) {
		t.Error("a read-only session must not create anything in the user's .git")
	}
}

// The Seatbelt backend matches path strings and creates nothing, so it needs no
// preparation and must not write into the user's repo.
func TestPrepareGitSurfacesNotRunForSeatbelt(t *testing.T) {
	requireGit(t)
	home := identifier.ResolveClean(t.TempDir())
	cwd := materializeWorkspace(t, MainCheckout)
	net := true
	facts := HostFacts{OS: "darwin", Home: home, SandboxExecPath: "/usr/bin/sandbox-exec"}
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if rp.Backend != BackendSeatbelt {
		t.Fatalf("expected the seatbelt backend, got %v", rp.Backend)
	}
	mustWrapper(t, rp)
	if pathExists(filepath.Join(cwd, ".git", "commondir")) {
		t.Error("the seatbelt backend must not prepare (or create) git surfaces")
	}
}

// The packed-refs parity grant: a linked worktree's common dir has no writable
// parent, so it is bound writable as a whole DIRECTORY. That is what lets git
// create packed-refs.lock / packed-refs.new / logs / rr-cache there, which a
// leaf-by-leaf bind cannot express.
func TestBwrapCommonDirGrantedWritableForLinkedWorktree(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, LinkedWorktree, ModeWorkspaceWrite)
	cd := rp.Git.CommonDir
	if cd == "" || isUnderAnyRoot(cd, rp.Spawned.WriteRoots) {
		t.Fatalf("fixture precondition: a linked worktree's common dir %q must sit outside every write root", cd)
	}
	args := buildBwrapArgv(rp, t.TempDir(), cwd)
	if !hasSeq(args, "--bind", cd, cd) {
		t.Fatalf("common dir %q must be bound writable at directory level: %v", cd, args)
	}
	// The gap this closes: names git creates lazily are now reachable because
	// their PARENT is writable, not because each name was bound.
	for _, leaf := range []string{"packed-refs.lock", "packed-refs.new", "rr-cache"} {
		if pathExists(filepath.Join(cd, leaf)) {
			t.Fatalf("fixture precondition: %s must not exist yet", leaf)
		}
	}
}

func TestBwrapCommonDirNotGrantedForMainCheckout(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, MainCheckout, ModeWorkspaceWrite)
	if got := commonDirWriteGrant(rp); got != "" {
		t.Errorf("a main checkout's .git is already under the worktree write root; extra grant %q is a widening", got)
	}
	// .git may be pinned once as a mountpoint to stabilize its redirect files,
	// but a second bind would be the separate common-dir write grant.
	args := buildBwrapArgv(rp, t.TempDir(), cwd)
	binds := 0
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "--bind" && args[i+1] == rp.Git.CommonDir && args[i+2] == rp.Git.CommonDir {
			binds++
		}
	}
	if binds != 1 {
		t.Errorf("main checkout common dir must be bound once as a stabilized ancestor, not granted separately: %v", args)
	}
}

func TestBwrapCommonDirNotGrantedInReadOnlyMode(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, LinkedWorktree, ModeReadOnly)
	if got := commonDirWriteGrant(rp); got != "" {
		t.Errorf("a read-only session must never bind the common dir writable, got %q", got)
	}
	args := buildBwrapArgv(rp, t.TempDir(), cwd)
	if hasSeq(args, "--bind", rp.Git.CommonDir, rp.Git.CommonDir) {
		t.Errorf("read-only session must not bind the common dir writable: %v", args)
	}
}

// bwrapMount is one mount operation from a bwrap flag vector, with its argv index.
type bwrapMount struct {
	op     string
	target string
	at     int
}

// parseBwrapMounts extracts the mount operations from a bwrap flag vector in
// order, skipping flags that mount nothing. bwrap applies operations in argv
// order and a later mount shadows an earlier one, so the LAST operation covering
// a path decides what that path is.
func parseBwrapMounts(args []string) []bwrapMount {
	var out []bwrapMount
	for i := 0; i < len(args); {
		switch args[i] {
		case "--ro-bind", "--bind", "--dev-bind":
			if i+2 < len(args) {
				out = append(out, bwrapMount{args[i], args[i+2], i})
			}
			i += 3
		case "--tmpfs", "--remount-ro", "--dev", "--proc", "--tmp-overlay":
			if i+1 < len(args) {
				out = append(out, bwrapMount{args[i], args[i+1], i})
			}
			i += 2
		case "--overlay-src", "--chdir", "--argv0":
			i += 2
		default:
			i++
		}
	}
	return out
}

// governingMount returns the last mount operation covering path (the path itself
// or an ancestor), and false when nothing covers it.
func governingMount(mounts []bwrapMount, path string) (bwrapMount, bool) {
	var found bwrapMount
	ok := false
	for _, m := range mounts {
		if m.target == path || identifier.PathUnder(path, m.target) {
			found, ok = m, true
		}
	}
	return found, ok
}

// hostWritableMount reports whether a mount makes what it covers writable through
// to the host filesystem. A bind is writable; a tmpfs or tmp-overlay is writable
// but private (host untouched); a ro-bind, a remount-ro, and the fresh /dev and
// /proc are not host-writable.
func hostWritableMount(op string) bool { return op == "--bind" || op == "--dev-bind" }

// Every protected git surface must be write-denied in every mode and layout, and
// the proof must not rest on reading two argv entries in the right order: it
// resolves, for each protected path, which mount actually governs it after all
// binds are applied — including the new writable common-dir bind that now sits
// UNDER the protection re-binds.
//
// This is an argv-structural proof plus bwrap's documented later-mount-wins
// ordering; it is not an executed bwrap run (this backend runs only on Linux).
func TestBwrapProtectedGitSurfacesStayWriteDenied(t *testing.T) {
	requireGit(t)
	for _, kind := range []WorkspaceKind{MainCheckout, LinkedWorktree} {
		for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
			t.Run(kind.String()+"/"+mode.String(), func(t *testing.T) {
				rp, cwd := gitSurfaceFixture(t, kind, mode)
				mustWrapper(t, rp) // preparation runs exactly as it does in production
				args := buildBwrapArgv(rp, t.TempDir(), cwd)
				mounts := parseBwrapMounts(args)
				if len(rp.Git.ProtectedPaths) == 0 {
					t.Fatalf("fixture precondition: %v/%v resolved no protected paths", kind, mode)
				}
				for _, p := range rp.Git.ProtectedPaths {
					m, ok := governingMount(mounts, p)
					if !ok {
						continue // nothing mounts it: unreachable, so unwritable
					}
					if hostWritableMount(m.op) {
						t.Errorf("protected surface %q is governed by a writable %s of %q: %v", p, m.op, m.target, args)
					}
				}
			})
		}
	}
}

// The protection re-binds must be emitted AFTER the writable common-dir bind, or
// the bind would land on top and silently invert the denial.
func TestBwrapProtectedRebindsFollowCommonDirGrant(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, LinkedWorktree, ModeWorkspaceWrite)
	mustWrapper(t, rp)
	args := buildBwrapArgv(rp, t.TempDir(), cwd)
	mounts := parseBwrapMounts(args)
	cd := rp.Git.CommonDir
	grant := seqIndex(args, "--bind", cd, cd)
	if grant < 0 {
		t.Fatalf("expected a writable common-dir bind for %q: %v", cd, args)
	}
	protectedInCommon := 0
	for _, p := range rp.Git.ProtectedPaths {
		if !identifier.PathUnder(p, cd) || p == cd {
			continue
		}
		protectedInCommon++
		m, ok := governingMount(mounts, p)
		if !ok || m.target != p {
			t.Errorf("protected surface %q under the granted common dir must be re-bound in its own right: %v", p, args)
			continue
		}
		if m.at < grant {
			t.Errorf("protection for %q (idx %d) must come after the common-dir bind (idx %d): %v", p, m.at, grant, args)
		}
	}
	if protectedInCommon == 0 {
		t.Fatal("fixture precondition: the common dir must carry protected surfaces")
	}
}

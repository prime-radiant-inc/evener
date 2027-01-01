package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

// twoLinkedLanes materializes a main checkout with two linked worktrees and
// returns (main, laneA, laneB), all symlink-resolved. Skips when git is absent.
func twoLinkedLanes(t *testing.T) (string, string, string) {
	t.Helper()
	main := identifier.ResolveClean(t.TempDir())
	newRepository(t, main)
	laneA := main + "-a"
	laneB := main + "-b"
	newWorktree(t, main, laneA)
	newWorktree(t, main, laneB)
	return main, identifier.ResolveClean(laneA), identifier.ResolveClean(laneB)
}

func TestReRootToLinkedWorktree(t *testing.T) {
	_, laneA, laneB := twoLinkedLanes(t)
	facts := bwrapFacts(t.TempDir())

	net := true
	rpA, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, laneA)
	if err != nil {
		t.Fatalf("resolve at lane A: %v", err)
	}
	rpB, err := rpA.ReRoot(laneB)
	if err != nil {
		t.Fatalf("re-root to lane B: %v", err)
	}

	if rpB.Git.WorktreeRoot != laneB {
		t.Errorf("re-rooted worktree = %q, want lane B %q", rpB.Git.WorktreeRoot, laneB)
	}
	if !isUnderAnyRoot(laneB, rpB.FileTool.WriteRoots) {
		t.Errorf("re-rooted write roots must anchor at lane B %q: %v", laneB, rpB.FileTool.WriteRoots)
	}
	if isUnderAnyRoot(laneA, rpB.FileTool.WriteRoots) {
		t.Errorf("re-rooted write roots must NOT still cover lane A %q (leaked roots): %v", laneA, rpB.FileTool.WriteRoots)
	}
	// The two lanes share one main repo, so the common-.git read grant is the same
	// after re-root, but each lane's per-worktree gitdir is distinct — a re-root
	// that recomputed the gitdir yields a different GitDir, a copy would not.
	if rpB.Git.CommonDir != rpA.Git.CommonDir {
		t.Errorf("re-rooted CommonDir = %q, want shared main .git %q", rpB.Git.CommonDir, rpA.Git.CommonDir)
	}
	if rpB.Git.GitDir == rpA.Git.GitDir {
		t.Errorf("re-root did not recompute the per-worktree gitdir: both lanes report %q", rpB.Git.GitDir)
	}
	if !slices.Contains(rpB.Git.ReadGrantPaths, rpB.Git.CommonDir) {
		t.Errorf("re-rooted linked worktree must read-grant its common .git %q: %v", rpB.Git.CommonDir, rpB.Git.ReadGrantPaths)
	}
}

func TestReRootSiblingLanesDisjoint(t *testing.T) {
	_, laneA, laneB := twoLinkedLanes(t)
	facts := bwrapFacts(t.TempDir())

	net := true
	base, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, laneA)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	toA, err := base.ReRoot(laneA)
	if err != nil {
		t.Fatalf("re-root to A: %v", err)
	}
	toB, err := base.ReRoot(laneB)
	if err != nil {
		t.Fatalf("re-root to B: %v", err)
	}
	if isUnderAnyRoot(laneB, toA.FileTool.WriteRoots) {
		t.Errorf("lane A's re-rooted policy must not grant sibling lane B %q: %v", laneB, toA.FileTool.WriteRoots)
	}
	if isUnderAnyRoot(laneA, toB.FileTool.WriteRoots) {
		t.Errorf("lane B's re-rooted policy must not grant sibling lane A %q: %v", laneA, toB.FileTool.WriteRoots)
	}
}

func TestReRootRefusesUnsatisfiable(t *testing.T) {
	_, laneA, _ := twoLinkedLanes(t)
	facts := bwrapFacts(t.TempDir())

	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: &net}, facts, laneA)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}

	// A target whose .git pointer names an unrecognized shape cannot be classified,
	// so the re-root fails closed with a typed refusal rather than a guessed grant.
	bad := t.TempDir()
	if err := os.WriteFile(filepath.Join(bad, ".git"), []byte("gitdir: /nonexistent/not-a-worktree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, rerootErr := rp.ReRoot(identifier.ResolveClean(bad))
	if rerootErr == nil {
		t.Fatalf("re-root onto an unclassifiable target must refuse, got nil")
	}
	if _, ok := errors.AsType[*RefusalError](rerootErr); !ok {
		t.Fatalf("re-root refusal must be a typed *RefusalError, got %T: %v", rerootErr, rerootErr)
	}
}

func TestControlPolicyGrantsRegistry(t *testing.T) {
	facts := bwrapFacts(t.TempDir())
	main := materializeWorkspace(t, MainCheckout)
	registry := filepath.Join(main, ".git", "worktrees")
	config := filepath.Join(main, ".git", "config")
	hooks := filepath.Join(main, ".git", "hooks")

	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, main)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	ctrl, err := rp.ControlPolicy(main)
	if err != nil {
		t.Fatalf("control policy: %v", err)
	}

	if !isUnderAnyRoot(registry, ctrl.Spawned.WriteRoots) {
		t.Errorf("control policy must grant the worktree registry %q writable: %v", registry, ctrl.Spawned.WriteRoots)
	}
	if !isUnderAnyRoot(registry, ctrl.FileTool.WriteRoots) {
		t.Errorf("control policy must grant the file tools the worktree registry %q writable: %v", registry, ctrl.FileTool.WriteRoots)
	}
	// .git/config and hooks stay write-PROTECTED and must never be a write ROOT in
	// their own right (the enforcement layers re-deny them even nested under the
	// writable main-repo root; keep the resolved set honest too).
	for _, denied := range []string{config, hooks} {
		if !slices.Contains(ctrl.Git.ProtectedPaths, denied) {
			t.Errorf("control policy must keep %q write-protected: %v", denied, ctrl.Git.ProtectedPaths)
		}
		for _, wr := range slices.Concat(ctrl.FileTool.WriteRoots, ctrl.Spawned.WriteRoots) {
			if wr == denied {
				t.Errorf("control policy must NOT list %q as a write root: %v", denied, wr)
			}
		}
	}
}

// A worktree about to be added outside the main checkout is granted to commands
// and file tools at the path it had then, and never when it holds evener's state.
func TestControlPolicyGrantsAWorktreeDirectory(t *testing.T) {
	outside := identifier.ResolveClean(t.TempDir())
	facts := bwrapFacts(t.TempDir())
	facts.SessionStateDir = filepath.Join(outside, "holds", "state")
	main := materializeWorkspace(t, MainCheckout)
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, main)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}

	lane := filepath.Join(outside, "lane")
	ctrl, err := rp.ControlPolicy(main, lane)
	if err != nil {
		t.Fatalf("control policy: %v", err)
	}
	if !slices.Contains(ctrl.Spawned.WriteRoots, lane) || !slices.Contains(ctrl.FileTool.WriteRoots, lane) {
		t.Errorf("the worktree is not granted: spawned %v, file tools %v", ctrl.Spawned.WriteRoots, ctrl.FileTool.WriteRoots)
	}
	if at, recorded := ctrl.FileToolRootAt(lane); !recorded || at != lane {
		t.Errorf("the granted worktree is recorded at %q (%v), want %q", at, recorded, lane)
	}

	_, err = rp.ControlPolicy(main, filepath.Join(outside, "holds"))
	if _, refused := errors.AsType[*RefusalError](err); !refused {
		t.Errorf("granting a directory that holds evener's state: %v, want a refusal", err)
	}
}

// A read-only session's control env must stay read-only: ControlPolicy must not
// widen it to write the main repo or the registry (read-only cannot create a
// worktree).
func TestControlPolicyReadOnlyNotWidened(t *testing.T) {
	outside := t.TempDir()
	facts := bwrapFacts(t.TempDir())
	main := materializeWorkspace(t, MainCheckout)

	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeReadOnly, Network: &net}, facts, main)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	ctrl, err := rp.ControlPolicy(main, outside)
	if err != nil {
		t.Fatalf("control policy: %v", err)
	}
	if len(ctrl.FileTool.WriteRoots) != 0 || len(ctrl.Spawned.WriteRoots) != 0 {
		t.Errorf("read-only control policy must grant no writes, got file=%v spawned=%v", ctrl.FileTool.WriteRoots, ctrl.Spawned.WriteRoots)
	}
	for _, wr := range slices.Concat(ctrl.FileTool.WriteRoots, ctrl.Spawned.WriteRoots) {
		if wr == outside {
			t.Errorf("a read-only control policy must not grant a worktree directory: %v", wr)
		}
	}
}

func TestReRootOffIsNil(t *testing.T) {
	// A nil resolved policy (the env carries none — off) re-roots to nil, no error.
	var nilPol *ResolvedPolicy
	got, err := nilPol.ReRoot("/anywhere")
	if err != nil || got != nil {
		t.Errorf("nil policy re-root = (%v, %v), want (nil, nil)", got, err)
	}

	// An off policy produced by Resolve re-roots to an equivalent off policy.
	off, err := Resolve(SandboxPolicy{Mode: ModeOff}, HostFacts{OS: "linux", Home: "/fixture-home/x"}, "/work")
	if err != nil {
		t.Fatalf("resolve off: %v", err)
	}
	rerooted, err := off.ReRoot("/other")
	if err != nil {
		t.Fatalf("re-root off: %v", err)
	}
	if rerooted == nil || rerooted.Enforced() {
		t.Errorf("re-rooted off policy must stay a non-enforced off policy, got %+v", rerooted)
	}
}

type fuzzReRootFixture struct {
	root      string
	main      string
	laneA     string
	laneB     string
	malformed string
}

// newFuzzReRootFixture materializes only the filesystem shapes ClassifyWorkspace
// consumes. It intentionally does not use git: the fuzzer needs a deterministic
// linked-worktree layout, not a real repository or subprocess.
func newFuzzReRootFixture(t testing.TB) fuzzReRootFixture {
	t.Helper()
	root := identifier.ResolveClean(t.TempDir())
	fixture := fuzzReRootFixture{
		root:      root,
		main:      filepath.Join(root, "main"),
		laneA:     filepath.Join(root, "lane-a"),
		laneB:     filepath.Join(root, "lane-b"),
		malformed: filepath.Join(root, "malformed"),
	}
	commonDir := filepath.Join(fixture.main, ".git")
	for _, dir := range []string{
		commonDir,
		filepath.Join(commonDir, "objects"),
		filepath.Join(commonDir, "refs"),
		filepath.Join(commonDir, "worktrees", "lane-a"),
		filepath.Join(commonDir, "worktrees", "lane-b"),
		fixture.laneA,
		fixture.laneB,
		fixture.malformed,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir fixture %q: %v", dir, err)
		}
	}
	for _, lane := range []struct {
		name string
		path string
	}{
		{name: "lane-a", path: fixture.laneA},
		{name: "lane-b", path: fixture.laneB},
	} {
		gitDir := filepath.Join(commonDir, "worktrees", lane.name)
		if err := os.WriteFile(filepath.Join(lane.path, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644); err != nil {
			t.Fatalf("write linked-worktree pointer for %q: %v", lane.path, err)
		}
		// The entry points back at its worktree, as git writes it.
		if err := os.WriteFile(filepath.Join(gitDir, "gitdir"), []byte(filepath.Join(lane.path, ".git")+"\n"), 0o644); err != nil {
			t.Fatalf("write linked-worktree back-pointer for %q: %v", lane.path, err)
		}
	}
	if err := os.WriteFile(filepath.Join(commonDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fixture.malformed, ".git"), []byte("gitdir: "+filepath.Join(root, "not-a-git-layout")+"\n"), 0o644); err != nil {
		t.Fatalf("write malformed-worktree pointer: %v", err)
	}
	return fixture
}

// cwd maps arbitrary fuzz bytes to a path whose entire ancestry is inside this
// test-owned fixture. ClassifyWorkspace may walk parents while it looks for .git,
// so passing raw fuzz paths here would otherwise inspect the developer's host.
func (fixture fuzzReRootFixture) cwd(raw string) (cwd, worktree string, malformed bool) {
	bases := []struct {
		cwd       string
		worktree  string
		malformed bool
	}{
		{cwd: fixture.laneA, worktree: fixture.laneA},
		{cwd: fixture.laneB, worktree: fixture.laneB},
		{cwd: fixture.main, worktree: fixture.main},
		{cwd: fixture.malformed, malformed: true},
	}
	index := 0
	if len(raw) > 0 {
		index = int(raw[0]) % len(bases)
	}
	chosen := bases[index]
	if len(raw)%2 == 0 {
		return chosen.cwd, chosen.worktree, chosen.malformed
	}
	digest := sha256.Sum256([]byte(raw))
	return filepath.Join(chosen.cwd, "fuzz", hex.EncodeToString(digest[:8])), chosen.worktree, chosen.malformed
}

// FuzzReRoot drives ReRoot with arbitrary target selection against a structural,
// temp-root Git fixture. It never launches git or inspects ambient paths. It must
// never panic, never widen a grant onto a masked/pseudo-fs path, and every refusal
// must be typed.
func FuzzReRoot(f *testing.F) {
	fixture := newFuzzReRootFixture(f)
	home := filepath.Join(fixture.root, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		f.Fatalf("mkdir fake home: %v", err)
	}
	facts := bwrapFacts(home)

	net := true
	base, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, fixture.laneA)
	if err != nil {
		f.Fatalf("seed resolve: %v", err)
	}

	f.Add("lane-a")
	f.Add("lane-b")
	f.Add("main")
	f.Add("malformed")
	f.Add("")
	f.Add("../../ambient/path")

	f.Fuzz(func(t *testing.T, raw string) {
		cwd, wantWorktree, wantRefusal := fixture.cwd(raw)
		rerooted, err := base.ReRoot(cwd)
		if err != nil {
			if _, ok := errors.AsType[*RefusalError](err); !ok {
				t.Fatalf("re-root error must be a typed *RefusalError, got %T: %v", err, err)
			}
			if !wantRefusal {
				t.Fatalf("ReRoot(%q) unexpectedly refused a valid structural workspace: %v", cwd, err)
			}
			return
		}
		if wantRefusal {
			t.Fatalf("ReRoot(%q) accepted a deliberately malformed Git pointer", cwd)
		}
		if rerooted == nil {
			t.Fatal("ReRoot returned nil policy for an enforced source policy")
		}
		if rerooted.Git.WorktreeRoot != wantWorktree {
			t.Fatalf("ReRoot(%q).Git.WorktreeRoot = %q, want %q", cwd, rerooted.Git.WorktreeRoot, wantWorktree)
		}
		roots := slices.Concat(
			rerooted.FileTool.ReadRoots, rerooted.FileTool.WriteRoots,
			rerooted.Spawned.ReadRoots, rerooted.Spawned.WriteRoots,
		)
		for _, r := range roots {
			if rerooted.Masks(r) {
				t.Fatalf("re-rooted grant %q lands at/under masked path %q", r, rerooted.MaskedPaths)
			}
		}
		// Recompute-not-copy: the file-tool write roots (worktree-only for the seed
		// mode) must all fall within the RE-ROOTED worktree. A ReRoot that copied the
		// source policy would keep granting lane A after targeting lane B or main.
		for _, r := range rerooted.FileTool.WriteRoots {
			if r != rerooted.Git.WorktreeRoot && !identifier.PathUnder(r, rerooted.Git.WorktreeRoot) {
				t.Fatalf("re-rooted FileTool write root %q escapes the re-rooted worktree %q (copy bug?)", r, rerooted.Git.WorktreeRoot)
			}
		}
		if wantWorktree != fixture.laneA && isUnderAnyRoot(fixture.laneA, rerooted.FileTool.WriteRoots) {
			t.Fatalf("ReRoot(%q) retained source lane A write grant: %v", cwd, rerooted.FileTool.WriteRoots)
		}
	})
}

// TestResolvedPolicyRetainsItsRequestAndHost: a resolved policy reports the
// request and probed host binary it came from, matching its backend, so a
// wrapper can be rebuilt from it alone.
func TestResolvedPolicyRetainsItsRequestAndHost(t *testing.T) {
	t.Parallel()
	dir := clean(t.TempDir())
	for _, tc := range []struct {
		name string
		mode Mode
		host HostFacts
		want string
	}{
		{"bwrap", ModeWorkspaceWrite, bwrapHost(), bwrapHost().BwrapPath},
		{"seatbelt", ModeRestricted, darwinSeatbeltHost(), darwinSeatbeltHost().SandboxExecPath},
		{"off", ModeOff, bwrapHost(), ""},
	} {
		rp := mustResolve(t, SandboxPolicy{Mode: tc.mode, Network: new(true)}, tc.host, dir)
		if rp.Inputs().Mode != tc.mode {
			t.Errorf("%s: Inputs().Mode = %v, want %v", tc.name, rp.Inputs().Mode, tc.mode)
		}
		if got := rp.HostBinaryPath(); got != tc.want {
			t.Errorf("%s: HostBinaryPath() = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := mustResolve(t, SandboxPolicy{Mode: ModeReadOnly, Network: new(true)}, bwrapHost(), dir).HostBwrapPath(); got != bwrapHost().BwrapPath {
		t.Errorf("HostBwrapPath() = %q, want %q", got, bwrapHost().BwrapPath)
	}
}

// TestHandBuiltEnforcedPolicyRefusesToMove: an enforced policy that did not come
// from Resolve has no request to re-resolve, so re-rooting it, deriving its
// control variant, or re-rooting a wrapper around it all fail closed rather than
// carry the source roots over.
func TestHandBuiltEnforcedPolicyRefusesToMove(t *testing.T) {
	t.Parallel()
	handBuilt := &ResolvedPolicy{Mode: ModeRestricted}
	if _, err := handBuilt.ReRoot("/lane"); err == nil {
		t.Error("ReRoot accepted a policy with no retained request")
	}
	if _, err := handBuilt.ControlPolicy("/main"); err == nil {
		t.Error("ControlPolicy accepted a policy with no retained request")
	}
	wrapper, err := NewWrapper(ResolvedPolicy{Mode: ModeRestricted, Backend: BackendBwrap}, "/usr/bin/bwrap", SessionDirs{Scratch: "/tmp/s"})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	if _, err := wrapper.ReRoot("/lane"); err == nil {
		t.Error("Wrapper.ReRoot accepted a policy with no retained request")
	}
}

// TestControlPolicyWithoutWritesToWiden: nothing is derived for no policy, off
// stays unenforced, and a non-git workspace has no registry to grant.
func TestControlPolicyWithoutWritesToWiden(t *testing.T) {
	t.Parallel()
	var none *ResolvedPolicy
	if got, err := none.ControlPolicy("/main"); err != nil || got != nil {
		t.Errorf("nil ControlPolicy = (%v, %v), want (nil, nil)", got, err)
	}
	dir := clean(t.TempDir())
	off := mustResolve(t, SandboxPolicy{Mode: ModeOff}, bwrapHost(), dir)
	if got, err := off.ControlPolicy(dir); err != nil || got == nil || got.Enforced() {
		t.Errorf("off ControlPolicy = (%+v, %v), want an unenforced policy", got, err)
	}
	plain := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, bwrapHost(), dir)
	got, err := plain.ControlPolicy(dir)
	if err != nil || got == nil {
		t.Fatalf("non-git ControlPolicy = (%v, %v)", got, err)
	}
	if got.Git.CommonDir != "" {
		t.Errorf("non-git ControlPolicy CommonDir = %q, want none", got.Git.CommonDir)
	}
}

// TestReRootAndControlPolicyRefuseAnUnclassifiableTarget: the refusal a target
// that cannot be classified produces reaches every re-rooting entry point, typed.
func TestReRootAndControlPolicyRefuseAnUnclassifiableTarget(t *testing.T) {
	t.Parallel()
	dir := clean(t.TempDir())
	rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, bwrapHost(), dir)
	wrapper, err := NewWrapper(rp, rp.HostBinaryPath(), SessionDirs{Scratch: "/tmp/s"})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	bad := filepath.Join(dir, "bad")
	if err := os.Mkdir(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, ".git"), []byte("gitdir: /nonexistent/not-a-worktree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, controlErr := rp.ControlPolicy(bad)
	_, wrapperErr := wrapper.ReRoot(bad)
	for name, err := range map[string]error{"ControlPolicy": controlErr, "Wrapper.ReRoot": wrapperErr} {
		if _, ok := errors.AsType[*RefusalError](err); !ok {
			t.Errorf("%s onto an unclassifiable target = %v, want a *RefusalError", name, err)
		}
	}
}

// TestWrapperReRootAndWithPolicyKeepBinaryAndSessionDirs: a re-rooted or
// re-policied wrapper confines to the new policy but keeps the probed binary and
// the session's scratch and temp directories; a nil wrapper stays nil; a
// non-enforcing policy is refused.
func TestWrapperReRootAndWithPolicyKeepBinaryAndSessionDirs(t *testing.T) {
	t.Parallel()
	laneA := clean(t.TempDir())
	laneB := filepath.Join(laneA, "lane")
	if err := os.Mkdir(laneB, 0o755); err != nil {
		t.Fatal(err)
	}
	rp := mustResolve(t, SandboxPolicy{Mode: ModeWorkspaceWrite, Network: new(true)}, bwrapHost(), laneA)
	scratch, tmp := canonicalTempDir(t), canonicalTempDir(t)
	wrapper, err := NewWrapper(rp, rp.HostBinaryPath(), SessionDirs{Scratch: scratch, Tmp: tmp})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}

	rerooted, err := wrapper.ReRoot(laneB)
	if err != nil || rerooted == nil {
		t.Fatalf("Wrapper.ReRoot = (%v, %v)", rerooted, err)
	}
	if rerooted.Policy().Git.WorktreeRoot != laneB || rerooted.ScratchDir() != scratch || rerooted.TmpDir() != tmp {
		t.Errorf("re-rooted wrapper = root %q scratch %q temp %q, want %q %q %q", rerooted.Policy().Git.WorktreeRoot, rerooted.ScratchDir(), rerooted.TmpDir(), laneB, scratch, tmp)
	}
	if argv := rerooted.Wrap([]string{"/bin/true"}, laneB); argv[0] != rp.HostBinaryPath() {
		t.Errorf("re-rooted wrapper launches %q, want %q", argv[0], rp.HostBinaryPath())
	}

	swapped, err := wrapper.WithPolicy(rp)
	if err != nil || swapped == nil || swapped.ScratchDir() != scratch || swapped.TmpDir() != tmp {
		t.Fatalf("Wrapper.WithPolicy = (%v, %v)", swapped, err)
	}
	if _, err := wrapper.WithPolicy(ResolvedPolicy{Backend: BackendNone}); err == nil {
		t.Error("Wrapper.WithPolicy accepted a non-enforcing policy")
	}

	var none *Wrapper
	if got, err := none.ReRoot(laneB); err != nil || got != nil {
		t.Errorf("nil Wrapper.ReRoot = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := none.WithPolicy(rp); err != nil || got != nil {
		t.Errorf("nil Wrapper.WithPolicy = (%v, %v), want (nil, nil)", got, err)
	}
}

// A Go toolchain kept inside the session's own worktree is admitted with that
// worktree. A policy re-rooted elsewhere must not carry it as a root of its
// own: it would sit in a tree the source session can write, so a task there
// could replace it with a link and have the re-rooted sandbox read wherever
// the link leads.
func TestReRootLeavesAToolchainInsideTheSourceWorktreeBehind(t *testing.T) {
	main, laneA, laneB := twoLinkedLanes(t)
	facts := bwrapFacts(t.TempDir())
	isGranted := func(rp *ResolvedPolicy, dir string) bool {
		return slices.ContainsFunc(rp.Spawned.ReadRoots, func(root string) bool { return sameFile(root, dir) })
	}

	inside := filepath.Join(laneA, "vendor", "go")
	if err := os.MkdirAll(filepath.Join(inside, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	facts.GoRoot = inside
	source, err := Resolve(SandboxPolicy{Mode: ModeRestricted}, facts, laneA)
	if err != nil {
		t.Fatalf("resolve at the source worktree: %v", err)
	}
	for _, target := range []string{laneB, main} {
		moved, err := source.ReRoot(target)
		if err != nil {
			t.Fatalf("re-root to %s: %v", target, err)
		}
		if isGranted(moved, inside) {
			t.Errorf("a toolchain inside the source worktree became a read root when re-rooted to %s: %v", target, moved.Spawned.ReadRoots)
		}
		control, err := source.ControlPolicy(target)
		if err != nil {
			t.Fatalf("control policy at %s: %v", target, err)
		}
		if isGranted(control, inside) {
			t.Errorf("a toolchain inside the source worktree became a read root of the control policy at %s: %v", target, control.Spawned.ReadRoots)
		}
	}

	// A toolchain outside every worktree is admitted wherever the policy is
	// rooted.
	outside := filepath.Join(facts.Home, "sdk", "go")
	if err := os.MkdirAll(filepath.Join(outside, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	facts.GoRoot = outside
	source, err = Resolve(SandboxPolicy{Mode: ModeRestricted}, facts, laneA)
	if err != nil {
		t.Fatalf("resolve at the source worktree: %v", err)
	}
	moved, err := source.ReRoot(laneB)
	if err != nil {
		t.Fatalf("re-root to the sibling worktree: %v", err)
	}
	if !isGranted(moved, outside) {
		t.Errorf("a toolchain outside the source worktree was not granted when re-rooted: %v", moved.Spawned.ReadRoots)
	}
}

func acceptFixturePolicy(t *testing.T, mode Mode, cwd string) ResolvedPolicy {
	t.Helper()
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: mode, Network: &net}, bwrapFacts(clean(t.TempDir())), cwd)
	if err != nil {
		t.Fatalf("Resolve(%s): %v", cwd, err)
	}
	return rp
}

func requirePolicyRefusal(t *testing.T, err error) {
	t.Helper()
	if _, ok := errors.AsType[*RefusalError](err); !ok {
		t.Fatalf("policy was not refused: %v", err)
	}
}

// A re-root into another repository's worktree, outside the workspace, is
// refused.
func TestReRootRefusesADerivedPolicyInAnotherRepository(t *testing.T) {
	requireGit(t)
	root := acceptFixturePolicy(t, ModeWorkspaceWrite, materializeWorkspace(t, MainCheckout))
	other := materializeWorkspace(t, LinkedWorktree)
	_, err := root.ReRoot(other)
	requirePolicyRefusal(t, err)
	_, err = root.ControlPolicy(classify(t, other).CommonDir)
	requirePolicyRefusal(t, err)
}

// A worktree of the root session's own repository is accepted, from the main
// checkout and from a sibling worktree.
func TestReRootAcceptsAWorktreeOfTheRootRepository(t *testing.T) {
	requireGit(t)
	main := materializeWorkspace(t, MainCheckout)
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	laneA, laneB := main+"-a", main+"-b"
	gittest.Run(t, main, "worktree", "add", "-q", laneA)
	gittest.Run(t, main, "worktree", "add", "-q", laneB)
	root := acceptFixturePolicy(t, ModeWorkspaceWrite, main)
	child, err := root.ReRoot(laneA)
	if err != nil {
		t.Fatalf("re-root to the root repository's worktree: %v", err)
	}
	if _, err := child.ReRoot(laneB); err != nil {
		t.Fatalf("re-root between worktrees of the root repository: %v", err)
	}
	if _, err := child.ControlPolicy(main); err != nil {
		t.Fatalf("control policy of the root repository: %v", err)
	}
}

// A repository made inside the workspace is accepted, but its worktree outside
// the workspace is not.
func TestReRootStaysInTheWorkspaceFromANestedRepository(t *testing.T) {
	requireGit(t)
	workspace := clean(t.TempDir())
	nested := filepath.Join(workspace, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, nested, "init", "-q")
	gittest.Run(t, nested, "commit", "-q", "--allow-empty", "-m", "init")
	outsideLane := filepath.Join(clean(t.TempDir()), "lane")
	gittest.Run(t, nested, "worktree", "add", "-q", outsideLane)

	root := acceptFixturePolicy(t, ModeWorkspaceWrite, workspace)
	inNested, err := root.ReRoot(nested)
	if err != nil {
		t.Fatalf("re-root to a repository inside the workspace: %v", err)
	}
	_, err = inNested.ReRoot(outsideLane)
	requirePolicyRefusal(t, err)
}

// A restricted policy grants no read of a repository that the workspace's .git
// pointer does not belong to.
func TestReRootGrantsNothingForAPointerToAnotherRepository(t *testing.T) {
	requireGit(t)
	workspace := clean(t.TempDir())
	root := acceptFixturePolicy(t, ModeRestricted, workspace)
	other := materializeWorkspace(t, LinkedWorktree)
	otherLayout := classify(t, other)
	writePointer(t, workspace, otherLayout.GitDir)

	child, err := root.ReRoot(workspace)
	if err != nil {
		return // a refusal grants nothing either
	}
	if slices.ContainsFunc(child.Spawned.ReadRoots, func(r string) bool { return r == otherLayout.CommonDir }) ||
		grantsOutsideWorktree(child.Git) {
		t.Fatalf("the policy grants another repository: %+v", child.Spawned)
	}
}

// A control policy whose outside git dir was refused grants the file tools no
// registry outside the workspace.
func TestControlPolicyGrantsNoRegistryForARefusedGitDir(t *testing.T) {
	requireGit(t)
	_, otherSub := submoduleAt(t, "m")
	otherGitDir := classify(t, otherSub).GitDir
	work := clean(t.TempDir())
	nested := filepath.Join(work, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	root := acceptFixturePolicy(t, ModeWorkspaceWrite, work)
	writePointer(t, nested, otherGitDir)
	ctrl, err := root.ControlPolicy(nested)
	if err != nil {
		return // a refusal grants nothing either
	}
	for _, w := range ctrl.FileTool.WriteRoots {
		if !identifier.PathUnder(w, work) && identifier.PathUnder(w, filepath.Dir(otherGitDir)) {
			t.Fatalf("the refused repository's registry %s is writable for the file tools", w)
		}
	}
}

// A derived policy refuses a read root that is no longer where its parent
// recorded it.
func TestReRootRefusesAReadRootThatMoved(t *testing.T) {
	base := clean(t.TempDir())
	home, work := filepath.Join(base, "home"), filepath.Join(base, "work")
	for _, d := range []string{home, work, filepath.Join(work, "lane")} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	config, other := filepath.Join(work, "gitconfig"), filepath.Join(base, "other")
	for _, f := range []string{config, other} {
		if err := os.WriteFile(f, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	global := filepath.Join(home, ".gitconfig")
	if err := os.Symlink(config, global); err != nil {
		t.Fatal(err)
	}
	facts := bwrapFacts(home)
	facts.GitGlobalConfigPaths = []string{global}
	net := true
	root, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: &net}, facts, work)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, config); err != nil {
		t.Fatal(err)
	}
	_, err = root.ReRoot(filepath.Join(work, "lane"))
	requirePolicyRefusal(t, err)
}

// An extra root missing when the policy was built and created since as a link
// refuses a derived policy.
func TestReRootRefusesAnExtraRootCreatedAsALink(t *testing.T) {
	base := clean(t.TempDir())
	work, outside := filepath.Join(base, "work"), filepath.Join(base, "outside")
	for _, d := range []string{work, outside, filepath.Join(work, "lane")} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	extra := filepath.Join(work, "out")
	net := true
	root, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net, ExtraWritableRoots: []string{extra}}, bwrapFacts(clean(t.TempDir())), work)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, extra); err != nil {
		t.Fatal(err)
	}
	_, err = root.ReRoot(filepath.Join(work, "lane"))
	requirePolicyRefusal(t, err)
}

// In restricted mode an extra root configured through a link is bound at its
// canonical path and reachable under its configured spelling through that link.
func TestBwrapRestrictedLinksAnExtraRootsConfiguredSpelling(t *testing.T) {
	base := clean(t.TempDir())
	ws, data, link := filepath.Join(base, "ws"), filepath.Join(base, "data"), filepath.Join(base, "datalink")
	for _, d := range []string{ws, data} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(data, link); err != nil {
		t.Fatal(err)
	}
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeRestricted, Network: &net, ExtraWritableRoots: []string{link}}, bwrapFacts(clean(t.TempDir())), ws)
	if err != nil {
		t.Fatal(err)
	}
	argv := buildBwrapArgv(rp, SessionDirs{}, ws)
	if !hasSeq(argv, "--bind", data, data) || !hasSeq(argv, "--symlink", data, link) {
		t.Fatalf("the extra root is not bound at %s and linked from %s: %v", data, link, argv)
	}
}

// A re-root to a directory that does not exist yet is judged by where creating
// it would land, so a link in the workspace does not make it part of it.
func TestReRootRefusesAMissingDirectoryBehindALinkOutOfTheWorkspace(t *testing.T) {
	workspace, outside := clean(t.TempDir()), clean(t.TempDir())
	root := acceptFixturePolicy(t, ModeWorkspaceWrite, workspace)
	symlink(t, outside, filepath.Join(workspace, "link"))
	symlink(t, filepath.Join(outside, "missing"), filepath.Join(workspace, "dangling"))
	for _, link := range []string{"link", "dangling"} {
		_, err := root.ReRoot(filepath.Join(workspace, link, "lane"))
		requirePolicyRefusal(t, err)
	}
}

// A path typed in another letter case names the same worktree where the volume
// makes both spellings one directory, and another directory where it does not.
func TestAnotherLetterCaseIsTheSameWorktreeOnlyOnAVolumeThatSaysSo(t *testing.T) {
	requireGit(t)
	base := clean(t.TempDir())
	at := func(rel string) string { return filepath.Join(base, filepath.FromSlash(rel)) }
	gittest.Run(t, base, "init", "-q", "Main")
	gittest.Run(t, at("Main"), "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, at("Main"), "worktree", "add", "-q", at("Lane"))
	gittest.Run(t, base, "clone", "-q", "Main", "Source")
	gittest.Run(t, at("Main"), "-c", "protocol.file.allow=always", "submodule", "--quiet", "add", at("Source"), "Sub")
	if err := os.MkdirAll(at("Plain/Inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(at("lane"))
	oneDirectory := err == nil
	if !oneDirectory {
		for _, rel := range []string{"lane", "Main/sub", "plain/Inner"} {
			if err := os.MkdirAll(at(rel), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		writePointer(t, at("lane"), at("Main/.git/worktrees/Lane"))
		writePointer(t, at("Main/sub"), at("Main/.git/modules/Sub"))
	}
	for _, rel := range []string{"lane", "Main/sub"} {
		if granted := !classify(t, at(rel)).OutsideRefused; granted != oneDirectory {
			t.Errorf("%s: git dir granted = %v, want %v", rel, granted, oneDirectory)
		}
	}
	for _, c := range []struct{ from, to string }{{"Main", "lane"}, {"Main", "Main/sub"}, {"Plain", "plain/Inner"}} {
		session := acceptFixturePolicy(t, ModeWorkspaceWrite, at(c.from))
		_, err := session.ReRoot(at(c.to))
		// A folder inside the workspace that is granted nothing outside
		// itself is accepted as such.
		if want := oneDirectory || c.to == "Main/sub"; (err == nil) != want {
			t.Errorf("%s to %s: accepted = %v, want %v (%v)", c.from, c.to, err == nil, want, err)
		}
	}
}

// TestParseGitCeilingDirs keeps only absolute, resolved entries and ignores
// relative ones, as git does (#3724).
func TestParseGitCeilingDirs(t *testing.T) {
	abs := t.TempDir()
	got := parseGitCeilingDirs("relative" + string(os.PathListSeparator) + abs + string(os.PathListSeparator))
	if want := []string{identifier.ResolveClean(abs)}; !slices.Equal(got, want) {
		t.Fatalf("parseGitCeilingDirs = %v, want %v", got, want)
	}
	if got := parseGitCeilingDirs(""); got != nil {
		t.Fatalf("parseGitCeilingDirs(\"\") = %v, want nil", got)
	}
}

// TestEnvironLookup pins the one env-slicing helper both lookup contracts
// compose from: the last assignment wins in either mode, npm's mode matches its
// lowercased configuration keys case-insensitively, and the exact mode
// distinguishes an explicitly empty value from an unset name.
func TestEnvironLookup(t *testing.T) {
	t.Parallel()
	environ := []string{"PATH=/bin", "npm_config_cache=/one", "NPM_CONFIG_CACHE=/two", "GIT=", "malformed", "path=/last"}
	for _, tc := range []struct {
		name string
		fold bool
		key  string
		want string
		set  bool
	}{
		{name: "fold matches the npm spelling, last assignment wins", fold: true, key: "NPM_CONFIG_CACHE", want: "/two", set: true},
		{name: "fold matches either case, last assignment wins", fold: true, key: "Path", want: "/last", set: true},
		{name: "fold finds a key stored only in another case", fold: true, key: "git", want: "", set: true},
		{name: "exact does not match another case", fold: false, key: "PATH", want: "/bin", set: true},
		{name: "exact finds no other-case key", fold: false, key: "git", want: "", set: false},
		{name: "explicitly empty is set", fold: false, key: "GIT", want: "", set: true},
		{name: "absent name is unset", fold: false, key: "HOME", want: "", set: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, set := environLookup(environ, tc.key, tc.fold)
			if got != tc.want || set != tc.set {
				t.Errorf("environLookup(_, %q, fold=%v) = (%q, %v), want (%q, %v)", tc.key, tc.fold, got, set, tc.want, tc.set)
			}
		})
	}
}

// The capability probe must exercise the exact version-gated flags Wrap emits,
// so an older bwrap that lacks --argv0 / --new-session (Ubuntu 22.04 = 0.6.1,
// Debian 12 = 0.8.0) fails the probe and is reported not-capable — rather than
// probing "capable" and then failing every real spawn with "unknown option
// --argv0" per the fail-closed floor.
func TestBwrapProbeExercisesWrapFlags(t *testing.T) {
	t.Parallel()
	args := bwrapProbeArgs("/usr/bin/bwrap")
	for _, want := range []string{"--argv0", "--new-session", "--unshare-user", "--unshare-pid", "--proc", "--dev"} {
		if !slices.Contains(args, want) {
			t.Errorf("probe argv must exercise %q (Wrap emits it), got %v", want, args)
		}
	}
}

// The per-root overlay probe runs the same namespaced base as the capability
// probe, plus the exact overlay flag pair buildBwrapArgv emits for the root, so
// its verdict is whether that root can be an unprivileged overlay lower (#4220).
func TestBwrapOverlayProbeArgsUseTheEmittedOverlayFlags(t *testing.T) {
	t.Parallel()
	home := overlayFixtureDir(t)
	cache := filepath.Join(home, "cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	emitted := buildBwrapArgv(ResolvedPolicy{
		Mode: ModeWorkspaceWrite, Backend: BackendBwrap, CacheStrategy: CacheOverlay,
		CacheRoots: []string{cache}, Spawned: AccessScope{Read: ReadAnywhere},
		resolveHost: HostFacts{OS: "linux", Home: home},
	}, SessionDirs{},

		"/work")

	i := slices.Index(emitted, "--overlay-src")
	if i < 0 || i+4 > len(emitted) {
		t.Fatalf("buildBwrapArgv emitted no overlay for %q: %v", cache, emitted)
	}
	want := emitted[i : i+4]

	args := bwrapOverlayProbeArgs("/usr/bin/bwrap", cache)
	for _, want := range []string{"--unshare-user", "--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev"} {
		if !slices.Contains(args, want) {
			t.Errorf("overlay probe argv must keep the base flag %q, got %v", want, args)
		}
	}
	j := slices.Index(args, "--overlay-src")
	if j < 0 || !slices.Equal(args[j:j+4], want) {
		t.Errorf("overlay probe argv must emit the pair buildBwrapArgv does %v, got %v", want, args)
	}
}

// The probe reports a root the trivial overlay mount cannot be made on as
// un-overlayable, and a root it can as fine (#4220).
func TestBwrapOverlayLowerWorksReportsTheProbeResult(t *testing.T) {
	t.Parallel()
	if bwrapOverlayLowerWorks(overlayProbeSystem{runErr: errors.New("EINVAL")}, "/usr/bin/bwrap", "/cache/root") {
		t.Error("a failing trivial overlay mount must report the root un-overlayable")
	}
	if !bwrapOverlayLowerWorks(overlayProbeSystem{}, "/usr/bin/bwrap", "/cache/root") {
		t.Error("a succeeding trivial overlay mount must report the root overlaid")
	}
}

// scriptedOverlaySystem answers every command with the error its hook returns,
// so a test can change what the host can overlay between probes.
type scriptedOverlaySystem struct {
	stubProbeSystem
	runErr func() error
}

func (s scriptedOverlaySystem) run(context.Context, string, ...string) error { return s.runErr() }

// A cache root can be retargeted under a session (a symlinked parent moved onto
// another filesystem), so a remembered verdict is keyed by the root's resolved
// location: a retarget is a new key and is probed again. A stale "fine" would
// put the bad overlay back in the argv and abort every spawn (#4220).
func TestOverlayLowerProbeReJudgesARetargetedRoot(t *testing.T) {
	t.Parallel()
	dir := overlayFixtureDir(t)
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	for _, d := range []string{first, second} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(first, link); err != nil {
		t.Fatal(err)
	}
	unoverlayable := false
	probe := memoizedOverlayLower(scriptedOverlaySystem{runErr: func() error {
		if unoverlayable {
			return errors.New("EINVAL")
		}
		return nil
	}}, "/usr/bin/bwrap")
	if !probe(link) {
		t.Fatal("a symlinked root on a filesystem the overlay takes must probe fine")
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(second, link); err != nil {
		t.Fatal(err)
	}
	unoverlayable = true
	if probe(link) {
		t.Error("a root retargeted onto an un-overlayable filesystem must be probed again")
	}
}

// A root that is not a directory yet is not overlaid, and its failure must not
// be remembered: once its storage appears on a filesystem the overlay takes, it
// is judged afresh and served (#4220).
func TestOverlayLowerProbeDoesNotMemoizeAnUnavailableRoot(t *testing.T) {
	t.Parallel()
	dir := overlayFixtureDir(t)
	drive := filepath.Join(dir, "unmounted", "drive")
	link := filepath.Join(dir, "cache")
	if err := os.Symlink(drive, link); err != nil {
		t.Fatal(err)
	}
	unoverlayable := true
	probe := memoizedOverlayLower(scriptedOverlaySystem{runErr: func() error {
		if unoverlayable {
			return errors.New("EINVAL")
		}
		return nil
	}}, "/usr/bin/bwrap")
	if probe(link) {
		t.Fatal("a root that is not a directory must probe as un-overlayable")
	}
	if err := os.MkdirAll(drive, 0o755); err != nil {
		t.Fatal(err)
	}
	unoverlayable = false
	if !probe(link) {
		t.Error("a root that appears after being unavailable must be judged afresh, not answered from the memo")
	}
}

// overlayProbeSystem is stubProbeSystem whose bwrap reports (or does not report)
// overlay support, with a settable per-command result.
type overlayProbeSystem struct {
	stubProbeSystem
	help   []byte
	runErr error
}

func (s overlayProbeSystem) lookPath(name string) (string, error) {
	if name == "bwrap" {
		return "/usr/bin/bwrap", nil
	}
	return "", errors.New("not found")
}

func (s overlayProbeSystem) combinedOutput(context.Context, string, ...string) ([]byte, error) {
	return s.help, nil
}

func (s overlayProbeSystem) run(context.Context, string, ...string) error { return s.runErr }

// The per-root overlay probe is wired only on a host whose bwrap supports
// overlay: without support every root would report un-overlayable, and the
// overlay strategy would be lost on a build that cannot emit the flags at all
// (#4220).
func TestProbeHostWiresTheOverlayLowerProbeOnlyWithOverlaySupport(t *testing.T) {
	t.Parallel()
	supported := probeHost(overlayProbeSystem{help: []byte("--overlay-src")})
	if supported.OverlayLowerOK == nil {
		t.Fatal("an overlay-capable bwrap must supply the per-root overlay probe")
	}
	if !supported.OverlayLowerOK("/cache") {
		t.Error("the probe must report a succeeding trivial overlay mount as fine")
	}
	unsupported := probeHost(overlayProbeSystem{help: []byte("no overlay here")})
	if unsupported.OverlayLowerOK != nil {
		t.Error("a bwrap without overlay support must supply no per-root overlay probe")
	}
}

// TestSeatbeltRequiresDarwin guards that sandbox-exec presence on a non-darwin
// OS does not spuriously report Seatbelt available — the backend is macOS-only.
func TestSeatbeltRequiresDarwin(t *testing.T) {
	t.Parallel()
	h := HostFacts{OS: "linux", SandboxExecPath: "/usr/bin/sandbox-exec"}
	if h.SeatbeltAvailable() {
		t.Error("SeatbeltAvailable() must be false on a non-darwin OS even if sandbox-exec is present")
	}
}

// npm and cargo keep no go-env-style file for their cache location, so the probe
// reads it from the environment alone (#4225). Unset leaves the facts empty,
// which the resolver reads as "$HOME's default".
func TestProbeReadsNpmAndCargoCacheEnv(t *testing.T) {
	t.Parallel()
	facts := probeHost(stubProbeSystem{env: map[string]string{"CARGO_HOME": "/custom/cargo", "npm_config_cache": "/custom/npm"}})
	if facts.CargoHome != "/custom/cargo" || facts.NpmConfigCache != "/custom/npm" {
		t.Errorf("probeHost CargoHome=%q NpmConfigCache=%q, want the environment values", facts.CargoHome, facts.NpmConfigCache)
	}
	unset := probeHost(stubProbeSystem{})
	if unset.CargoHome != "" || unset.NpmConfigCache != "" {
		t.Errorf("unset CARGO_HOME and npm_config_cache must leave the facts empty, got %q and %q", unset.CargoHome, unset.NpmConfigCache)
	}
}

// The login user's home comes from the user database, not this process's HOME:
// a child with no HOME of its own resolves "~" to the former, so the env floor
// must judge that directory (#4220).
func TestProbeReadsTheLoginHome(t *testing.T) {
	t.Parallel()
	facts := probeHost(stubProbeSystem{loginHome: "/fixture-home/login"})
	if facts.LoginHome != "/fixture-home/login" {
		t.Errorf("probeHost LoginHome=%q, want the user database's home", facts.LoginHome)
	}
}

// npm reads its environment configuration through a lowercased key, so
// NPM_CONFIG_CACHE names the same setting as npm_config_cache. A host that sets
// the uppercase spelling must still get the root overlaid, or its cache writes
// stay read-only.
func TestProbeReadsNpmCacheEnvCaseInsensitively(t *testing.T) {
	t.Parallel()
	facts := probeHost(stubProbeSystem{env: map[string]string{"NPM_CONFIG_CACHE": "/custom/npm"}})
	if facts.NpmConfigCache != "/custom/npm" {
		t.Errorf("probeHost NpmConfigCache=%q, want the uppercase NPM_CONFIG_CACHE value", facts.NpmConfigCache)
	}
}

// npm resolves its cache location from .npmrc files too, so a host that moves
// it only there must still get the root overlaid (#4542). The probe reads the
// user and global files; the project file is read at resolution.
type npmrcProbeSystem struct {
	stubProbeSystem
	files map[string][]byte
}

func (s npmrcProbeSystem) readFile(path string) ([]byte, error) {
	if data, ok := s.files[path]; ok {
		return data, nil
	}
	return nil, errors.New("no such file")
}

func npmrcProbe(env map[string]string, files map[string][]byte) npmrcProbeSystem {
	base := stubProbeSystem{env: env}
	return npmrcProbeSystem{stubProbeSystem: base, files: files}
}

func TestProbeReadsNpmCacheFromConfigFiles(t *testing.T) {
	t.Parallel()
	const user, global = "/fixture-home/tester/npmrc-user", "/fixture-home/tester/npmrc-global"
	facts := probeHost(npmrcProbe(
		map[string]string{
			"NPM_CONFIG_USERCONFIG":   user,
			"npm_config_globalconfig": global,
		},
		map[string][]byte{
			user:   []byte("# user config\ncache = /from/user/npm\n"),
			global: []byte("[npm]\n; global config\ncache=\"/from/global/npm\"\n"),
		},
	))
	if want := []string{"/from/user/npm", "/from/global/npm"}; !slices.Equal(facts.NpmrcCaches, want) {
		t.Errorf("probeHost NpmrcCaches = %v, want %v", facts.NpmrcCaches, want)
	}
}

func TestProbeReadsDefaultUserNpmrcAndPrefixGlobalNpmrc(t *testing.T) {
	t.Parallel()
	// stubProbeSystem's user home is /Users/tester; the global file follows a
	// configured npm prefix.
	facts := probeHost(npmrcProbe(
		map[string]string{"npm_config_prefix": "/opt/node"},
		map[string][]byte{
			"/Users/tester/.npmrc": []byte("cache=/from/default/user\n"),
			"/opt/node/etc/npmrc":  []byte("cache=/from/prefix/global\n"),
		},
	))
	if want := []string{"/from/default/user", "/from/prefix/global"}; !slices.Equal(facts.NpmrcCaches, want) {
		t.Errorf("probeHost NpmrcCaches = %v, want %v", facts.NpmrcCaches, want)
	}
	// A relative cache resolves against npm's working directory, so it names no
	// stable root and is not served.
	rel := probeHost(npmrcProbe(
		map[string]string{"npm_config_userconfig": "/u/npmrc"},
		map[string][]byte{"/u/npmrc": []byte("cache=relative/npm\n")},
	))
	if len(rel.NpmrcCaches) != 0 {
		t.Errorf("a relative npmrc cache must add no root, got %v", rel.NpmrcCaches)
	}
}

func TestProbeExpandsNpmrcVariables(t *testing.T) {
	t.Parallel()
	facts := probeHost(npmrcProbe(
		map[string]string{
			"npm_config_userconfig": "/fixture-home/u/.npmrc",
			"HOME":                  "/fixture-home/u",
		},
		map[string][]byte{"/fixture-home/u/.npmrc": []byte("cache=${HOME}/.npm-cache\n")},
	))
	if want := []string{"/fixture-home/u/.npm-cache"}; !slices.Equal(facts.NpmrcCaches, want) {
		t.Errorf("probeHost NpmrcCaches = %v, want the expanded %v", facts.NpmrcCaches, want)
	}
}

// npm's config parser drops an unquoted inline comment. A comment left in the
// value would make Evener overlay a directory npm never uses (#4542 review).
func TestProbeStripsNpmrcInlineComments(t *testing.T) {
	t.Parallel()
	facts := probeHost(npmrcProbe(
		map[string]string{"npm_config_userconfig": "/fixture-home/u/.npmrc"},
		map[string][]byte{"/fixture-home/u/.npmrc": []byte(
			"cache=/from/user/npm # shared cache\n" +
				"cache=\"/quoted/path # not a comment\"\n")},
	))
	if want := []string{"/from/user/npm", "/quoted/path # not a comment"}; !slices.Equal(facts.NpmrcCaches, want) {
		t.Errorf("probeHost NpmrcCaches = %v, want %v", facts.NpmrcCaches, want)
	}
}

// TestRealProberOptIn exercises the real host prober, but only when explicitly
// opted in (EVENER_SANDBOX_PROBE_HOST=1). CI unit runs skip it so they never shell
// out to bwrap — probing is off the hermetic unit
// path. When it does run, it asserts only invariants that hold on any host: the
// probe returns the true GOOS and never panics.
func TestRealProberOptIn(t *testing.T) {
	if os.Getenv("EVENER_SANDBOX_PROBE_HOST") != "1" {
		t.Skip("set EVENER_SANDBOX_PROBE_HOST=1 to probe the real host")
	}
	facts := RealProber{}.Probe()
	if facts.OS == "" {
		t.Fatal("RealProber returned an empty OS")
	}
	t.Logf("real host facts: %+v", facts)
}

// TestTrimTrailingNewlineDropsLineEndingsOnly: a command's trailing line endings
// (either style, any number) are removed and interior or leading ones are kept.
func TestTrimTrailingNewlineDropsLineEndingsOnly(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"kernel\r\n":    "kernel",
		"kernel\n\n":    "kernel",
		"kernel":        "kernel",
		"\nkernel\nx\n": "\nkernel\nx",
		"\r\n":          "",
		"":              "",
	} {
		if got := string(trimTrailingNewline([]byte(in))); got != want {
			t.Errorf("trimTrailingNewline(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestBwrapSupportsOverlayReadsTheHelpListing: overlay support is whatever the
// bwrap build's help lists, and a help that cannot be read means no overlay (the
// caches then fall back to the private redirect rather than a persistent write).
func TestBwrapSupportsOverlayReadsTheHelpListing(t *testing.T) {
	t.Parallel()
	if !bwrapSupportsOverlay(overlayProbeSystem{help: []byte("  --overlay-src PATH\n")}, "/usr/bin/bwrap") {
		t.Error("a help listing --overlay-src must report overlay support")
	}
	if bwrapSupportsOverlay(overlayProbeSystem{help: []byte("  --bind SRC DEST\n")}, "/usr/bin/bwrap") {
		t.Error("a help without --overlay-src must report no overlay support")
	}
	if bwrapSupportsOverlay(failingHelpSystem{help: []byte("  --overlay-src PATH\n")}, "/usr/bin/bwrap") {
		t.Error("a help that fails must report no overlay support even when it printed the flag")
	}
}

// failingHelpSystem prints a help text and then fails, as a bwrap killed by a
// timeout or signal after writing part of its output.
type failingHelpSystem struct {
	stubProbeSystem
	help []byte
}

func (s failingHelpSystem) combinedOutput(context.Context, string, ...string) ([]byte, error) {
	return s.help, errors.New("killed")
}

// checkScriptSystem is a hermetic probe host: a Linux or macOS machine whose
// bwrap user-namespace check answers from a script (one entry per run, the last
// repeating) and whose uname answers with kernelErr.
type checkScriptSystem struct {
	stubProbeSystem
	osName     string
	home       string
	bwrapFound bool
	kernelErr  error
	runs       *int
	results    []error
}

func (s checkScriptSystem) goos() string                 { return s.osName }
func (s checkScriptSystem) userHomeDir() (string, error) { return s.home, nil }

func (s checkScriptSystem) lookPath(name string) (string, error) {
	if name == "bwrap" && s.bwrapFound {
		return "/usr/bin/bwrap", nil
	}
	return "", errors.New("not found")
}

func (s checkScriptSystem) run(context.Context, string, ...string) error {
	i := *s.runs
	*s.runs++
	return s.results[min(i, len(s.results)-1)]
}

func (checkScriptSystem) combinedOutput(context.Context, string, ...string) ([]byte, error) {
	return []byte("--overlay-src"), nil
}

func (s checkScriptSystem) output(context.Context, string, ...string) ([]byte, error) {
	return []byte("6.8.0"), s.kernelErr
}

func linuxBwrapProbeSystem(home string, runs *int, results ...error) checkScriptSystem {
	return checkScriptSystem{osName: "linux", home: home, bwrapFound: true, runs: runs, results: results}
}

func resolveWorkspaceWrite(t *testing.T, host HostFacts) (ResolvedPolicy, error) {
	t.Helper()
	return Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite}, host, t.TempDir())
}

func TestProbeRetriesATimedOutUsernsCheckOnce(t *testing.T) {
	t.Parallel()
	var runs int
	facts := probeHost(linuxBwrapProbeSystem(t.TempDir(), &runs, context.DeadlineExceeded, nil))
	if runs != 2 {
		t.Fatalf("user-namespace check ran %d times, want a single retry after the timeout (2)", runs)
	}
	if !facts.BwrapCapable || facts.BwrapRecheck != nil {
		t.Fatalf("a retry that answered must settle the fact: capable=%v recheck=%v", facts.BwrapCapable, facts.BwrapRecheck != nil)
	}
}

func TestProbeLeavesAStillInconclusiveUsernsCheckUnconfirmed(t *testing.T) {
	t.Parallel()
	var runs int
	facts := probeHost(linuxBwrapProbeSystem(t.TempDir(), &runs, context.DeadlineExceeded))
	if runs != 2 {
		t.Fatalf("user-namespace check ran %d times, want 2 (one retry)", runs)
	}
	if facts.BwrapCapable || facts.BwrapRecheck == nil || !facts.BwrapAvailable() {
		t.Fatalf("an unanswered check must leave bwrap pending: capable=%v recheck=%v available=%v",
			facts.BwrapCapable, facts.BwrapRecheck != nil, facts.BwrapAvailable())
	}
	rp, err := resolveWorkspaceWrite(t, facts)
	if err != nil {
		t.Fatalf("an unconfirmed bwrap host must still resolve the mode, got %v", err)
	}
	if rp.Backend != BackendBwrap || !rp.Unconfirmed() {
		t.Fatalf("resolved backend=%v unconfirmed=%v, want bwrap and unconfirmed", rp.Backend, rp.Unconfirmed())
	}
}

func TestProbeKeepsADefinitiveUsernsFailureFailClosed(t *testing.T) {
	t.Parallel()
	var runs int
	exitErr := exec.Command("false").Run()
	if exitErr == nil {
		t.Fatal("test setup: false exited 0")
	}
	facts := probeHost(linuxBwrapProbeSystem(t.TempDir(), &runs, exitErr))
	if runs != 1 {
		t.Fatalf("a definitive answer must not be retried, ran %d times", runs)
	}
	if facts.BwrapCapable || facts.BwrapRecheck != nil || facts.BwrapAvailable() {
		t.Fatalf("a definitive no leaves no backend: capable=%v recheck=%v available=%v",
			facts.BwrapCapable, facts.BwrapRecheck != nil, facts.BwrapAvailable())
	}
	_, err := resolveWorkspaceWrite(t, facts)
	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Kind != RefusalDefinitive {
		t.Fatalf("a definitive no must refuse definitively, got %v", err)
	}
}

// scriptedRecheck answers from a script and counts its runs.
func scriptedRecheck(runs *int, outcomes ...CheckOutcome) *BackendRecheck {
	return NewBackendRecheck(func() CheckOutcome {
		i := *runs
		*runs++
		if i < len(outcomes) {
			return outcomes[i]
		}
		return outcomes[len(outcomes)-1]
	})
}

func unconfirmedWrapper(t *testing.T, recheck *BackendRecheck) *Wrapper {
	t.Helper()
	host := HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapRecheck: recheck}
	rp, err := resolveWorkspaceWrite(t, host)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err := NewWrapper(rp, host.BwrapPath, SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	return w
}

func TestWrapperConfirmRecoversOnceTheCheckAnswers(t *testing.T) {
	t.Parallel()
	var runs int
	w := unconfirmedWrapper(t, scriptedRecheck(&runs, CheckInconclusive, CheckPassed))
	unconfirmedLine := EnforcementLine(w.Policy())

	err := w.Confirm(context.Background())
	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Kind != RefusalUnconfirmed {
		t.Fatalf("an unanswered recheck must refuse as unconfirmed, got %v", err)
	}
	if !w.Policy().Unconfirmed() {
		t.Fatal("the policy must stay unconfirmed until the check passes")
	}

	if err := w.Confirm(context.Background()); err != nil {
		t.Fatalf("a passing recheck must confirm the sandbox, got %v", err)
	}
	if err := w.Confirm(context.Background()); err != nil || runs != 2 {
		t.Fatalf("a confirmed sandbox must not recheck: err=%v runs=%d", err, runs)
	}
	if w.Policy().Unconfirmed() {
		t.Fatal("the policy must read as confirmed once the check passed")
	}
	if confirmed := EnforcementLine(w.Policy()); confirmed == "" || confirmed == unconfirmedLine {
		t.Fatalf("the status line must change once confirmed: before %q, after %q", unconfirmedLine, confirmed)
	}
}

func TestWrapperConfirmKeepsADefinitiveRecheckRefusal(t *testing.T) {
	t.Parallel()
	var runs int
	w := unconfirmedWrapper(t, scriptedRecheck(&runs, CheckFailed, CheckPassed))
	for range 2 {
		err := w.Confirm(context.Background())
		var refusal *RefusalError
		if !errors.As(err, &refusal) || refusal.Kind != RefusalDefinitive {
			t.Fatalf("a recheck that answered no must refuse definitively, got %v", err)
		}
	}
	if runs != 1 {
		t.Fatalf("a definitive answer must be kept, recheck ran %d times", runs)
	}
}

func TestWrapperRefusesToConfineAnUnconfirmedPolicy(t *testing.T) {
	t.Parallel()
	var runs int
	w := unconfirmedWrapper(t, scriptedRecheck(&runs, CheckInconclusive))
	defer func() {
		if recover() == nil {
			t.Fatal("confining under an unconfirmed policy must not produce a command")
		}
	}()
	_ = w.Confine(exec.Command("true"), t.TempDir())
}

// blockingRecheck is a recheck whose runs each wait for one value on answers,
// counting how many runs started.
func blockingRecheck(runs *atomic.Int32, started chan<- struct{}, answers <-chan CheckOutcome) *BackendRecheck {
	return NewBackendRecheck(func() CheckOutcome {
		runs.Add(1)
		started <- struct{}{}
		return <-answers
	})
}

func TestBackendRecheckSharesOneRunAcrossConcurrentCallers(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var runs atomic.Int32
		started := make(chan struct{}, 4)
		answers := make(chan CheckOutcome)
		recheck := blockingRecheck(&runs, started, answers)

		const callers = 3
		results := make(chan CheckOutcome, callers)
		for range callers {
			go func() { results <- recheck.Outcome(context.Background()) }()
		}
		// Every caller is now waiting: one run is blocked on its answer and
		// the others wait for that run.
		synctest.Wait()
		answers <- CheckInconclusive
		for range callers {
			if got := <-results; got != CheckInconclusive {
				t.Fatalf("a caller sharing the run got %v, want that run's inconclusive answer", got)
			}
		}
		if got := runs.Load(); got != 1 {
			t.Fatalf("%d concurrent callers started %d runs, want them to share one", callers, got)
		}
	})
}

func TestBackendRecheckStopsWaitingWhenTheCallerIsDone(t *testing.T) {
	t.Parallel()
	var runs atomic.Int32
	started := make(chan struct{}, 2)
	answers := make(chan CheckOutcome)
	recheck := blockingRecheck(&runs, started, answers)

	ctx, cancel := context.WithCancel(context.Background())
	waited := make(chan CheckOutcome, 1)
	go func() { waited <- recheck.Outcome(ctx) }()
	<-started
	cancel()
	if got := <-waited; got != CheckInconclusive {
		t.Fatalf("a caller whose context ended got %v, want inconclusive", got)
	}

	answers <- CheckPassed
	if got := recheck.Outcome(context.Background()); got != CheckPassed || runs.Load() != 1 {
		t.Fatalf("the abandoned run's answer must be kept: got %v after %d runs", got, runs.Load())
	}
}

func TestARecheckThatAnswersNoLeavesTheHostWithoutABackend(t *testing.T) {
	t.Parallel()
	var runs int
	host := HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapRecheck: scriptedRecheck(&runs, CheckFailed)}
	if !host.BwrapAvailable() {
		t.Fatal("an unanswered check must leave bwrap available")
	}
	host.BwrapRecheck.Outcome(context.Background())
	if host.BwrapAvailable() {
		t.Fatal("a recheck that answered no must leave the host without a backend")
	}
	_, err := resolveWorkspaceWrite(t, host)
	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Kind != RefusalDefinitive {
		t.Fatalf("a host whose recheck answered no must refuse definitively, got %v", err)
	}
}

// SessionScratchDirPath must answer the exact directory OpenSessionScratch
// allocates, so a process that reads only a session's recorded meta names the
// same scratch the allocator made.
func TestSessionScratchDirPathMatchesTheAllocatedScratch(t *testing.T) {
	t.Parallel()
	base := canonicalTempDir(t)
	opened, err := OpenSessionScratch(base, "ROOTP", "ROOTP")
	if err != nil {
		t.Fatalf("open scratch: %v", err)
	}
	t.Cleanup(func() { _ = opened.Retain() })
	if got := SessionScratchDirPath(base, "ROOTP", "ROOTP"); got != opened.Dir {
		t.Fatalf("SessionScratchDirPath = %q, want the allocated %q", got, opened.Dir)
	}
	child, err := OpenSessionScratch(base, "ROOTP", "CHILDP")
	if err != nil {
		t.Fatalf("open child scratch: %v", err)
	}
	t.Cleanup(func() { _ = child.Retain() })
	if got := SessionScratchDirPath(base, "ROOTP", "CHILDP"); got != child.Dir {
		t.Fatalf("SessionScratchDirPath = %q, want the allocated %q", got, child.Dir)
	}
}

func TestSessionScratchDirPathRefusesIdentitiesThatCannotNameOne(t *testing.T) {
	t.Parallel()
	for _, args := range []struct{ base, rootID, sessionID string }{
		{"", "ROOTQ", "ROOTQ"},
		{"   ", "ROOTQ", "ROOTQ"},
		{t.TempDir(), "", "ROOTQ"},
		{t.TempDir(), "ROOTQ", ""},
		{t.TempDir(), "..", "ROOTQ"},
		{t.TempDir(), "ROOTQ", "../evil"},
		{t.TempDir(), "ROOTQ", "sub/dir"},
	} {
		if got := SessionScratchDirPath(args.base, args.rootID, args.sessionID); got != "" {
			t.Fatalf("SessionScratchDirPath(%q, %q, %q) = %q, want empty", args.base, args.rootID, args.sessionID, got)
		}
	}
}

func TestSessionScratchLifecycle(t *testing.T) {
	base := t.TempDir()
	scratch, err := NewSessionScratch(base)
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	if !isUserTempTree(filepath.Dir(scratch.Dir), disposableTreeName) {
		t.Errorf("session scratch %q is not in the disposable tree", scratch.Dir)
	}
	if fi, err := os.Stat(scratch.Dir); err != nil || !fi.IsDir() {
		t.Fatalf("scratch must exist as a directory: %v", err)
	} else if got := fi.Mode().Perm(); got != 0o700 {
		t.Fatalf("scratch mode = %04o, want 0700", got)
	}
	if err := os.WriteFile(filepath.Join(scratch.Dir, "scratch"), []byte("x"), 0o600); err != nil {
		t.Fatalf("scratch must be writable: %v", err)
	}
	if err := scratch.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(scratch.Dir); !os.IsNotExist(err) {
		t.Fatalf("scratch remains after cleanup: %v", err)
	}
}

func TestSessionScratchRetainReleasesLeaseWithoutRemovingDirectory(t *testing.T) {
	base := t.TempDir()
	scratch, err := NewSessionScratch(base)
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	if err := scratch.Retain(); err != nil {
		t.Fatalf("Retain: %v", err)
	}
	if _, err := os.Stat(scratch.Dir); err != nil {
		t.Fatalf("Retain removed the scratch directory: %v", err)
	}

	lease, contended, err := acquireScratchLease(filepath.Join(scratch.Dir, sessionScratchLeaseName))
	if err != nil || contended {
		t.Fatalf("Retain did not release the lease: contended=%v err=%v", contended, err)
	}
	if err := lease.Release(); err != nil {
		t.Fatalf("release retained-directory probe lease: %v", err)
	}
	if err := scratch.Cleanup(); err != nil {
		t.Fatalf("manual Cleanup: %v", err)
	}
}

// TestAcquireScratchLeaseRefusesSymlink: O_NOFOLLOW refuses a symlink lease
// path, returning an open error.
func TestAcquireScratchLeaseRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.lock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	_, _, err := acquireScratchLease(link)
	if err == nil {
		t.Fatal("expected error for symlink")
	}
}

func TestSessionScratchCleanupRefusesUnownedPath(t *testing.T) {
	base := t.TempDir()
	unrelated := filepath.Join(base, "ordinary-temp")
	if err := os.Mkdir(unrelated, 0o700); err != nil {
		t.Fatal(err)
	}
	scratch := &SessionScratch{Dir: unrelated, base: base}
	if err := scratch.Cleanup(); err == nil {
		t.Fatal("Cleanup accepted a directory outside its allocated namespace")
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("Cleanup touched unrelated directory: %v", err)
	}
}

func TestSessionScratchAgeSweepsOnlyStaleDisposableDirs(t *testing.T) {
	base, disposable := disposableTreeForTest(t)
	stale := filepath.Join(disposable, "crashed")
	fresh := filepath.Join(disposable, "fresh")
	named := filepath.Join(UserTempDir(base), scratchTreeName, "ROOT")
	for _, dir := range []string{stale, fresh, named} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-48 * time.Hour)
	for _, dir := range []string{stale, named} {
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}

	if err := sweepDisposableSessionScratch(base); err != nil {
		t.Fatalf("sweep: %v", err)
	}

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale crashed-session directory remains: %v", err)
	}
	for _, dir := range []string{fresh, named} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("sweep removed %q: %v", dir, err)
		}
	}
}

func TestSessionScratchSweepSkipsOldLiveLease(t *testing.T) {
	base := t.TempDir()
	live, err := NewSessionScratch(base)
	if err != nil {
		t.Fatalf("create live scratch: %v", err)
	}
	t.Cleanup(func() { _ = live.Cleanup() })
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(live.Dir, old, old); err != nil {
		t.Fatal(err)
	}

	if err := sweepDisposableSessionScratch(base); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	next, err := NewSessionScratch(base)
	if err != nil {
		t.Fatalf("create next scratch: %v", err)
	}
	t.Cleanup(func() { _ = next.Cleanup() })
	if _, err := os.Stat(live.Dir); err != nil {
		t.Fatalf("sweep removed old scratch with a live lease: %v", err)
	}
}

func TestSessionScratchSweepRemovesOldReleasedLease(t *testing.T) {
	base, disposable := disposableTreeForTest(t)
	crashed := filepath.Join(disposable, "released")
	if err := os.Mkdir(crashed, 0o700); err != nil {
		t.Fatal(err)
	}
	lease, contended, err := acquireScratchLease(filepath.Join(crashed, sessionScratchLeaseName))
	if err != nil || contended {
		t.Fatalf("acquire fixture lease: contended=%v err=%v", contended, err)
	}
	if err := lease.Release(); err != nil {
		t.Fatalf("release fixture lease: %v", err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(crashed, old, old); err != nil {
		t.Fatal(err)
	}

	if err := sweepDisposableSessionScratch(base); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	scratch, err := NewSessionScratch(base)
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	t.Cleanup(func() { _ = scratch.Cleanup() })
	if _, err := os.Stat(crashed); !os.IsNotExist(err) {
		t.Fatalf("old scratch with released lease remains: %v", err)
	}
}

// TestSweepReclaimsAnOldDirectoryThatStillCarriesARetentionPin: scratch from
// before retention was removed still holds its pin file, and nothing reads pins
// any more, so an old unleased one is ordinary leftover scratch.
func TestSweepReclaimsAnOldDirectoryThatStillCarriesARetentionPin(t *testing.T) {
	base, disposable := disposableTreeForTest(t)
	dir := filepath.Join(disposable, "pinned")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".evener-retained-session.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	if err := sweepDisposableSessionScratch(base); err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("an old pinned directory survived the sweep: %v", err)
	}
}

func TestNewSessionScratchDoesNotSweepReleasedDirectories(t *testing.T) {
	base, disposable := disposableTreeForTest(t)
	released := filepath.Join(disposable, "released")
	if err := os.Mkdir(released, 0o700); err != nil {
		t.Fatal(err)
	}
	lease, contended, err := acquireScratchLease(filepath.Join(released, sessionScratchLeaseName))
	if err != nil || contended {
		t.Fatalf("acquire fixture lease: contended=%v err=%v", contended, err)
	}
	if err := lease.Release(); err != nil {
		t.Fatalf("release fixture lease: %v", err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(released, old, old); err != nil {
		t.Fatal(err)
	}

	scratch, err := NewSessionScratch(base)
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	t.Cleanup(func() { _ = scratch.Cleanup(); _ = os.RemoveAll(released) })
	if _, err := os.Stat(released); err != nil {
		t.Fatalf("NewSessionScratch must not auto-clean a released directory: %v", err)
	}
}

func TestSessionScratchDoesNotChmodCandidateBase(t *testing.T) {
	base := t.TempDir()
	if err := os.Chmod(base, 0o750); err != nil {
		t.Fatal(err)
	}
	scratch, err := NewSessionScratch(base)
	if err != nil {
		t.Fatalf("NewSessionScratch: %v", err)
	}
	if got := fileMode(t, base); got != 0o750 {
		t.Fatalf("base mode after allocation = %04o, want 0750", got)
	}
	if got := fileMode(t, scratch.Dir); got != 0o700 {
		t.Fatalf("scratch mode = %04o, want 0700", got)
	}
	if err := scratch.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if got := fileMode(t, base); got != 0o750 {
		t.Fatalf("base mode after cleanup = %04o, want 0750", got)
	}
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

func TestSweepCrashedSessionScratchReportsUnreadableDirectory(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	if err := sweepCrashedSessionScratch(missing, false); err == nil {
		t.Error("sweep of an unreadable directory reported success")
	}
}

// disposableTreeForTest returns a fresh temp base and the disposable tree in it.
func disposableTreeForTest(t *testing.T) (base, disposable string) {
	t.Helper()
	base = t.TempDir()
	disposable, err := ensureUserTempTree(base, disposableTreeName, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	return base, disposable
}

func TestNilSessionScratchCleanupIsANoop(t *testing.T) {
	var scratch *SessionScratch
	if err := scratch.Cleanup(); err != nil {
		t.Fatalf("Cleanup of no scratch = %v, want nil", err)
	}
}

// TestNewSessionScratchRefusesAFileAsABase: a base that exists but is not a
// directory cannot hold scratch, so allocation fails and leaves it as it was.
func TestNewSessionScratchRefusesAFileAsABase(t *testing.T) {
	fileBase := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(fileBase, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if scratch, err := NewSessionScratch(fileBase); err == nil {
		t.Fatalf("NewSessionScratch allocated under a file: %+v", scratch)
	}
	if data, err := os.ReadFile(fileBase); err != nil || string(data) != "x" {
		t.Errorf("the file named as a base changed: %q, %v", data, err)
	}
}

// vanishedEntry is a directory entry that was listed but is gone by the time
// its age is read, as when a concurrent sweep removes it.
type vanishedEntry struct{ name string }

func (e vanishedEntry) Name() string             { return e.name }
func (vanishedEntry) IsDir() bool                { return true }
func (vanishedEntry) Type() os.FileMode          { return os.ModeDir }
func (vanishedEntry) Info() (os.FileInfo, error) { return nil, os.ErrNotExist }

// TestSweepSkipsAnEntryThatVanishedMidSweep: a candidate whose age cannot be read
// belongs to someone else and is neither an error nor a reason to stop reclaiming
// the stale directories after it. Entries only vanish between a listing and its
// stat, so the listing is swapped.
func TestSweepSkipsAnEntryThatVanishedMidSweep(t *testing.T) {
	base := t.TempDir()
	stale := filepath.Join(base, "stale")
	if err := os.Mkdir(stale, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	prev := sessionScratchReadDir
	t.Cleanup(func() { sessionScratchReadDir = prev })
	sessionScratchReadDir = func(dir string) ([]os.DirEntry, error) {
		entries, err := os.ReadDir(dir)
		return append([]os.DirEntry{vanishedEntry{"vanished"}, vanishedEntry{".x" + crashedSessionScratchTombstoneSuffix}}, entries...), err
	}
	if err := sweepCrashedSessionScratch(base, false); err != nil {
		t.Fatalf("sweep = %v, want nil", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale directory after the vanished entry survived the sweep: %v", err)
	}
}

func TestIsSessionScopedPath(t *testing.T) {
	tests := []struct {
		name string
		path string
		want bool
	}{
		{name: "empty", path: "", want: false},
		{name: "temp base", path: "/tmp", want: false},
		{name: "ordinary directory", path: "/Users/jesse/tmp", want: false},
		{name: "scratch tree", path: "/tmp/evener-1000/scratch/root/session", want: true},
		{name: "disposable scratch", path: "/tmp/evener-1000/disposable/123/x", want: true},
		{name: "temp tree", path: "/tmp/evener-1000/tmp/x", want: true},
		{name: "per-user directory itself", path: "/tmp/evener-1000", want: false},
		{name: "not a uid", path: "/tmp/evener-abc/tmp/x", want: false},
		{name: "no uid", path: "/tmp/evener-/tmp/x", want: false},
		{name: "older evener's scratch tree", path: "/tmp/evener-scratch-R/S", want: true},
		{name: "older evener's temp dir", path: "/tmp/evener-sandbox-123/tmp", want: true},
		{name: "unrecognized name", path: "/tmp/evener-other-R/S", want: false},
		{name: "below a temp dir", path: "/var/tmp/evener-1000/tmp/x/evener-upgrade-1", want: true},
		{name: "cleaned outside", path: "/tmp/evener-1000/tmp/x/../../../elsewhere", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsSessionScopedPath(tt.path); got != tt.want {
				t.Fatalf("IsSessionScopedPath(%q) = %v, want %v", tt.path, got, tt.want)
			}
		})
	}
}

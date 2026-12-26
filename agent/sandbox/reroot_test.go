package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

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
	gittest.Run(t, main, "worktree", "add", "-q", laneA)
	gittest.Run(t, main, "worktree", "add", "-q", laneB)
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

func TestFuzzReRootFixtureUsesStructuralLinkedWorktrees(t *testing.T) {
	fixture := newFuzzReRootFixture(t)
	for _, cwd := range []string{fixture.laneA, fixture.laneB} {
		layout, err := ClassifyWorkspace(cwd, nil)
		if err != nil {
			t.Fatalf("ClassifyWorkspace(%q): %v", cwd, err)
		}
		if layout.Kind != LinkedWorktree {
			t.Fatalf("ClassifyWorkspace(%q).Kind = %v, want %v", cwd, layout.Kind, LinkedWorktree)
		}
		if layout.CommonDir != filepath.Join(fixture.main, ".git") {
			t.Fatalf("ClassifyWorkspace(%q).CommonDir = %q, want %q", cwd, layout.CommonDir, filepath.Join(fixture.main, ".git"))
		}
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

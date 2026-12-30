package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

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

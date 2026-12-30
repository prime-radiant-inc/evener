package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

// grantsOutside reports whether a layout grants anything outside its worktree.
func grantsOutside(l GitLayout) bool {
	outside := func(p string) bool { return !identifier.PathUnder(p, l.WorktreeRoot) }
	return slices.ContainsFunc(l.ReadGrantPaths, outside) || slices.ContainsFunc(l.WritablePaths, outside)
}

func writePointer(t *testing.T, worktree, gitDir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func classify(t *testing.T, cwd string) GitLayout {
	t.Helper()
	l, err := ClassifyWorkspace(cwd, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace(%s): %v", cwd, err)
	}
	return l
}

// A genuine linked worktree points back at itself, so its common dir is granted.
func TestClassifyGrantsALinkedWorktreeThatPointsBack(t *testing.T) {
	requireGit(t)
	cwd := materializeWorkspace(t, LinkedWorktree)
	l := classify(t, cwd)
	if l.Kind != LinkedWorktree || !slices.Contains(l.ReadGrantPaths, l.CommonDir) {
		t.Fatalf("a valid linked worktree must be granted its common dir: %+v", l)
	}
}

// A .git pointer at another worktree's registry entry, whose back-pointer names
// that other worktree, grants nothing outside.
func TestClassifyRefusesAPointerAtAnotherWorktreesEntry(t *testing.T) {
	requireGit(t)
	other := materializeWorkspace(t, LinkedWorktree)
	entry := classify(t, other).GitDir
	workspace := clean(t.TempDir())
	writePointer(t, workspace, entry)
	if l := classify(t, workspace); grantsOutside(l) {
		t.Fatalf("the pointer was granted the other repository: %+v", l)
	}
}

// A pointer that reaches the git dir through a symlink grants nothing outside.
// The startup line and the refusal of a switch there give the pointer that does.
func TestAPointerThroughALinkIsRefusedWithThePointerToWrite(t *testing.T) {
	requireGit(t)
	cwd := materializeWorkspace(t, LinkedWorktree)
	l := classify(t, cwd)
	main := filepath.Dir(l.CommonDir)
	link := filepath.Join(clean(t.TempDir()), "link")
	if err := os.Symlink(main, link); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(main, l.GitDir)
	if err != nil {
		t.Fatal(err)
	}
	root := acceptFixturePolicy(t, ModeWorkspaceWrite, main)
	advised := "gitdir: " + l.GitDir

	writePointer(t, cwd, filepath.Join(link, rel))
	if got := classify(t, cwd); grantsOutside(got) {
		t.Fatalf("a pointer through a link was granted: %+v", got)
	}
	if line := EnforcementLine(acceptFixturePolicy(t, ModeWorkspaceWrite, cwd)); !strings.Contains(line, advised) {
		t.Errorf("the startup line does not give the pointer to write: %q", line)
	}
	_, err = root.ReRoot(cwd)
	requirePolicyRefusal(t, err)
	if !strings.Contains(err.Error(), advised) {
		t.Errorf("the refusal does not give the pointer to write: %v", err)
	}

	if err := os.WriteFile(filepath.Join(cwd, ".git"), []byte(advised+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if line := EnforcementLine(acceptFixturePolicy(t, ModeWorkspaceWrite, cwd)); strings.Contains(line, l.GitDir) {
		t.Errorf("the advised pointer is not granted: %q", line)
	}
	if _, err := root.ReRoot(cwd); err != nil {
		t.Errorf("the advised pointer is refused: %v", err)
	}
}

// A git dir that names this worktree but whose common dir is not a repository
// grants nothing outside, and so does a .git pointing under a folder named
// worktrees outside the workspace.
func TestClassifyRefusesACommonDirThatIsNotARepository(t *testing.T) {
	cwd := clean(t.TempDir())
	entry := filepath.Join(clean(t.TempDir()), "fake", "worktrees", "x")
	if err := os.MkdirAll(entry, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entry, "gitdir"), []byte(filepath.Join(cwd, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writePointer(t, cwd, entry)
	if l := classify(t, cwd); grantsOutside(l) {
		t.Fatalf("a common dir without HEAD, objects and refs was granted: %+v", l)
	}
}

// A .git pointing under a folder named worktrees inside the workspace grants
// nothing outside it.
func TestClassifyKeepsAWorktreesFolderInsideTheWorkspaceInside(t *testing.T) {
	cwd := clean(t.TempDir())
	entry := filepath.Join(cwd, "x", "worktrees", "y")
	if err := os.MkdirAll(entry, 0o755); err != nil {
		t.Fatal(err)
	}
	writePointer(t, cwd, entry)
	if l := classify(t, cwd); grantsOutside(l) {
		t.Fatalf("a git dir inside the workspace granted something outside: %+v", l)
	}
}

// submoduleAt makes a superproject with a submodule at path and returns the
// submodule's worktree. Where git puts a submodule's git dir depends on path, so
// git writes the layout for each path.
func submoduleAt(t *testing.T, path string) (super, sub string) {
	t.Helper()
	requireGit(t)
	files := gitLayout("submodule at "+path, func() fstest.MapFS {
		src, made := t.TempDir(), t.TempDir()
		newRepository(t, src)
		newRepository(t, made)
		gittest.Run(t, made, "submodule", "add", "-q", src, path)
		return readTree(t, made, func(string) bool { return true })
	})
	super = clean(t.TempDir())
	if err := os.CopyFS(super, files); err != nil {
		t.Fatal(err)
	}
	return super, filepath.Join(super, path)
}

// A submodule at worktrees/foo is a submodule, granted its own git dir only.
func TestClassifyTakesASubmoduleAtWorktreesFooAsASubmodule(t *testing.T) {
	super, sub := submoduleAt(t, "worktrees/foo")
	l := classify(t, sub)
	if l.Kind != Submodule || l.CommonDir != l.GitDir {
		t.Fatalf("a submodule at worktrees/foo must be classified a submodule: %+v", l)
	}
	if slices.Contains(l.ReadGrantPaths, filepath.Join(super, ".git", "modules")) {
		t.Fatalf("the whole modules directory was granted: %+v", l)
	}
}

// When a submodule at worktrees/foo also validates as a linked worktree, the
// narrower submodule shape wins.
func TestClassifyPrefersTheSubmoduleShapeWhenBothValidate(t *testing.T) {
	_, sub := submoduleAt(t, "worktrees/foo")
	gitDir := classify(t, sub).GitDir
	if err := os.WriteFile(filepath.Join(gitDir, "gitdir"), []byte(filepath.Join(sub, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if l := classify(t, sub); l.Kind != Submodule || l.CommonDir != gitDir {
		t.Fatalf("the submodule shape must win: %+v", l)
	}
}

// A symlinked .git directory outside the worktree grants nothing outside.
func TestClassifyRefusesASymlinkedGitDirOutside(t *testing.T) {
	requireGit(t)
	repo := materializeWorkspace(t, MainCheckout)
	cwd := clean(t.TempDir())
	if err := os.Symlink(filepath.Join(repo, ".git"), filepath.Join(cwd, ".git")); err != nil {
		t.Fatal(err)
	}
	if l := classify(t, cwd); grantsOutside(l) {
		t.Fatalf("a symlinked .git outside the worktree was granted: %+v", l)
	}
}

// argvBindsWritable reports whether argv binds path writable at its own place.
func argvBindsWritable(argv []string, path string) bool {
	for i := 0; i+2 < len(argv); i++ {
		if argv[i] == "--bind" && argv[i+1] == path && argv[i+2] == path {
			return true
		}
	}
	return false
}

// refusedAncestorPointer makes a workspace whose .git points at a registry
// entry under the workspace's own parent, which classification refuses.
func refusedAncestorPointer(t *testing.T) (parent, ws string, rp ResolvedPolicy) {
	t.Helper()
	parent = filepath.Join(clean(t.TempDir()), "code")
	ws = filepath.Join(parent, "proj")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	writePointer(t, ws, filepath.Join(parent, "worktrees", "x"))
	rp = acceptFixturePolicy(t, ModeWorkspaceWrite, ws)
	if !rp.Git.OutsideRefused {
		t.Fatalf("fixture pointer was accepted: %+v", rp.Git)
	}
	return parent, ws, rp
}

// A refused outside git dir is never bound writable, even when it is an
// ancestor of the workspace.
func TestBwrapDoesNotBindARefusedCommonDir(t *testing.T) {
	parent, ws, rp := refusedAncestorPointer(t)
	argv := buildBwrapArgv(rp, SessionDirs{}, ws)
	if argvBindsWritable(argv, parent) || slices.Contains(bwrapWriteRoots(rp), parent) {
		t.Fatalf("the workspace's parent is bound writable: %v", argv)
	}
}

// A refused outside git dir has no surface created in it.
func TestNewWrapperCreatesNothingForARefusedCommonDir(t *testing.T) {
	parent, _, rp := refusedAncestorPointer(t)
	if _, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{}); err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("something was created beside the workspace: %v", entries)
	}
}

// A .git pointer at a git dir that does not exist yet is judged by where that
// git dir would land: one behind a link out of the worktree lies outside it, and
// without proof grants nothing there.
func TestClassifyRefusesAMissingGitDirBehindALinkOutOfTheWorktree(t *testing.T) {
	worktree, outside := clean(t.TempDir()), clean(t.TempDir())
	symlink(t, outside, filepath.Join(worktree, "link"))
	symlink(t, filepath.Join(outside, "missing"), filepath.Join(worktree, "dangling"))
	for _, link := range []string{"link", "dangling"} {
		writePointer(t, worktree, filepath.Join(link, "repo", ".git", "worktrees", "lane"))
		if l := classify(t, worktree); !l.OutsideRefused || grantsOutside(l) {
			t.Fatalf("a missing git dir outside the worktree was accepted through %s: %+v", link, l)
		}
	}
}

// A git ceiling that does not exist yet stops the search for a directory below
// it, also when both are spelled through a link.
func TestClassifyStopsAtAMissingCeilingBehindALink(t *testing.T) {
	repo, elsewhere := clean(t.TempDir()), clean(t.TempDir())
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	symlink(t, repo, filepath.Join(elsewhere, "link"))
	ceiling := filepath.Join(elsewhere, "link", "missing")
	l, err := ClassifyWorkspace(filepath.Join(ceiling, "work"), []string{ceiling})
	if err != nil {
		t.Fatal(err)
	}
	if l.Kind != NonGit {
		t.Errorf("the search passed the ceiling: %+v", l)
	}
}

// A git dir outside the worktree is granted whole, since git writes its lock
// files directly in it, and it keeps its place.
func TestAGitDirOutsideTheWorktreeIsWritableAndStays(t *testing.T) {
	requireGit(t)
	base := clean(t.TempDir())
	linked := linkedGitCheckout(t, base, filepath.Join(base, "store"), "../store")
	gittest.Run(t, linked, "config", "core.worktree", linked)
	super := materializeWorkspace(t, MainCheckout)
	gittest.Run(t, super, "submodule", "add", "-q", linked, "sub")
	for name, cwd := range map[string]string{
		"linked .git":     linked,
		"submodule":       filepath.Join(super, "sub"),
		"linked worktree": materializeWorkspace(t, LinkedWorktree),
	} {
		t.Run(name, func(t *testing.T) {
			rp := acceptFixturePolicy(t, ModeWorkspaceWrite, cwd)
			if !slices.Contains(rp.Spawned.WriteRoots, rp.Git.GitDir) {
				t.Errorf("%s is not writable: %v", rp.Git.GitDir, rp.Spawned.WriteRoots)
			}
			if !slices.Contains(bwrapWriteRoots(rp), rp.Git.CommonDir) {
				t.Errorf("bubblewrap does not bind %s: %v", rp.Git.CommonDir, bwrapWriteRoots(rp))
			}
			if text, params := SeatbeltPolicy(rp, SessionDirs{}, identityCanon); !unlinkDenied(text, params, rp.Git.GitDir) {
				t.Errorf("%s may be moved on Seatbelt", rp.Git.GitDir)
			}
		})
	}
}

// An included config file in the shared git dir is protected like the config
// that includes it: a command in a linked worktree can write beside it.
func TestClassifyProtectsAConfigIncludedFromTheSharedGitDir(t *testing.T) {
	requireGit(t)
	l := classify(t, materializeWorkspace(t, LinkedWorktree))
	gittest.Run(t, l.WorktreeRoot, "config", "include.path", "extra.cfg")
	if l, extra := classify(t, l.WorktreeRoot), filepath.Join(l.CommonDir, "extra.cfg"); !slices.Contains(l.ProtectedPaths, extra) {
		t.Errorf("%s is not protected: %v", extra, l.ProtectedPaths)
	}
}

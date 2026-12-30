//go:build unix

package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestOpenSessionScratchIsPerSessionAndReopensTheSamePath(t *testing.T) {
	base := canonicalTempDir(t)
	root, err := OpenSessionScratch(base, "ROOT1", "ROOT1")
	if err != nil {
		t.Fatalf("open root scratch: %v", err)
	}
	child, err := OpenSessionScratch(base, "ROOT1", "CHILD1")
	if err != nil {
		t.Fatalf("open child scratch: %v", err)
	}
	tree := scratchTreePath(base, "ROOT1")
	if root.Dir != filepath.Join(tree, "ROOT1") || child.Dir != filepath.Join(tree, "CHILD1") {
		t.Fatalf("root %q and child %q are not siblings under %q", root.Dir, child.Dir, tree)
	}
	if err := os.WriteFile(filepath.Join(root.Dir, "kept.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := root.Retain(); err != nil {
		t.Fatal(err)
	}
	again, err := OpenSessionScratch(base, "ROOT1", "ROOT1")
	if err != nil {
		t.Fatalf("reopen root scratch: %v", err)
	}
	if again.Dir != root.Dir {
		t.Fatalf("reopened %q, want the same %q", again.Dir, root.Dir)
	}
	if _, err := os.Stat(filepath.Join(again.Dir, "kept.txt")); err != nil {
		t.Fatalf("reopened scratch lost its file: %v", err)
	}
	_ = again.Retain()
	_ = child.Retain()
}

func TestOpenSessionScratchRefusesALiveLease(t *testing.T) {
	base := t.TempDir()
	first, err := OpenSessionScratch(base, "ROOT2", "ROOT2")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = first.Retain() })
	if _, err := OpenSessionScratch(base, "ROOT2", "ROOT2"); err == nil {
		t.Fatal("a second open of a scratch whose lease is held succeeded")
	}
}

func TestOpenSessionScratchRefusesASymlinkedTree(t *testing.T) {
	base := t.TempDir()
	elsewhere := t.TempDir()
	if _, err := ensureUserTempTree(base, scratchTreeName, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, scratchTreePath(base, "ROOT3")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSessionScratch(base, "ROOT3", "ROOT3"); err == nil {
		t.Fatal("opened a scratch tree that is a symlink")
	}
}

func TestOpenSessionScratchRefusesAnUnsafeID(t *testing.T) {
	for _, id := range []string{"", "..", "a/b", "."} {
		if _, err := OpenSessionScratch(t.TempDir(), id, "X"); err == nil {
			t.Errorf("root id %q accepted", id)
		}
		if _, err := OpenSessionScratch(t.TempDir(), "X", id); err == nil {
			t.Errorf("session id %q accepted", id)
		}
	}
}

func TestRemoveSessionScratchTreeRemovesRootAndChildren(t *testing.T) {
	base := isolateSessionScratchTreeBase(t)
	root, err := OpenSessionScratch("", "ROOT5", "ROOT5")
	if err != nil {
		t.Fatal(err)
	}
	child, err := OpenSessionScratch("", "ROOT5", "CHILD5")
	if err != nil {
		t.Fatal(err)
	}
	readOnlyModuleTree(t, child.Dir)
	_ = root.Retain()
	_ = child.Retain()
	if err := RemoveSessionScratchTree("ROOT5"); err != nil {
		t.Fatalf("RemoveSessionScratchTree: %v", err)
	}
	if _, err := os.Lstat(scratchTreePath(base, "ROOT5")); !os.IsNotExist(err) {
		t.Fatalf("the tree survived: %v", err)
	}
	if err := RemoveSessionScratchTree("NEVERMINTED"); err != nil {
		t.Fatalf("removing an absent tree: %v", err)
	}
}

// isolateSessionScratchTreeBase pins the process temp dir at a fresh one, so a
// test sees only the trees it mints rather than the machine's live sessions.
func isolateSessionScratchTreeBase(t *testing.T) (tempBase string) {
	t.Helper()
	tempBase = t.TempDir()
	useOnlyTempDir(t, tempBase)
	return tempBase
}

// useOnlyTempDir makes dir the process temp dir and the only base scratch can
// live in: no world temp base serves. It swaps package-wide seams, so the
// calling test runs serially.
func useOnlyTempDir(t *testing.T, dir string) {
	t.Helper()
	previous := sessionScratchTempDir
	sessionScratchTempDir = func() string { return dir }
	t.Cleanup(func() { sessionScratchTempDir = previous })
	t.Cleanup(SetWorldTempBasesForTesting(nil))
}

// scratchTreePath is where rootID's tree lives in base.
func scratchTreePath(base, rootID string) string {
	return filepath.Join(UserTempDir(base), scratchTreeName, rootID)
}

// The listing covers this process's temp dir and the extra bases a caller names.
func TestSessionScratchTreeRootIDsListsExistingTrees(t *testing.T) {
	tempBase, extraBase := isolateSessionScratchTreeBase(t), t.TempDir()
	mint := func(base, root string) {
		t.Helper()
		s, err := OpenSessionScratch(base, root, root)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(scratchTreePath(base, root)); err != nil {
			t.Fatalf("%s was not minted in base %s: %v", root, base, err)
		}
		_ = s.Retain()
	}
	mint(tempBase, "ROOTA")
	mint(extraBase, "ROOTB")
	got := SessionScratchTreeRootIDs(context.Background(), extraBase)
	slices.Sort(got)
	if want := []string{"ROOTA", "ROOTB"}; !slices.Equal(got, want) {
		t.Errorf("SessionScratchTreeRootIDs = %v, want %v", got, want)
	}
}

// os.TempDir returns a relative TMPDIR as given. The process's own temp dir is
// still a base the trees are listed and removed from; only recorded extra
// bases must be absolute.
func TestSessionScratchTreeInARelativeTempDirIsRemoved(t *testing.T) {
	cwd := canonicalTempDir(t)
	t.Chdir(cwd)
	if err := os.Mkdir(filepath.Join(cwd, "reltmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	useOnlyTempDir(t, "reltmp")
	s, err := OpenSessionScratch(filepath.Join(cwd, "reltmp"), "ROOTL", "ROOTL")
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Retain()
	if want := filepath.Join(scratchTreePath(filepath.Join(cwd, "reltmp"), "ROOTL"), "ROOTL"); s.Dir != want {
		t.Fatalf("scratch opened at %q, want %q under the relative temp dir", s.Dir, want)
	}

	if got := SessionScratchTreeRootIDs(context.Background()); !slices.Contains(got, "ROOTL") {
		t.Errorf("SessionScratchTreeRootIDs = %v, want ROOTL from the relative temp dir", got)
	}
	if err := RemoveSessionScratchTree("ROOTL"); err != nil {
		t.Fatalf("RemoveSessionScratchTree: %v", err)
	}
	if _, err := os.Lstat(scratchTreePath(filepath.Join(cwd, "reltmp"), "ROOTL")); !os.IsNotExist(err) {
		t.Errorf("the tree under the relative temp dir survived: %v", err)
	}
}

// filepath.Abs("") is the working directory, so an empty temp dir must not
// become a base: trees there are not the process's scratch.
func TestAnEmptyTempDirIsNotAScratchTreeBase(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	resolved, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		t.Fatal(err)
	}
	useOnlyTempDir(t, "")
	for _, base := range SessionScratchTreeBases() {
		if base == cwd || base == resolved {
			t.Errorf("an empty temp dir made the working directory %s a scratch tree base", base)
		}
	}
}

// A daemon started with its own TMPDIR keeps its trees in a temp dir the hub's
// process does not use. Listing and removal also look in the extra bases the
// caller names, the temp dirs the sessions' metas record.
func TestSessionScratchTreesInAnExtraBaseAreFoundAndRemoved(t *testing.T) {
	hubBase, daemonBase := t.TempDir(), t.TempDir()
	useOnlyTempDir(t, hubBase)
	s, err := OpenSessionScratch(daemonBase, "ROOTE", "ROOTE")
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Retain()

	if got := SessionScratchTreeRootIDs(context.Background(), daemonBase); !slices.Contains(got, "ROOTE") {
		t.Errorf("SessionScratchTreeRootIDs(%s) = %v, want ROOTE", daemonBase, got)
	}
	if err := RemoveSessionScratchTree("ROOTE", daemonBase); err != nil {
		t.Fatalf("RemoveSessionScratchTree: %v", err)
	}
	if _, err := os.Lstat(scratchTreePath(daemonBase, "ROOTE")); !os.IsNotExist(err) {
		t.Errorf("the tree in the extra base survived: %v", err)
	}
}

// A removal that crashed after renaming a scratch to its tombstone leaves the
// tombstone; the next removal takes it and the tree.
func TestRemoveSessionScratchTreeTakesALeftoverTombstone(t *testing.T) {
	base := isolateSessionScratchTreeBase(t)
	tree := scratchTreePath(base, "ROOT9")
	tombstone := filepath.Join(tree, sessionScratchTombstonePrefix+"ROOT9")
	if err := os.MkdirAll(tombstone, 0o700); err != nil {
		t.Fatal(err)
	}
	readOnlyModuleTree(t, tombstone)
	if err := RemoveSessionScratchTree("ROOT9"); err != nil {
		t.Fatalf("RemoveSessionScratchTree: %v", err)
	}
	if _, err := os.Lstat(tree); !os.IsNotExist(err) {
		t.Errorf("the tree with a leftover tombstone survived: %v", err)
	}
}

// A launch that fails disposes the scratch it named; with no other session in
// the tree, the tree goes too rather than lingering empty forever.
func TestCleanupOfTheLastNamedScratchRemovesItsTree(t *testing.T) {
	base := t.TempDir()
	only, err := OpenSessionScratch(base, "ROOT7", "ROOT7")
	if err != nil {
		t.Fatal(err)
	}
	if err := only.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Lstat(scratchTreePath(base, "ROOT7")); !os.IsNotExist(err) {
		t.Errorf("the empty tree survived its last scratch's removal: %v", err)
	}

	kept, err := OpenSessionScratch(base, "ROOT8", "ROOT8")
	if err != nil {
		t.Fatal(err)
	}
	_ = kept.Retain()
	gone, err := OpenSessionScratch(base, "ROOT8", "CHILD8")
	if err != nil {
		t.Fatal(err)
	}
	if err := gone.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(kept.Dir); err != nil {
		t.Errorf("removing one scratch took its sibling %s: %v", kept.Dir, err)
	}
}

// A session whose daemon is still running holds its scratch lease. Removing
// the tree (on archive) skips that session's scratch and the tree around it,
// and removes the released sessions' scratch.
func TestRemoveSessionScratchTreeSkipsALiveSession(t *testing.T) {
	base := isolateSessionScratchTreeBase(t)
	live, err := OpenSessionScratch("", "ROOT6", "ROOT6")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = live.Retain() })
	done, err := OpenSessionScratch("", "ROOT6", "CHILD6")
	if err != nil {
		t.Fatal(err)
	}
	_ = done.Retain()

	if err := RemoveSessionScratchTree("ROOT6"); err != nil {
		t.Fatalf("RemoveSessionScratchTree: %v", err)
	}
	if _, err := os.Stat(live.Dir); err != nil {
		t.Errorf("removal took the live session's scratch %s: %v", live.Dir, err)
	}
	if _, err := os.Lstat(done.Dir); !os.IsNotExist(err) {
		t.Errorf("removal left the released session's scratch %s: %v", done.Dir, err)
	}

	// Once the live session ends, a second removal takes the rest.
	_ = live.Retain()
	if err := RemoveSessionScratchTree("ROOT6"); err != nil {
		t.Fatalf("RemoveSessionScratchTree after the end: %v", err)
	}
	if _, err := os.Lstat(scratchTreePath(base, "ROOT6")); !os.IsNotExist(err) {
		t.Errorf("the tree survived its last session's end: %v", err)
	}
}

// The bwrap shell re-binds the tree scratchTreeOf names, so only a named
// session's scratch may report one. A disposable scratch allocated in a temp
// base inside some session's tree must report none, or the shell would see that
// whole base.
func TestScratchTreeOfNamesOnlyANamedSessionsTree(t *testing.T) {
	base := canonicalTempDir(t)
	lookalike := scratchTreePath(base, "tmpdir")
	if err := os.MkdirAll(lookalike, 0o700); err != nil {
		t.Fatal(err)
	}
	disposable, err := NewSessionScratch(lookalike)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disposable.Cleanup() })
	if got := scratchTreeOf(disposable.Dir); got != "" {
		t.Errorf("a disposable scratch under %q must belong to no tree, got %q", lookalike, got)
	}
	// Named drives retention: a disposable scratch is removed at its session's
	// end, whatever its base is called.
	if disposable.Named() {
		t.Errorf("a disposable scratch under %q must not report Named", lookalike)
	}

	named, err := OpenSessionScratch(base, "ROOT1", "CHILD1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = named.Cleanup() })
	if got, want := scratchTreeOf(named.Dir), scratchTreePath(base, "ROOT1"); got != want {
		t.Errorf("scratchTreeOf(%q) = %q, want %q", named.Dir, got, want)
	}
}

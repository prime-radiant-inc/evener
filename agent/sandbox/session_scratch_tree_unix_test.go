//go:build unix

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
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

// A session started by a command of another session inherits that session's temp
// directory, which goes when that session ends. New named scratch goes in a base
// that stays, when one can be used. Scratch the session already has stays where
// it is.
func TestScratchBaseOfANestedSessionOutlivesTheOuterOne(t *testing.T) {
	outer := filepath.Join(UserTempDir(canonicalTempDir(t)), tmpTreeName, "OUTER")
	if err := os.MkdirAll(outer, 0o700); err != nil {
		t.Fatal(err)
	}
	previous := sessionScratchTempDir
	sessionScratchTempDir = func() string { return outer }
	t.Cleanup(func() { sessionScratchTempDir = previous })
	parent := canonicalTempDir(t)
	if IsSessionScopedPath(parent) {
		// Only the lasting control must escape the inherited session tree.
		// Seatbelt can allow the checkout but deny writes to the host /tmp.
		dir, err := os.MkdirTemp("/tmp", "evener-lasting-")
		if err != nil {
			dir, err = os.MkdirTemp(".", ".evener-lasting-")
			if err != nil {
				t.Fatal(err)
			}
		}
		parent = CanonicalPath(dir)
		t.Cleanup(func() {
			if err := os.RemoveAll(parent); err != nil {
				t.Error(err)
			}
		})
	}
	lasting := worldDirUnder(t, parent, "world", 0o755)
	var unsandboxed *ResolvedPolicy
	for _, tc := range []struct {
		name  string
		world []string
		want  string
	}{
		{"another base serves", []string{lasting}, lasting},
		{"no other base", nil, outer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Cleanup(SetWorldTempBasesForTesting(tc.world))
			got, err := unsandboxed.ScratchBase("", "", "ROOT", "NEW")
			if err != nil || got != tc.want {
				t.Errorf("new scratch goes in %s (%v), want %s", got, err, tc.want)
			}
		})
	}
	t.Cleanup(SetWorldTempBasesForTesting([]string{lasting}))
	s, err := OpenSessionScratch(outer, "ROOT", "KEPT")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Retain(); err != nil {
		t.Fatal(err)
	}
	if got, err := unsandboxed.ScratchBase("", "", "ROOT", "KEPT"); err != nil || got != outer {
		t.Errorf("the session's scratch is in %s, but it starts in %s (%v)", outer, got, err)
	}
}

// TestAcquireScratchLeaseRefusesNonRegularFile: opening a FIFO succeeds, so
// the regular-file check is what refuses it as a lease.
func TestAcquireScratchLeaseRefusesNonRegularFile(t *testing.T) {
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "lease.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	_, _, err := acquireScratchLease(fifoPath)
	if err == nil {
		t.Fatal("expected error for non-regular file")
	}
}

// cancellingScratchDirectory reads the real fixture directory, then cancels
// while enumeration is in progress. It does not choose or fake any entries.
type cancellingScratchDirectory struct {
	scratchTreeDirectory
	cancel   context.CancelFunc
	consumed int
}

func (d *cancellingScratchDirectory) ReadDir(n int) ([]os.DirEntry, error) {
	entries, err := d.scratchTreeDirectory.ReadDir(n)
	d.consumed += len(entries)
	d.cancel()
	return entries, err
}

// Dropping the ctx check or restoring an unbounded ReadDir consumes the whole
// base and returns candidates from a pass whose cancellation is already known.
func TestSessionScratchTreeRootIDsStopsDuringRealDirectoryEnumeration(t *testing.T) {
	tempBase := isolateSessionScratchTreeBase(t) // package-wide base and reader seam: serial
	canonicalBase, err := filepath.EvalSymlinks(tempBase)
	if err != nil {
		t.Fatal(err)
	}
	const trees = 90
	for i := range trees {
		if err := os.MkdirAll(scratchTreePath(canonicalBase, fmt.Sprintf("ROOT%03d", i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var opened *cancellingScratchDirectory
	previous := openScratchTreeDirectory
	openScratchTreeDirectory = func(path string) (scratchTreeDirectory, error) {
		dir, err := previous(path)
		if err != nil || path != filepath.Join(UserTempDir(canonicalBase), scratchTreeName) {
			return dir, err
		}
		opened = &cancellingScratchDirectory{scratchTreeDirectory: dir, cancel: cancel}
		return opened, nil
	}
	t.Cleanup(func() { openScratchTreeDirectory = previous })

	if got := SessionScratchTreeRootIDs(ctx); len(got) != 0 {
		t.Errorf("cancelled listing returned %d candidates, want none from an incomplete pass", len(got))
	}
	if opened == nil {
		t.Fatal("the real fixture directory was not opened")
	}
	if opened.consumed == 0 || opened.consumed >= trees {
		t.Errorf("cancelled enumeration consumed %d of %d entries, want a nonempty bounded batch", opened.consumed, trees)
	}
	if _, err := opened.ReadDir(1); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("directory after cancellation ReadDir error = %v, want closed", err)
	}

	openScratchTreeDirectory = previous
	if got := SessionScratchTreeRootIDs(t.Context()); len(got) != trees {
		t.Errorf("later uninterrupted listing returned %d of %d trees", len(got), trees)
	}
}

func TestRemoveSessionScratchRemovesOnlyTargetChildAndPrunesEmptyTree(t *testing.T) {
	base := isolateSessionScratchTreeBase(t)
	root, err := OpenSessionScratch("", "ROOT_SINGLE", "ROOT_SINGLE")
	if err != nil {
		t.Fatal(err)
	}
	child1, err := OpenSessionScratch("", "ROOT_SINGLE", "CHILD1")
	if err != nil {
		t.Fatal(err)
	}
	child2, err := OpenSessionScratch("", "ROOT_SINGLE", "CHILD2")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*SessionScratch{root, child1, child2} {
		if err := os.WriteFile(filepath.Join(s.Dir, "note.txt"), []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Reject unsafe and dot-prefixed session IDs.
	for _, bad := range []string{"", ".", "..", ".removing-CHILD1", "a/b"} {
		if err := RemoveSessionScratch("ROOT_SINGLE", bad); err == nil {
			t.Errorf("RemoveSessionScratch with bad sessionID %q succeeded, want error", bad)
		}
	}

	// Symlink entry with target name is left alone.
	symTarget := t.TempDir()
	symPath := filepath.Join(scratchTreePath(base, "ROOT_SINGLE"), "SYMCHILD")
	if err := os.Symlink(symTarget, symPath); err != nil {
		t.Fatal(err)
	}
	if err := RemoveSessionScratch("ROOT_SINGLE", "SYMCHILD"); err != nil {
		t.Fatalf("RemoveSessionScratch(symlink): %v", err)
	}
	if _, err := os.Lstat(symPath); err != nil {
		t.Errorf("symlink was removed: %v", err)
	}
	_ = os.Remove(symPath)

	// Live leased child is skipped.
	if err := RemoveSessionScratch("ROOT_SINGLE", "CHILD1"); err != nil {
		t.Fatalf("RemoveSessionScratch(live): %v", err)
	}
	if _, err := os.Stat(child1.Dir); err != nil {
		t.Errorf("live child scratch removed: %v", err)
	}

	// Released child is removed while sibling and root stay intact.
	_ = child1.Retain()
	if err := RemoveSessionScratch("ROOT_SINGLE", "CHILD1"); err != nil {
		t.Fatalf("RemoveSessionScratch(released): %v", err)
	}
	if _, err := os.Lstat(child1.Dir); !os.IsNotExist(err) {
		t.Errorf("released child scratch still exists: %v", err)
	}
	for _, keep := range []string{root.Dir, child2.Dir} {
		if _, err := os.Stat(filepath.Join(keep, "note.txt")); err != nil {
			t.Errorf("sibling/root scratch %s lost: %v", keep, err)
		}
	}

	// Removing the remaining released entries prunes the empty root tree.
	_ = child2.Retain()
	_ = root.Retain()
	if err := RemoveSessionScratch("ROOT_SINGLE", "CHILD2"); err != nil {
		t.Fatalf("RemoveSessionScratch(CHILD2): %v", err)
	}
	if _, err := os.Stat(scratchTreePath(base, "ROOT_SINGLE")); err != nil {
		t.Errorf("root tree pruned while root still exists: %v", err)
	}
	if err := RemoveSessionScratch("ROOT_SINGLE", "ROOT_SINGLE"); err != nil {
		t.Fatalf("RemoveSessionScratch(ROOT_SINGLE): %v", err)
	}
	if _, err := os.Lstat(scratchTreePath(base, "ROOT_SINGLE")); !os.IsNotExist(err) {
		t.Errorf("empty root tree survived last scratch removal: %v", err)
	}
}

func TestSweepCrashedSessionScratchReclaimsAgedEmptyNamedScratch(t *testing.T) {
	base := isolateSessionScratchTreeBase(t)
	aged := time.Now().Add(-2 * crashedSessionScratchMaxAge)
	ageDir := func(dir string) {
		t.Helper()
		if err := os.Chtimes(dir, aged, aged); err != nil {
			t.Fatal(err)
		}
	}

	// (a) fresh empty named scratch — must stay.
	fresh, err := OpenSessionScratch("", "ROOT_FRESH", "ROOT_FRESH")
	if err != nil {
		t.Fatal(err)
	}
	_ = fresh.Retain()

	// (b) aged empty named scratch — must be removed along with its empty tree.
	emptyOld, err := OpenSessionScratch("", "ROOT_EMPTY_OLD", "ROOT_EMPTY_OLD")
	if err != nil {
		t.Fatal(err)
	}
	_ = emptyOld.Retain()
	ageDir(emptyOld.Dir)

	// (c) aged non-empty named scratch — must stay.
	nonEmptyOld, err := OpenSessionScratch("", "ROOT_NONEMPTY_OLD", "ROOT_NONEMPTY_OLD")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nonEmptyOld.Dir, "keep.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = nonEmptyOld.Retain()
	ageDir(nonEmptyOld.Dir)

	// (d) aged empty named scratch with a live lease — must stay.
	liveOld, err := OpenSessionScratch("", "ROOT_LIVE_OLD", "ROOT_LIVE_OLD")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = liveOld.Retain() })
	ageDir(liveOld.Dir)

	// (e) aged truly empty named scratch with no lease file — must be removed on first sweep.
	noLeaseOld := filepath.Join(scratchTreePath(base, "ROOT_NOLEASE_OLD"), "ROOT_NOLEASE_OLD")
	if err := os.MkdirAll(noLeaseOld, 0o700); err != nil {
		t.Fatal(err)
	}
	ageDir(noLeaseOld)

	// (f) aged directory containing a subdirectory — must stay.
	subDirOld := filepath.Join(scratchTreePath(base, "ROOT_SUBDIR_OLD"), "ROOT_SUBDIR_OLD")
	if err := os.MkdirAll(filepath.Join(subDirOld, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	ageDir(subDirOld)

	// (g) aged directory containing a FIFO named like the lease — must not hang and must stay.
	fifoOld := filepath.Join(scratchTreePath(base, "ROOT_FIFO_OLD"), "ROOT_FIFO_OLD")
	if err := os.MkdirAll(fifoOld, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(fifoOld, sessionScratchLeaseName), 0o600); err != nil {
		t.Fatal(err)
	}
	ageDir(fifoOld)

	// (h) aged tombstone (removed) vs fresh tombstone (kept).
	tombTree := scratchTreePath(base, "ROOT_TOMB")
	agedTomb := filepath.Join(tombTree, sessionScratchTombstonePrefix+"OLD")
	freshTomb := filepath.Join(tombTree, sessionScratchTombstonePrefix+"FRESH")
	for _, d := range []string{agedTomb, freshTomb} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ageDir(agedTomb)

	// (i) older evener-scratch-<root>/<session> layout: aged empty removed, fresh kept.
	olderEmptyOld := filepath.Join(base, olderScratchTreePrefix+"OLD_EMPTY", "OLD_EMPTY")
	olderFresh := filepath.Join(base, olderScratchTreePrefix+"OLD_FRESH", "OLD_FRESH")
	for _, d := range []string{olderEmptyOld, olderFresh} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, sessionScratchLeaseName), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ageDir(olderEmptyOld)

	// (j) fresh empty root tree (before its first child subdir is created) — must stay.
	freshEmptyTree := scratchTreePath(base, "ROOT_FRESH_TREE")
	if err := os.MkdirAll(freshEmptyTree, 0o700); err != nil {
		t.Fatal(err)
	}

	// (k) aged empty current-layout dir shadowing a populated older-layout copy — must stay.
	shadowCurrent := filepath.Join(scratchTreePath(base, "ROOT_SHADOW"), "ROOT_SHADOW")
	shadowOlder := filepath.Join(base, olderScratchTreePrefix+"ROOT_SHADOW", "ROOT_SHADOW")
	for _, d := range []string{shadowCurrent, shadowOlder} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, sessionScratchLeaseName), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(shadowOlder, "legacy.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	ageDir(shadowCurrent)

	if err := SweepCrashedSessionScratch(); err != nil {
		t.Fatalf("SweepCrashedSessionScratch: %v", err)
	}

	if _, err := os.Stat(fresh.Dir); err != nil {
		t.Errorf("fresh empty named scratch removed: %v", err)
	}
	if _, err := os.Lstat(emptyOld.Dir); !os.IsNotExist(err) {
		t.Errorf("aged empty named scratch survived sweep: %v", err)
	}
	if _, err := os.Lstat(scratchTreePath(base, "ROOT_EMPTY_OLD")); !os.IsNotExist(err) {
		t.Errorf("empty root tree survived sweep: %v", err)
	}
	if _, err := os.Stat(filepath.Join(nonEmptyOld.Dir, "keep.txt")); err != nil {
		t.Errorf("aged non-empty named scratch removed: %v", err)
	}
	if _, err := os.Stat(liveOld.Dir); err != nil {
		t.Errorf("aged live-leased named scratch removed: %v", err)
	}
	if _, err := os.Lstat(noLeaseOld); !os.IsNotExist(err) {
		t.Errorf("aged empty dir without lease survived sweep: %v", err)
	}
	if _, err := os.Stat(filepath.Join(subDirOld, "nested")); err != nil {
		t.Errorf("aged dir with subdirectory removed: %v", err)
	}
	if _, err := os.Lstat(fifoOld); err != nil {
		t.Errorf("aged dir with FIFO lease removed: %v", err)
	}
	if _, err := os.Lstat(agedTomb); !os.IsNotExist(err) {
		t.Errorf("aged tombstone survived sweep: %v", err)
	}
	if _, err := os.Stat(freshTomb); err != nil {
		t.Errorf("fresh tombstone removed: %v", err)
	}
	if _, err := os.Lstat(olderEmptyOld); !os.IsNotExist(err) {
		t.Errorf("aged empty older-layout named scratch survived sweep: %v", err)
	}
	if _, err := os.Lstat(filepath.Dir(olderEmptyOld)); !os.IsNotExist(err) {
		t.Errorf("empty older-layout root tree survived sweep: %v", err)
	}
	if _, err := os.Stat(olderFresh); err != nil {
		t.Errorf("fresh older-layout empty named scratch removed: %v", err)
	}
	if _, err := os.Stat(freshEmptyTree); err != nil {
		t.Errorf("fresh empty root tree removed while allocating: %v", err)
	}
	if _, err := os.Stat(shadowCurrent); err != nil {
		t.Errorf("aged empty current-layout scratch shadowing legacy copy was removed: %v", err)
	}
}

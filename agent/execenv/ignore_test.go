package execenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	gitignore "github.com/sabhiram/go-gitignore"
	"primeradiant.com/evener/internal/testswap"
)

// loadWholeIgnoreSet loads root's ignore set under a fresh glob budget and the
// whole base ignore scope, returning the set and the budget it was loaded
// under — the standard discovery shape of these tests.
func loadWholeIgnoreSet(t *testing.T, root string) (*ignoreSet, *GlobBudget, error) {
	t.Helper()
	budget := newGlobBudget("glob")
	fsys := boundedDirFS{FS: os.DirFS(root), budget: budget, ctx: t.Context()}
	set, err := loadIgnoreSet(t.Context(), fsys, nil, budget, wholeBaseIgnoreScope())
	return set, budget, err
}

// writeRootGitignore writes content to root's .gitignore.
func writeRootGitignore(t *testing.T, root, content string) {
	t.Helper()
	writeTestFile(t, filepath.Join(root, ".gitignore"), content)
}

// TestIgnoreScopeTreatsASingleTermBraceStarStarAsRecursive pins the Medium
// from the cdd6d21 review: {**} and {foo/**} reach Expand unchanged but match
// recursively in doublestar, so ignore discovery computed a bounded scope and
// skipped nested .gitignore files while the walk honored them. Expand now
// unwraps single-term braces, so the scope depth check sees the same **
// doublestar walks and the scope is unbounded.
func TestIgnoreScopeTreatsASingleTermBraceStarStarAsRecursive(t *testing.T) {
	for _, pattern := range []string{"{**}/*.txt", "{foo/**}/*.txt", "prefix/{**}/sfx/*.txt"} {
		expanded, err := expandSearchPattern(pattern)
		if err != nil {
			t.Fatalf("expandSearchPattern(%q): %v", pattern, err)
		}
		for _, scope := range ignoreScopeForPatterns(expanded) {
			if scope.depth != -1 {
				t.Fatalf("ignoreScopeForPatterns(%q) has bounded depth %d for scope %+v, want unbounded: the ** doublestar walks must widen discovery", pattern, scope.depth, scope)
			}
		}
	}
}

// TestGlobIgnoreDiscoveryRefusesRatherThanUnderExcluding pins the same
// contract for the whole-call listing budget, and names the consequence that
// makes it matter: the rules discovery did not reach are rules that stop
// excluding, so swallowing the refusal turns a bound into a wrong answer. A
// caller asked for paths to be left out and gets them back.
//
// Driven directly for the reason the entries test above gives: discovery and
// the pattern walk now cover the same ground, so only the unit boundary can
// say which of them reported the refusal.
func TestGlobIgnoreDiscoveryRefusesRatherThanUnderExcluding(t *testing.T) {
	const dirCount = 30
	const listingBudget = 5

	root := globBudgetFixture(t, dirCount)
	stubMaxGlobDirListings(t, listingBudget)

	_, _, err := loadWholeIgnoreSet(t, root)
	requireBudgetRefusal(t, err, "glob", budgetListings)
}

// TestBoundedReadRefusesMidListingOnTheLiveEntryCeiling pins that the
// live-entry ceiling is consulted while a directory is being read, not once
// the read is done. The total it bounds already includes every ancestor
// listing the walk is holding, so a directory whose own entries sit well
// under the per-directory cap can still cross the ceiling partway through its
// own read. Charging only at the end would let the peak reach the ceiling
// plus a whole directory cap before anything refused, which is a ceiling only
// in retrospect.
//
// The assertion is on entries actually held at the moment of refusal, because
// the returned error is identical either way: what distinguishes the two is
// how much memory was committed before it arrived.
func TestBoundedReadRefusesMidListingOnTheLiveEntryCeiling(t *testing.T) {
	const ancestorHeld = 15
	const ceiling = 20
	const dirEntries = 10
	const chunk = 2

	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	mkdirAll(t, sub)
	for i := range dirEntries {
		writeTestFile(t, filepath.Join(sub, fmt.Sprintf("f%02d.txt", i)), "x")
	}

	stubMaxGlobLiveEntries(t, ceiling)
	stubGlobDirChunk(t, chunk)
	// High enough that the per-directory cap never fires: the only bound in
	// play here is the aggregate one.
	stubMaxGlobDirEntries(t, 1000)

	budget := newGlobBudget("glob")
	if err := budget.holdEntries(".", ancestorHeld); err != nil {
		t.Fatalf("seeding the ancestor's %d held entries: %v", ancestorHeld, err)
	}

	fsys := boundedDirFS{FS: os.DirFS(root), budget: budget, ctx: t.Context()}
	_, err := fsys.ReadDir("sub")
	budgetErr := requireBudgetRefusal(t, err, "glob", budgetLiveEntries)
	// Refusing mid-read means the peak sits just past the ceiling, within one
	// chunk of it. Refusing after the read would put it at the ancestor's
	// holdings plus the directory's whole contents.
	if budgetErr.count > ceiling+chunk {
		t.Fatalf("refused holding %d entries, want no more than the ceiling of %d plus one chunk of %d: the read ran to the end before the ceiling was consulted", budgetErr.count, ceiling, chunk)
	}
	if budget.peakLiveEntries >= ancestorHeld+dirEntries {
		t.Fatalf("peakLiveEntries = %d, want less than the %d the whole directory would add to the ancestor's holdings: the ceiling was checked only after the read finished", budget.peakLiveEntries, ancestorHeld+dirEntries)
	}
}

// TestGlobIgnoreDiscoveryIsChargedToTheBudget proves loadIgnoreSet's own walk
// spends the same budget the pattern walk does, rather than making a pass over
// the tree that no bound accounts for.
//
// Discovery's reach now matches the pattern's, so a pattern that lists nothing
// no longer isolates it. What still does is the include_ignored control: with
// it set, discovery is skipped entirely and only the pattern walk's listings
// are charged, so a budget that fits one pass but not two separates them. The
// recursive pattern is what makes discovery descend at all.
func TestGlobIgnoreDiscoveryIsChargedToTheBudget(t *testing.T) {
	const dirCount = 40
	// One pass over this tree is the base plus its directories; two passes
	// exceed this budget, one is comfortably inside it.
	const budget = dirCount + 20
	root := globBudgetFixture(t, dirCount)
	stubMaxGlobDirListings(t, budget)

	var counter *countingFS
	stubGlobBaseFS(t, func(ctx context.Context, dir string, budget *GlobBudget) fs.FS {
		counter = &countingFS{FS: boundedDirFS{FS: os.DirFS(dir), budget: budget, ctx: ctx}}
		return counter
	})

	matches, _, err := NewLocalExecutionEnvironment(root).GlobWithExclusions(t.Context(), "**/*.txt", root, false)
	if err == nil {
		t.Fatalf("GlobWithExclusions(include_ignored=false) over a %d-directory tree with a listing budget of %d returned no error and %d matches; ignore discovery's own pass is not charged to the budget", dirCount, budget, len(matches))
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("budget refusal reported %v, which the walk skips silently; it must fail the glob visibly instead", err)
	}
	requireBudgetRefusal(t, err, "glob", budgetListings)
	if counter.calls > budget+1 {
		t.Fatalf("the call made %d directory listings against a budget of %d, want at most %d: it kept walking past the bound", counter.calls, budget, budget+1)
	}

	if _, _, err := NewLocalExecutionEnvironment(root).GlobWithExclusions(t.Context(), "does-not-exist.txt", root, true); err != nil {
		t.Fatalf("GlobWithExclusions(include_ignored=true) = %v, want nil (ignore discovery is skipped entirely, so it cannot trip the budget)", err)
	}
}

// TestGlobIgnoreDiscoveryStopsOnADirectoryWithTooManyEntries pins that a
// per-directory entry refusal raised while discovery is collecting rules
// reaches the caller instead of being skipped like an unreadable entry. An
// ignoreSet that gave up partway still reports itself complete, so every rule
// it never reached silently stops excluding and the call returns paths it was
// asked to leave out.
//
// It drives loadIgnoreSet directly. Discovery's reach is deliberately the same
// as the pattern's now, so through a glob call the pattern's own walk refuses
// on the same directory whether or not discovery propagated, and the outcomes
// are indistinguishable. What is being pinned is which pass reports it.
func TestGlobIgnoreDiscoveryStopsOnADirectoryWithTooManyEntries(t *testing.T) {
	const fileCount = 30
	const entryCap = 10
	root := flatEntriesFixture(t, fileCount)
	stubMaxGlobDirEntries(t, entryCap)
	stubGlobDirChunk(t, 5)

	_, _, err := loadWholeIgnoreSet(t, root)
	requireBudgetRefusal(t, err, "glob", budgetEntries)
}

// TestGrepWalkIsChargedToTheBudget proves grepNative's directory walk
// charges every directory it descends into to the shared budget — the walk
// and rule discovery share one pass — so a huge tree still refuses instead
// of costing unbounded work. The tree below has no dot or gitignored
// directories, so the single walk lists the base plus all 30 directories:
// 31 listings, and a budget of 25 cannot cover them.
func TestGrepWalkIsChargedToTheBudget(t *testing.T) {
	const dirCount = 30
	const budget = 25
	root := globBudgetFixture(t, dirCount)
	stubMaxGlobDirListings(t, budget)

	_, err := NewLocalExecutionEnvironment(root).grepNative(t.Context(), "needle", root, "", false, 100, "")
	if errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("budget refusal reported %v, which the walk skips silently; it must fail the grep visibly instead", err)
	}
	requireBudgetRefusal(t, err, "grep", budgetListings)
}

// TestGrepWalkDoesNotChargeSkippedDirectories proves grep's walk charges the
// listing budget only for directories it actually descends into. The charge
// runs after the dot-directory and gitignore skip checks pass, so a directory
// the walk immediately skips costs nothing. The tree here mixes both kinds of
// exclusion the walk applies — dot-prefixed directories and directories a
// root .gitignore matches — and its excluded directories alone outnumber the
// lowered listing budget, while only a handful of directories are ever
// actually listed: the base plus the 3 real directories = 4 listings,
// comfortably under the budget of 25 and comfortably below what charging the
// exclusions would spend, so headroom cannot hide a regression here. Moving
// the charge above the skip checks would instead start charging the 20 dot
// and 10 gitignored directories the walk was about to skip anyway, which on
// their own are more than enough to cross the budget of 25 partway through
// (the walk gives up as soon as the running total does, well short of a
// legitimate 4): that is the only way this test can fail.
func TestGrepWalkDoesNotChargeSkippedDirectories(t *testing.T) {
	root := t.TempDir()

	const realCount = 3
	for i := range realCount {
		mkdirAll(t, filepath.Join(root, fmt.Sprintf("dir%02d", i)))
	}
	writeTestFile(t, filepath.Join(root, "dir00", "leaf.txt"), "needle\n")

	const dotCount = 20
	for i := range dotCount {
		mkdirAll(t, filepath.Join(root, fmt.Sprintf(".excluded%02d", i)))
	}

	const gitignoredCount = 10
	gitignoreLines := make([]string, 0, gitignoredCount)
	for i := range gitignoredCount {
		dir := fmt.Sprintf("ignored%02d", i)
		mkdirAll(t, filepath.Join(root, dir))
		gitignoreLines = append(gitignoreLines, dir+"/")
	}
	writeRootGitignore(t, root, strings.Join(gitignoreLines, "\n")+"\n")

	const budget = 25
	stubMaxGlobDirListings(t, budget)

	out, err := NewLocalExecutionEnvironment(root).grepNative(t.Context(), "needle", root, "", false, 100, "")
	if budgetErr, refused := errors.AsType[*globBudgetError](err); refused {
		t.Fatalf("grepNative over a tree with %d dot-excluded and %d gitignored directories against only %d listed directories and a listing budget of %d well above the %d listings those directories need, refused: %v; the walk is charging directories it is about to skip toward the budget instead of only the ones it actually descends into", dotCount, gitignoredCount, realCount, budget, realCount+1, budgetErr)
	}
	if err != nil {
		t.Fatalf("grepNative: %v", err)
	}
	if !strings.Contains(out, "needle") {
		t.Fatalf("grepNative(%q) = %q, want a match for the needle in dir00/leaf.txt", "needle", out)
	}
}

// TestGrepWalkStopsOnADirectoryWithTooManyEntries pins that grep's walk
// surfaces the per-directory entries refusal instead of swallowing it as an
// unreadable entry. root itself is the one oversized directory here (30 files,
// no subdirectories), so the walk's first listing crosses the lowered entry
// bound and grepNative must fail with the refusal.
func TestGrepWalkStopsOnADirectoryWithTooManyEntries(t *testing.T) {
	const fileCount = 30
	const budget = 10
	root := flatEntriesFixture(t, fileCount)
	stubMaxGlobDirEntries(t, budget)
	stubGlobDirChunk(t, 5)

	_, err := NewLocalExecutionEnvironment(root).grepNative(t.Context(), "needle", root, "", false, 100, "")
	requireBudgetRefusal(t, err, "grep", budgetEntries)
}

// TestGlobIgnoreDiscoveryPropagatesTheLiveEntryRefusal pins that discovery
// reports the live-entry ceiling rather than absorbing it into its
// best-effort arm. Its walk starts at the scope's prefix and holds the whole
// chain below it live, so reaching the ceiling there means the process is
// already carrying the memory the ceiling exists to prevent; continuing and
// leaving a later walk to refuse would spend it first, and would hand back an
// ignoreSet that stopped partway while reporting itself complete.
//
// This drives loadIgnoreSet directly. Through a glob call the two passes now
// have the same reach by design, so a recursive pattern's own walk refuses on
// the same tree whether or not discovery propagated, and the outcomes are
// indistinguishable. What is being pinned is which pass reports it.
func TestGlobIgnoreDiscoveryPropagatesTheLiveEntryRefusal(t *testing.T) {
	const perDir = 8
	const depth = 6
	const ceiling = 20

	root := t.TempDir()
	dir := root
	for i := range depth {
		dir = filepath.Join(dir, fmt.Sprintf("level%02d", i))
		mkdirAll(t, dir)
		for j := range perDir {
			writeTestFile(t, filepath.Join(dir, fmt.Sprintf("f%02d.txt", j)), "x")
		}
	}
	stubMaxGlobLiveEntries(t, ceiling)

	_, _, err := loadWholeIgnoreSet(t, root)
	requireBudgetRefusal(t, err, "glob", budgetLiveEntries)
}

// patternScopeFixture builds a t.TempDir() holding a small sub/ (one .txt
// file, matching a "sub/*.txt"-shaped pattern) beside an oversized, unrelated
// huge/ (hugeCount files, enough to trip a lowered per-directory entry cap on
// its own), so a test can prove ignore discovery scoped to sub/ never reads
// huge/'s entries.
func patternScopeFixture(t *testing.T, hugeCount int) (root string) {
	t.Helper()
	root = t.TempDir()
	sub := filepath.Join(root, "sub")
	mkdirAll(t, sub)
	writeTestFile(t, filepath.Join(sub, "keep.txt"), "x")
	huge := filepath.Join(root, "huge")
	mkdirAll(t, huge)
	for i := range hugeCount {
		writeTestFile(t, filepath.Join(huge, fmt.Sprintf("leaf%03d.dat", i)), "x")
	}
	return root
}

// TestGlobIgnoreDiscoverySkipsDirectoriesThePatternCannotReach proves ignore
// discovery's scope matches a literal pattern prefix's reach. huge/'s file
// count trips a lowered per-directory entry cap, but "sub/*.txt"'s own
// pattern walk never visits huge/ at all, so ignore discovery must not visit
// it either: a sibling directory the pattern walk would never touch cannot be
// allowed to fail a glob that has nothing to do with it.
func TestGlobIgnoreDiscoverySkipsDirectoriesThePatternCannotReach(t *testing.T) {
	const hugeCount = 20
	root := patternScopeFixture(t, hugeCount)
	stubMaxGlobDirEntries(t, 10)

	var read int
	stubGlobBaseFS(t, func(ctx context.Context, dir string, budget *GlobBudget) fs.FS {
		return boundedDirFS{FS: pacedDirEntriesFS{FS: os.DirFS(dir), read: &read, pace: 1 << 30}, budget: budget, ctx: ctx}
	})

	matches, err := NewLocalExecutionEnvironment(root).Glob(t.Context(), "sub/*.txt", root, false)
	if err != nil {
		t.Fatalf(`Glob("sub/*.txt") over a base with a %d-file huge/ sibling and a lowered entry cap = (%v, %v), want sub's file and no error; ignore discovery is reading directories the pattern walk can never reach`, hugeCount, matches, err)
	}
	want := []string{filepath.Join(root, "sub", "keep.txt")}
	if !slices.Equal(matches, want) {
		t.Fatalf("Glob(%q) matches = %v, want %v", "sub/*.txt", matches, want)
	}
	if read >= hugeCount {
		t.Fatalf("ignore discovery (or the pattern walk) read %d entries, enough to have read all of huge/'s %d files; discovery's scope has widened back out to the whole base", read, hugeCount)
	}
}

// TestGlobIgnoreDiscoveryStillCoversEverythingForAWildcardPattern guards
// against TestGlobIgnoreDiscoverySkipsDirectoriesThePatternCannotReach's fix
// collapsing into "ignore discovery is never budgeted": doublestar.SplitPattern
// gives "." for a pattern starting with a metacharacter, so "**/*.txt"'s own
// pattern walk covers the whole base too, and huge/ tripping the entry cap
// must still refuse the call.
func TestGlobIgnoreDiscoveryStillCoversEverythingForAWildcardPattern(t *testing.T) {
	const hugeCount = 20
	root := patternScopeFixture(t, hugeCount)
	stubMaxGlobDirEntries(t, 10)

	_, err := NewLocalExecutionEnvironment(root).Glob(t.Context(), "**/*.txt", root, false)
	requireBudgetRefusal(t, err, "glob", budgetEntries)
}

// TestGlobIgnoreDiscoveryAppliesAnAncestorGitignoreAboveThePrefix proves the
// ancestors-plus-prefix split in loadIgnoreSet loses no rules: a .gitignore
// at the base excluding a path under sub/ must still exclude it from a
// "sub/*.txt" glob, even though discovery no longer walks the base itself to
// find that .gitignore.
func TestGlobIgnoreDiscoveryAppliesAnAncestorGitignoreAboveThePrefix(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	mkdirAll(t, sub)
	writeTestFile(t, filepath.Join(sub, "keep.txt"), "x")
	writeTestFile(t, filepath.Join(sub, "skip.txt"), "x")
	writeRootGitignore(t, root, "sub/skip.txt\n")

	matches, err := NewLocalExecutionEnvironment(root).Glob(t.Context(), "sub/*.txt", root, false)
	if err != nil {
		t.Fatalf(`Glob("sub/*.txt") = (%v, %v), want sub/keep.txt and no error`, matches, err)
	}
	want := []string{filepath.Join(root, "sub", "keep.txt")}
	if !slices.Equal(matches, want) {
		t.Fatalf("Glob(%q) matches = %v, want %v (sub/skip.txt should be excluded by the base .gitignore)", "sub/*.txt", matches, want)
	}
}

// TestGlobIgnoreDiscoveryStillPrunesADotDirectoryNamedAsThePrefix pins that
// the subtree walk applies its dot-directory prune to the prefix directory
// itself, not only to directories below it. Discovery starts its walk AT the
// prefix, so a check written against the prefix rather than against the
// walk's own root would exempt exactly the one directory the caller named,
// and discovery would descend into a dot-directory the walk is supposed to
// prune. Here that would cost the entry cap on ".config/huge", which the
// pattern's own listing of ".config" never touches.
func TestGlobIgnoreDiscoveryStillPrunesADotDirectoryNamedAsThePrefix(t *testing.T) {
	const hugeFiles = 20
	const entryCap = 10

	root := t.TempDir()
	dotDir := filepath.Join(root, ".config")
	huge := filepath.Join(dotDir, "huge")
	mkdirAll(t, huge)
	writeTestFile(t, filepath.Join(dotDir, "leaf.txt"), "x")
	for i := range hugeFiles {
		writeTestFile(t, filepath.Join(huge, fmt.Sprintf("f%02d.txt", i)), "x")
	}
	stubMaxGlobDirEntries(t, entryCap)

	_, err := NewLocalExecutionEnvironment(root).Glob(t.Context(), ".config/*.txt", root, false)
	if budgetErr, refused := errors.AsType[*globBudgetError](err); refused {
		t.Fatalf("Glob(\".config/*.txt\") = %v, want no refusal: ignore discovery descended into the dot-directory it names as its prefix and paid for %s, which the pattern's own listing never reads", budgetErr, "huge")
	}
	if err != nil {
		t.Fatalf("Glob(\".config/*.txt\") = %v, want no error", err)
	}
}

// TestLoadIgnoreSetConsultsSkipForTheScopePrefixItself pins the masking half
// of the same rule the dot-directory test above pins: the subtree walk's skip
// check is written against the walk's own root, so it covers the prefix
// directory as well as everything below it. Discovery starts its walk AT the
// prefix, and a check written against the prefix instead would exempt exactly
// the directory the caller named — letting a pattern whose literal prefix is
// a masked directory have discovery list it and read the rules inside it.
// secureDirFS enforces symlink refusal and root confinement but not masking;
// this skip is the only thing that supplies it.
//
// This drives loadIgnoreSet directly because the effect is not visible in a
// glob's results: the bypass reads a masked directory's .gitignore, whose
// rules only ever apply to paths under that same masked directory, and those
// are dropped from the answer anyway. What is wrong is the reading, so that
// is what this observes.
func TestLoadIgnoreSetConsultsSkipForTheScopePrefixItself(t *testing.T) {
	fsys := fstest.MapFS{
		"vault/.gitignore": &fstest.MapFile{Data: []byte("*.log\n")},
		"vault/keep.txt":   &fstest.MapFile{Data: []byte("x")},
	}

	var asked []string
	skip := func(relPath string) bool {
		asked = append(asked, relPath)
		return relPath == "vault"
	}

	set, err := loadIgnoreSet(t.Context(), fsys, skip, newGlobBudget("glob"), []ignoreScope{{prefix: "vault", depth: -1, walk: true}})
	if err != nil {
		t.Fatalf("loadIgnoreSet scoped to a masked prefix: %v", err)
	}
	if !slices.Contains(asked, "vault") {
		t.Fatalf("skip was never consulted about the prefix itself; it was asked about %v, so a masked directory named as a pattern's literal prefix would be walked and read", asked)
	}
	for _, d := range set.dirs {
		if d.rel == "vault" || strings.HasPrefix(d.rel, "vault/") {
			t.Fatalf("collected a rule from %q inside the masked prefix; masking is the only thing keeping discovery out of that subtree", d.rel)
		}
	}
}

// TestLoadIgnoreSetSkipsAMaskedAncestorGitignoreFile pins the file-level half
// of the masking check on the ancestor read. Masking is per path: a directory
// that is not masked can still hold a masked .gitignore, and the base itself
// is never masked while a .gitignore directly inside it can be. secureDirFS
// enforces symlink refusal and root confinement but not masking, so if the
// ancestor read checks only the directory it reads a file the policy hides —
// the same class as naming a masked directory as a pattern's prefix, one
// level finer.
//
// Like that test this drives loadIgnoreSet directly, because the effect is in
// what gets read rather than in the answer: rules from a masked ancestor
// would apply to paths the caller can see, so reading them is both a leak and
// a wrong exclusion.
func TestLoadIgnoreSetSkipsAMaskedAncestorGitignoreFile(t *testing.T) {
	fsys := fstest.MapFS{
		"sub/.gitignore":      &fstest.MapFile{Data: []byte("*.log\n")},
		"sub/deep/keep.txt":   &fstest.MapFile{Data: []byte("x")},
		"sub/deep/.gitignore": &fstest.MapFile{Data: []byte("*.tmp\n")},
	}

	var asked []string
	skip := func(relPath string) bool {
		asked = append(asked, relPath)
		// The directory is visible; only the rules file inside it is masked.
		return relPath == "sub/.gitignore"
	}

	set, err := loadIgnoreSet(t.Context(), fsys, skip, newGlobBudget("glob"), []ignoreScope{{prefix: "sub/deep", depth: -1, walk: true}})
	if err != nil {
		t.Fatalf("loadIgnoreSet with a masked ancestor .gitignore: %v", err)
	}
	if !slices.Contains(asked, "sub/.gitignore") {
		t.Fatalf("skip was never consulted about the ancestor rules file itself; it was asked about %v, so a masked .gitignore inside an unmasked directory would be read", asked)
	}
	for _, d := range set.dirs {
		if d.rel == "sub" {
			t.Fatalf("collected rules from the masked ancestor .gitignore at %q; masking is the only thing keeping discovery out of that file", d.rel)
		}
	}
}

// nonRecursiveScopeFixture builds a base holding one small file the caller's
// pattern can match and one large unrelated subtree beneath it, sized so that
// walking into the subtree trips the per-directory entry cap while listing
// the base alone does not.
func nonRecursiveScopeFixture(t *testing.T, hugeFiles int) string {
	t.Helper()
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "top.go"), "x")
	huge := filepath.Join(root, "huge")
	mkdirAll(t, huge)
	for i := range hugeFiles {
		writeTestFile(t, filepath.Join(huge, fmt.Sprintf("f%02d.go", i)), "x")
	}
	return root
}

// TestGlobIgnoreDiscoveryStopsAtANonRecursivePatternsDepth pins that a pattern
// with no ** confines discovery to its own reach. Only ** matches across a
// separator, so "*.go" can only ever match files directly in the base: the
// rules that can touch one of its candidates live in the base and nowhere
// below it. Walking the whole subtree anyway inspects directories the
// pattern's own walk never lists, and one oversized directory down there then
// fails a glob that could never have looked inside it.
func TestGlobIgnoreDiscoveryStopsAtANonRecursivePatternsDepth(t *testing.T) {
	const hugeFiles = 20
	const entryCap = 10
	root := nonRecursiveScopeFixture(t, hugeFiles)
	stubMaxGlobDirEntries(t, entryCap)

	matches, _, err := NewLocalExecutionEnvironment(root).GlobWithExclusions(t.Context(), "*.go", root, false)
	if err != nil {
		t.Fatalf("Glob(\"*.go\") = %v, want top.go and no error: discovery walked into a subtree the pattern can never match inside", err)
	}
	if len(matches) != 1 || !strings.HasSuffix(matches[0], "top.go") {
		t.Fatalf("Glob(\"*.go\") = %v, want just top.go", matches)
	}
}

// TestGlobIgnoreDiscoveryStillWalksTheSubtreeForARecursivePattern is the
// other half of scoping by depth: ** reaches every descendant, so discovery
// has to descend too or it never loads the nested .gitignore files whose
// rules cover what the pattern matches down there. Without this, scoping
// could quietly collapse into "discovery never descends", which would
// silently under-exclude every nested rule.
//
// It asserts on exclusion rather than on a refusal: a budget refusal for a
// recursive pattern comes from the pattern's own walk over the same subtree,
// so it holds whatever discovery does and would pin nothing.
func TestGlobIgnoreDiscoveryStillWalksTheSubtreeForARecursivePattern(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	mkdirAll(t, sub)
	writeTestFile(t, filepath.Join(sub, ".gitignore"), "skipme.go\n")
	for _, name := range []string{"skipme.go", "keep.go"} {
		writeTestFile(t, filepath.Join(sub, name), "x")
	}

	matches, excluded, err := NewLocalExecutionEnvironment(root).GlobWithExclusions(t.Context(), "**/*.go", root, false)
	if err != nil {
		t.Fatalf("Glob(\"**/*.go\"): %v", err)
	}
	for _, m := range matches {
		if strings.HasSuffix(m, "skipme.go") {
			t.Fatalf("Glob(\"**/*.go\") returned %q, which sub/.gitignore excludes; discovery never descended to read that nested rules file", m)
		}
	}
	if excluded == 0 {
		t.Fatalf("Glob(\"**/*.go\") = (%v, excluded=0), want the nested .gitignore to have excluded skipme.go", matches)
	}
}

// TestLoadIgnoreSetStartsEachScopeWalkWithACleanLiveSet pins that every
// prefix in a multi-prefix scope is its own traversal. holdEntries releases
// what is not an ancestor of the directory being listed, which already
// separates sibling prefixes, but it cannot separate nested ones: a scope
// rooted at the base finishes still holding the base's listing, and the base
// is an ancestor of everything, so the next scope's walk inherits it and
// refuses on memory nothing occupies any more.
//
// The base and the subdirectory each fit the ceiling on their own and do not
// together, so this call succeeds only if the first walk's holdings are
// released before the second begins.
func TestLoadIgnoreSetStartsEachScopeWalkWithACleanLiveSet(t *testing.T) {
	const rootFiles = 12
	const subFiles = 12
	const ceiling = 20

	root := t.TempDir()
	for i := range rootFiles {
		writeTestFile(t, filepath.Join(root, fmt.Sprintf("r%02d.txt", i)), "x")
	}
	sub := filepath.Join(root, "sub")
	mkdirAll(t, sub)
	for i := range subFiles {
		writeTestFile(t, filepath.Join(sub, fmt.Sprintf("s%02d.txt", i)), "x")
	}
	stubMaxGlobLiveEntries(t, ceiling)

	budget := newGlobBudget("glob")
	fsys := boundedDirFS{FS: os.DirFS(root), budget: budget, ctx: t.Context()}
	scope := []ignoreScope{{prefix: ".", depth: 0, walk: true}, {prefix: "sub", depth: 0, walk: true}}
	if _, err := loadIgnoreSet(t.Context(), fsys, nil, budget, scope); err != nil {
		t.Fatalf("loadIgnoreSet over a base of %d entries and a nested prefix of %d against a ceiling of %d = %v, want no refusal: the base walk's listing is no longer held once its traversal ends", rootFiles+1, subFiles, ceiling, err)
	}
}

// TestLoadIgnoreSetRefusesAnOversizedRulesFile pins the per-file byte bound.
// Directory entries are capped, but a .gitignore is bytes rather than
// records, so one enormous rules file walks straight past every entry bound
// and is read whole into memory.
//
// The assertion is on how much was actually read: refusing only after
// materializing the file would spend exactly the memory the bound exists to
// prevent, so the count must stop at the cap rather than reach the file's
// real size.
func TestLoadIgnoreSetRefusesAnOversizedRulesFile(t *testing.T) {
	const fileCap = 512
	const fileBytes = 64 * 1024

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), bytes.Repeat([]byte("a\n"), fileBytes/2), 0o644); err != nil {
		t.Fatal(err)
	}
	stubMaxGlobIgnoreFileBytes(t, fileCap)

	_, _, err := loadWholeIgnoreSet(t, root)
	budgetErr := requireBudgetRefusal(t, err, "glob", budgetRulesFile)
	if budgetErr.count > fileCap+1 {
		t.Fatalf("read %d bytes before refusing, want no more than the cap of %d plus the byte that proves it was exceeded: the file was materialized first", budgetErr.count, fileCap)
	}
}

// TestLoadIgnoreSetRefusesTooManyRetainedRules is the reproduction of #1018.
// The aggregate budget used to charge each .gitignore's SOURCE bytes, but
// go-gitignore compiles one regexp per rule line and a compiled regexp costs
// far more than the line that produced it, so a call could read a few hundred
// bytes of source and still retain far more matcher memory than the budget
// allowed. Every file here is tiny — its whole source is a small fraction of
// one compiled rule — so the fixture's combined source stays far under the
// budget while the matchers it compiles to blow straight past it. A budget
// that still charged source bytes lets this call through entirely.
//
// The assertion is on what was retained rather than on the returned set, since
// a refusal that arrived only after every file had been compiled would already
// be holding what the bound is meant to keep out.
func TestLoadIgnoreSetRefusesTooManyRetainedRules(t *testing.T) {
	const dirs = 40
	const rulesPerFile = 8
	// Room for two of these files once each pays for its rules and its source,
	// and not a third.
	const total = 24 * globIgnoreRuleBytes

	root := t.TempDir()
	var sourceBytes int
	for i := range dirs {
		dir := filepath.Join(root, fmt.Sprintf("d%02d", i))
		mkdirAll(t, dir)
		rules := make([]string, rulesPerFile)
		for r := range rules {
			rules[r] = fmt.Sprintf("r%d.log", r)
		}
		data := []byte(strings.Join(rules, "\n") + "\n")
		if err := os.WriteFile(filepath.Join(dir, ".gitignore"), data, 0o644); err != nil {
			t.Fatal(err)
		}
		sourceBytes += len(data)
	}
	if sourceBytes >= total {
		t.Fatalf("fixture source totals %d bytes, want far under the %d-byte budget: this test has to fail only because the budget charges compiled rules rather than source bytes", sourceBytes, total)
	}
	stubMaxGlobIgnoreTotalBytes(t, total)

	set, budget, err := loadWholeIgnoreSet(t, root)
	requireBudgetRefusal(t, err, "glob", budgetRulesTotal)
	if want := total + rulesPerFile*globIgnoreRuleBytes + sourceBytes/dirs; budget.ruleBytes > want {
		t.Fatalf("retained %d bytes before refusing, want no more than %d (the budget plus the one file that crossed it, rules and source together): every rules file was compiled before anything refused", budget.ruleBytes, want)
	}
	if len(set.dirs) != 2 {
		t.Fatalf("retained matchers for %d of %d directories, want exactly 2: the budget fits two files' rules and source and refuses the third", len(set.dirs), dirs)
	}
}

// TestLoadIgnoreSetChargesALongRulesSource is the second half of #1018's fix.
// A rule's matcher grows with the expression it was parsed from, not only with
// the count of rules, so a single line near the per-file cap compiles to a
// regexp far larger than the flat per-rule charge records. This one file holds
// about 256 KiB of source in a single rule — nowhere near the per-file cap —
// yet its matcher is far larger than a budget of a few dozen KiB. Charging only
// globIgnoreRuleBytes would let it through with the budget barely touched,
// which is the same undercount this issue exists to remove, just moved from
// short rules to long ones.
func TestLoadIgnoreSetChargesALongRulesSource(t *testing.T) {
	const lineBytes = 256 * 1024
	const total = 64 * 1024

	root := t.TempDir()
	long := strings.Repeat("a", lineBytes)
	writeRootGitignore(t, root, long+"\n")
	stubMaxGlobIgnoreTotalBytes(t, total)

	_, budget, err := loadWholeIgnoreSet(t, root)
	requireBudgetRefusal(t, err, "glob", budgetRulesTotal)
	if budget.ruleBytes < lineBytes {
		t.Fatalf("ruleBytes = %d after refusing a %d-byte rule, want at least its source: the charge ignored the expression the matcher was built from", budget.ruleBytes, lineBytes)
	}
}

// TestLoadIgnoreSetDoesNotRetainZeroRuleMatchers pins both halves of how a
// .gitignore that compiles no rule is handled. It contributes no matcher: such
// a matcher would match nothing, so retaining it changes no answer while
// pinning an ignoreDir and a compiled matcher per rules file — up to the
// listing budget's million for a tree with an empty .gitignore in every
// directory. But reading it is still work the call spends and still source it
// reads, so it is charged for its bytes even though nothing is kept; dropping
// that charge would let a tree of large comment-only files read without bound
// and defeat the aggregate limit.
//
// The returned set is unchanged whether or not the matcher is kept, since a
// matcher with no patterns never excludes anything.
func TestLoadIgnoreSetDoesNotRetainZeroRuleMatchers(t *testing.T) {
	const dirs = 30

	root := t.TempDir()
	var sourceBytes int
	var pathBytes int
	for i := range dirs {
		rel := fmt.Sprintf("d%02d", i)
		dir := filepath.Join(root, rel)
		mkdirAll(t, dir)
		// Alternate a truly empty file with one holding only a comment and a
		// blank line: both compile no rule.
		content := ""
		if i%2 == 0 {
			content = "# nothing here\n\n"
		}
		writeTestFile(t, filepath.Join(dir, ".gitignore"), content)
		sourceBytes += len(content)
		pathBytes += len(rel + "/.gitignore")
	}

	set, budget, err := loadWholeIgnoreSet(t, root)
	if err != nil {
		t.Fatalf("loadIgnoreSet over %d zero-rule .gitignore files: %v", dirs, err)
	}
	if len(set.dirs) != 0 {
		t.Fatalf("retained matchers for %d of %d zero-rule .gitignore files, want 0: each matches nothing, so keeping it only pins memory the budget cannot charge", len(set.dirs), dirs)
	}
	if want := dirs*globIgnoreFileOverheadBytes + pathBytes + sourceBytes; budget.ruleBytes != want {
		t.Fatalf("ruleBytes = %d after reading %d rule-free files totalling %d source bytes and %d path bytes, want %d: each file pays its path charge and the source it read", budget.ruleBytes, dirs, sourceBytes, pathBytes, want)
	}
}

// TestLoadIgnoreSetChargesRuleFreeFilesAgainstTheReadBudget pins the aggregate
// bound on source read. Rule-free files keep no matcher, but the call still
// reads them, so their bytes have to count: otherwise a tree of large
// comment-only .gitignore files is read in full with ruleBytes at zero, and the
// call is bounded only by the listing budget. Every file here is under the
// per-file cap and compiles no rule, so only the call-wide charge can refuse
// the call.
func TestLoadIgnoreSetChargesRuleFreeFilesAgainstTheReadBudget(t *testing.T) {
	const dirs = 20
	const perFile = 8 * 1024
	const total = 32 * 1024 // room for four files, not twenty

	root := t.TempDir()
	for i := range dirs {
		dir := filepath.Join(root, fmt.Sprintf("d%02d", i))
		mkdirAll(t, dir)
		// One comment line only: nothing compiles into a rule.
		content := "# " + strings.Repeat("x", perFile-3) + "\n"
		writeTestFile(t, filepath.Join(dir, ".gitignore"), content)
	}
	stubMaxGlobIgnoreTotalBytes(t, total)

	set, budget, err := loadWholeIgnoreSet(t, root)
	requireBudgetRefusal(t, err, "glob", budgetRulesTotal)
	if len(set.dirs) != 0 {
		t.Fatalf("retained %d matchers for rule-free files, want 0", len(set.dirs))
	}
	if budget.ruleBytes <= total {
		t.Fatalf("ruleBytes = %d, want more than the budget of %d once it refused", budget.ruleBytes, total)
	}
}

// TestLoadIgnoreSetReadsZeroRulePathsOnceAcrossScopes pins that a rule-free
// .gitignore is read once for the whole call, not once per scope. It is
// remembered in the call's dedupe map like any other file — charged its path
// overhead and the source it read — so overlapping scopes neither re-read it
// nor re-charge it, and a large comment-only rules file cannot exhaust the
// aggregate budget through accumulated reads. It still contributes no matcher,
// since a matcher with no patterns matches nothing.
func TestLoadIgnoreSetReadsZeroRulePathsOnceAcrossScopes(t *testing.T) {
	fsys := &openCountingFS{FS: fstest.MapFS{
		".gitignore":   &fstest.MapFile{Data: []byte("# no rules here\n")},
		"a/.gitignore": &fstest.MapFile{Data: []byte("x.log\n")},
		"a/keep.txt":   &fstest.MapFile{Data: []byte("x")},
		"b/keep.txt":   &fstest.MapFile{Data: []byte("x")},
		"c/keep.txt":   &fstest.MapFile{Data: []byte("x")},
	}, opens: map[string]int{}}

	// No scope covers another, so all four survive narrowing and each one
	// reaches the base rules file through its own ancestor read.
	scope := []ignoreScope{
		{prefix: ".", depth: 0, walk: true},
		{prefix: "a", depth: 0, walk: true},
		{prefix: "b", depth: 0, walk: true},
		{prefix: "c", depth: 0, walk: true},
	}
	budget := newGlobBudget("glob")
	set, err := loadIgnoreSet(t.Context(), fsys, nil, budget, scope)
	if err != nil {
		t.Fatalf("loadIgnoreSet over four overlapping scopes: %v", err)
	}
	if got := fsys.opens[".gitignore"]; got != 1 {
		t.Fatalf("the rule-free base .gitignore was opened %d times across four scopes, want 1: it must be remembered in the dedupe map so no scope re-reads or re-charges it", got)
	}
	if got := fsys.opens["a/.gitignore"]; got != 1 {
		t.Fatalf(".gitignore contributing a rule was opened %d times, want 1", got)
	}
	wantBytes := (globIgnoreFileOverheadBytes + len(".gitignore") + len("# no rules here\n")) +
		(globIgnoreFileOverheadBytes + len("a/.gitignore") + globIgnoreRuleBytes + len("x.log\n"))
	if budget.ruleBytes != wantBytes {
		t.Fatalf("ruleBytes = %d, want %d: each file is charged once for its path, its rules and their source, and the source it read", budget.ruleBytes, wantBytes)
	}
	for _, d := range set.dirs {
		if d.rel == "." {
			t.Fatalf("retained a matcher for the rule-free base .gitignore")
		}
	}
}

// openCountingFS counts how many times Open was called for each name, so a test
// can tell a path the call remembered (opened once) from one it left out of its
// dedupe map (opened again by a later scope).
type openCountingFS struct {
	fs.FS
	opens map[string]int
}

func (o *openCountingFS) Open(name string) (fs.File, error) {
	o.opens[name]++
	return o.FS.Open(name)
}

// TestLoadIgnoreSetMaterializesLinesOnlyAfterTheBudget pins that a file's rule
// lines are collected only once the aggregate budget has accepted the file.
// Materializing a line per line allocates far more memory than the source
// itself, so a file that compiles no rule must never have its lines built, and
// one that would be refused must be refused first. The collection is observed
// through a seam, so the assertion is on the behavior rather than on ambient
// heap allocation.
func TestLoadIgnoreSetMaterializesLinesOnlyAfterTheBudget(t *testing.T) {
	orig := ignoreRuleLines
	t.Cleanup(func() { ignoreRuleLines = orig })
	var collections int
	ignoreRuleLines = func(data []byte) []string {
		collections++
		return orig(data)
	}

	const fileBytes = 1 << 20 // exactly the per-file cap
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), bytes.Repeat([]byte("\n"), fileBytes), 0o644); err != nil {
		t.Fatal(err)
	}
	set, budget, err := loadWholeIgnoreSet(t, root)
	if err != nil {
		t.Fatalf("loadIgnoreSet over a %d-byte newline-heavy .gitignore: %v", fileBytes, err)
	}
	if len(set.dirs) != 0 {
		t.Fatalf("retained %d matchers for a file that compiles no rule, want 0", len(set.dirs))
	}
	if collections != 0 {
		t.Fatalf("collected lines from a %d-byte rule-free .gitignore %d times, want 0: nothing should be materialized for it", fileBytes, collections)
	}
	if want := globIgnoreFileOverheadBytes + len(".gitignore") + fileBytes; budget.ruleBytes != want {
		t.Fatalf("ruleBytes = %d, want %d (path charge plus source read)", budget.ruleBytes, want)
	}

	// A file that would be refused is refused before its lines are collected.
	root2 := t.TempDir()
	writeTestFile(t, filepath.Join(root2, ".gitignore"), "a\n")
	stubMaxGlobIgnoreTotalBytes(t, 1)
	if _, _, err := loadWholeIgnoreSet(t, root2); err == nil {
		t.Fatalf("loadIgnoreSet over a rule file against a 1-byte budget = nil error, want a refusal")
	}
	if collections != 0 {
		t.Fatalf("collected lines from a refused file %d times, want 0", collections)
	}

	// A blank-heavy file with one rule materializes only that rule's line.
	stubMaxGlobIgnoreTotalBytes(t, 1<<20)
	root3 := t.TempDir()
	blankHeavy := "# note\n\n" + strings.Repeat("\n", 4096) + "x.log\n" + strings.Repeat("\n", 4096)
	writeTestFile(t, filepath.Join(root3, ".gitignore"), blankHeavy)
	set3, _, err := loadWholeIgnoreSet(t, root3)
	if err != nil {
		t.Fatalf("loadIgnoreSet over a blank-heavy .gitignore with one rule: %v", err)
	}
	if collections != 1 {
		t.Fatalf("collected lines %d times, want 1", collections)
	}
	if len(set3.dirs) != 1 {
		t.Fatalf("retained %d matchers for one rule, want 1", len(set3.dirs))
	}
}

// TestLoadIgnoreSetDoesNotCacheUnreadablePaths pins that a path discovery could
// not read is not remembered. Remembering it would grow the call's dedupe map
// for a file that contributed nothing, and the map is meant to be bounded by
// the charge each remembered path carries. A missing rules file is instead
// retried by a later scope, which costs one failed open and no charge.
func TestLoadIgnoreSetDoesNotCacheUnreadablePaths(t *testing.T) {
	fsys := &openCountingFS{FS: fstest.MapFS{
		"a/keep.txt": &fstest.MapFile{Data: []byte("x")},
		"b/keep.txt": &fstest.MapFile{Data: []byte("x")},
	}, opens: map[string]int{}}
	scope := []ignoreScope{
		{prefix: ".", depth: 0, walk: true},
		{prefix: "a", depth: 0, walk: true},
		{prefix: "b", depth: 0, walk: true},
	}
	budget := newGlobBudget("glob")
	if _, err := loadIgnoreSet(t.Context(), fsys, nil, budget, scope); err != nil {
		t.Fatalf("loadIgnoreSet with no rules files present: %v", err)
	}
	if got := fsys.opens[".gitignore"]; got != 2 {
		t.Fatalf("the missing base .gitignore was opened %d times across two scopes, want 2: an unread path must not be remembered in the dedupe map", got)
	}
	if budget.ruleBytes != 0 {
		t.Fatalf("ruleBytes = %d after only failed reads, want 0: nothing was read or retained", budget.ruleBytes)
	}
}

// TestLoadIgnoreSetAcceptsRepetitionHeavyRulesUnderTheDefaultCap pins that a
// rules file is charged for what it is, not for an estimate of what its rules
// compile into: a few hundred counted-repetition rules, each a legitimate
// pattern, load and exclude their matches instead of refusing the search.
func TestLoadIgnoreSetAcceptsRepetitionHeavyRulesUnderTheDefaultCap(t *testing.T) {
	const rules = 600
	root := t.TempDir()
	writeRootGitignore(t, root, strings.Repeat("a{1000}\n", rules)+"keep.log\n")

	set, _, err := loadWholeIgnoreSet(t, root)
	if err != nil {
		t.Fatalf("loadIgnoreSet over %d repetition rules = %v, want no error", rules, err)
	}
	if !set.matches("keep.log", false) {
		t.Fatal("the rule after the repetition rules was not loaded")
	}
}

// TestRetainIgnoreFileSaturatesInsteadOfWrapping pins that a charge landing on
// an accumulator already near the top of int is refused rather than wrapping to
// a small number that slips under the budget.
func TestRetainIgnoreFileSaturatesInsteadOfWrapping(t *testing.T) {
	stubMaxGlobIgnoreTotalBytes(t, 1<<20)
	budget := newGlobBudget("glob")
	budget.ruleBytes = int(^uint(0) >> 1)
	err := budget.retainIgnoreFile(ignoreFileCost{rules: 1, source: 1})
	requireBudgetRefusal(t, err, "glob", budgetRulesTotal)
	if budget.ruleBytes <= 0 {
		t.Fatalf("ruleBytes = %d after saturation, want a positive saturated value rather than a wrap to a small number", budget.ruleBytes)
	}
	if budget.ruleBytes <= maxGlobIgnoreTotalBytes {
		t.Fatalf("ruleBytes = %d after an overflowing charge, want it above the budget of %d", budget.ruleBytes, maxGlobIgnoreTotalBytes)
	}
}

// stubMaxGlobIgnoreFileBytes lowers the per-file .gitignore byte cap for a
// test and restores it when the test ends.
func stubMaxGlobIgnoreFileBytes(t *testing.T, n int) {
	t.Helper()
	orig := maxGlobIgnoreFileBytes
	maxGlobIgnoreFileBytes = n
	t.Cleanup(func() { maxGlobIgnoreFileBytes = orig })
}

// stubMaxGlobIgnoreTotalBytes lowers the call-wide .gitignore retention
// budget for a test and restores it when the test ends.
func stubMaxGlobIgnoreTotalBytes(t *testing.T, n int) {
	t.Helper()
	orig := maxGlobIgnoreTotalBytes
	maxGlobIgnoreTotalBytes = n
	t.Cleanup(func() { maxGlobIgnoreTotalBytes = orig })
}

// nestedHugeScopeFixture builds a base holding one matchable file, a small
// subdirectory, and an oversized directory beneath that subdirectory. Reading
// the base or the subdirectory alone stays under the per-directory entry cap;
// descending into the oversized one does not.
func nestedHugeScopeFixture(t *testing.T, hugeFiles int) string {
	t.Helper()
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "top.go"), "x")
	sub := filepath.Join(root, "sub")
	huge := filepath.Join(sub, "huge")
	mkdirAll(t, huge)
	writeTestFile(t, filepath.Join(sub, "a.txt"), "x")
	for i := range hugeFiles {
		writeTestFile(t, filepath.Join(huge, fmt.Sprintf("f%02d.txt", i)), "x")
	}
	return root
}

// TestGlobIgnoreDiscoveryTreatsOnlyAStandaloneDoubleStarAsRecursive pins that
// the scope's recursion test matches doublestar's own rule rather than
// looking for the two characters anywhere in the pattern. Only a ** that is a
// whole path component crosses a separator; a ** embedded in a longer
// component behaves like a single star, and an escaped one or one inside a
// character class is not a wildcard at all. Treating any of those as
// recursive sends discovery through a subtree the glob can never reach, and
// one oversized directory down there then fails a call that could not have
// looked inside it.
//
// Each shape is asserted against the same fixture, so a failure names the
// pattern whose scope widened.
func TestGlobIgnoreDiscoveryTreatsOnlyAStandaloneDoubleStarAsRecursive(t *testing.T) {
	const hugeFiles = 20
	const entryCap = 10

	for _, pattern := range []string{
		`foo**bar.txt`, // ** inside a longer component: one star's reach
		`sub/\**.txt`,  // an escaped star beside a wildcard, not a **
		`sub/[**].txt`, // a character class that happens to contain stars
	} {
		t.Run(pattern, func(t *testing.T) {
			root := nestedHugeScopeFixture(t, hugeFiles)
			stubMaxGlobDirEntries(t, entryCap)

			_, _, err := NewLocalExecutionEnvironment(root).GlobWithExclusions(t.Context(), pattern, root, false)
			if budgetErr, refused := errors.AsType[*globBudgetError](err); refused {
				t.Fatalf("Glob(%q) = %v, want no refusal: %q holds no standalone ** component, so discovery must not walk the subtree beneath it", pattern, budgetErr, pattern)
			}
			if err != nil {
				t.Fatalf("Glob(%q) = %v, want no error", pattern, err)
			}
		})
	}
}

// TestNarrowIgnoreScopesSubsumesANestedScopeWithinReach pins that a bounded
// ancestor scope absorbs a nested one it already covers. Discovery walks each
// surviving scope in turn against one shared budget, so keeping a nested
// scope an ancestor's own reach already includes lists those directories
// twice and compiles their rules twice, for nothing.
func TestNarrowIgnoreScopesSubsumesANestedScopeWithinReach(t *testing.T) {
	// "." reaching two levels already covers "a" reaching one.
	got := narrowIgnoreScopes([]ignoreScope{{prefix: ".", depth: 2, walk: true}, {prefix: "a", depth: 1, walk: true}})
	if len(got) != 1 || got[0].prefix != "." || got[0].depth != 2 {
		t.Fatalf("narrowIgnoreScopes = %v, want just the base scope: its reach of 2 already covers \"a\" at depth 1", got)
	}

	// One level short: "a" reaches a level the base scope does not, so both stay.
	got = narrowIgnoreScopes([]ignoreScope{{prefix: ".", depth: 1, walk: true}, {prefix: "a", depth: 1, walk: true}})
	if len(got) != 2 {
		t.Fatalf("narrowIgnoreScopes = %v, want both scopes: the base reaches 1 level and \"a\" needs 2", got)
	}
}

// TestGlobIgnoreDiscoveryDoesNotListALiteralDirectoryPattern pins that a
// pattern with no glob metacharacter costs discovery no listing. Such a
// pattern names one exact path, which the glob resolves by stat'ing it — it
// never lists the directory holding it. Discovery listing that directory
// anyway is work the pattern's own walk would not do, so a large literal
// directory fails a call that could not have listed it.
//
// The rules that reach a literal candidate live in its ancestors, and the
// second assertion keeps that half honest: the ancestor .gitignore must still
// exclude, so this cannot be satisfied by loading no rules at all.
func TestGlobIgnoreDiscoveryDoesNotListALiteralDirectoryPattern(t *testing.T) {
	const hugeFiles = 20
	const entryCap = 10

	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	mkdirAll(t, sub)
	// A rules file beside the candidate, and enough entries that listing this
	// directory would trip the cap.
	writeTestFile(t, filepath.Join(sub, ".gitignore"), "hidden.txt\n")
	writeTestFile(t, filepath.Join(sub, "wanted.txt"), "x")
	writeTestFile(t, filepath.Join(sub, "hidden.txt"), "x")
	for i := range hugeFiles {
		writeTestFile(t, filepath.Join(sub, fmt.Sprintf("bulk%02d.txt", i)), "x")
	}
	stubMaxGlobDirEntries(t, entryCap)

	env := NewLocalExecutionEnvironment(root)
	matches, _, err := env.GlobWithExclusions(t.Context(), "sub/wanted.txt", root, false)
	if err != nil {
		t.Fatalf("Glob(\"sub/wanted.txt\") = %v, want the file and no error: the pattern names one path, so discovery must not list the directory holding it", err)
	}
	if len(matches) != 1 || !strings.HasSuffix(matches[0], "wanted.txt") {
		t.Fatalf("Glob(\"sub/wanted.txt\") = %v, want just wanted.txt", matches)
	}

	// The ancestor rules file is still read, without listing: the candidate it
	// excludes must not come back.
	hidden, _, err := env.GlobWithExclusions(t.Context(), "sub/hidden.txt", root, false)
	if err != nil {
		t.Fatalf("Glob(\"sub/hidden.txt\") = %v, want no error", err)
	}
	if len(hidden) != 0 {
		t.Fatalf("Glob(\"sub/hidden.txt\") = %v, want nothing: sub/.gitignore excludes it, so those rules were never loaded", hidden)
	}
}

// TestLoadIgnoreSetReadsEachRulesFileOnce pins that partially overlapping
// scopes do not read the same .gitignore twice. narrowIgnoreScopes drops a
// scope another fully covers, but two scopes can overlap without either
// covering the other, and a duplicate read compiles a second matcher, retains
// it, and charges its bytes again — enough to trip the rules budget on a brace
// pattern that is otherwise unremarkable.
//
// The base reaching one level and a nested prefix reaching one more overlap on
// "a" exactly, so a duplicate shows up as a doubled rule count.
func TestLoadIgnoreSetReadsEachRulesFileOnce(t *testing.T) {
	root := t.TempDir()
	deep := filepath.Join(root, "a", "b")
	mkdirAll(t, deep)
	for _, dir := range []string{root, filepath.Join(root, "a"), deep} {
		writeTestFile(t, filepath.Join(dir, ".gitignore"), "x.log\n")
	}

	budget := newGlobBudget("glob")
	fsys := boundedDirFS{FS: os.DirFS(root), budget: budget, ctx: t.Context()}
	scope := []ignoreScope{
		{prefix: ".", depth: 1, walk: true},
		{prefix: "a", depth: 1, walk: true},
	}
	set, err := loadIgnoreSet(t.Context(), fsys, nil, budget, scope)
	if err != nil {
		t.Fatalf("loadIgnoreSet over two overlapping scopes: %v", err)
	}

	seen := map[string]int{}
	for _, d := range set.dirs {
		seen[d.rel]++
	}
	for rel, n := range seen {
		if n != 1 {
			t.Fatalf("rules from %q retained %d times, want once: overlapping scopes read the same .gitignore twice", rel, n)
		}
	}
}

// TestRetainIgnoreFileChargesEachCost pins what one .gitignore read is billed
// for: a fixed charge plus the path's length for the dedupe map entry, a fixed
// charge per rule line, and the source it read. A file that compiles no rule is
// still charged for its path and source and nothing per rule.
func TestRetainIgnoreFileChargesEachCost(t *testing.T) {
	const total = 64 * 1024
	stubMaxGlobIgnoreTotalBytes(t, total)

	budget := newGlobBudget("glob")
	const source = 32
	const path = 12
	want := globIgnoreFileOverheadBytes + path + globIgnoreRuleBytes + source
	if err := budget.retainIgnoreFile(ignoreFileCost{path: path, rules: 1, source: source}); err != nil {
		t.Fatalf("retaining one rule in a %d-byte file against a budget of %d = %v, want nil", source, total, err)
	}
	if budget.ruleBytes != want {
		t.Fatalf("ruleBytes = %d after one rule, want %d", budget.ruleBytes, want)
	}

	ruleFree := newGlobBudget("glob")
	if err := ruleFree.retainIgnoreFile(ignoreFileCost{path: path, source: source}); err != nil {
		t.Fatalf("retaining a rule-free file of %d source bytes = %v, want nil", source, err)
	}
	if wantFree := globIgnoreFileOverheadBytes + path + source; ruleFree.ruleBytes != wantFree {
		t.Fatalf("ruleBytes = %d for a rule-free file, want %d (path and source, no rule charge)", ruleFree.ruleBytes, wantFree)
	}

	// Enough rule lines cross a budget their source alone would fit.
	many := newGlobBudget("glob")
	const rules = 64
	smallTotal := globIgnoreFileOverheadBytes + rules*globIgnoreRuleBytes - 1
	stubMaxGlobIgnoreTotalBytes(t, smallTotal)
	err := many.retainIgnoreFile(ignoreFileCost{rules: rules, source: rules})
	requireBudgetRefusal(t, err, "glob", budgetRulesTotal)
}

// TestCompiledIgnoreRulesMatchesGoGitignoreSkips pins the rule count the budget
// charges for a .gitignore's bytes. go-gitignore drops a line only when it is a
// comment in column zero or, after trimming spaces from both ends, is empty;
// every other line it tries to compile. The count is an UPPER BOUND on the
// retained patterns, not an exact match: a line whose generated regexp fails to
// compile (an unterminated character class, say) is still counted. Over-counting
// is the safe direction: it can refuse a call early but never under-charge one.
//
// The trailing check ties the bound to observable behavior rather than the
// library's internals: an ordinary rule excludes its path, while an
// uncompilable line still counts as the upper bound and excludes nothing.
func TestCompiledIgnoreRulesMatchesGoGitignoreSkips(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lines     []string
		wantRules int
	}{
		{"ordinary rules", []string{"a", "b"}, 2},
		{"blank lines", []string{"", "a", ""}, 1},
		{"space-only line", []string{"   ", "a"}, 1},
		{"comment in column zero", []string{"# note", "a"}, 1},
		{"indented comment still compiles", []string{"   # note"}, 1},
		{"negated rule", []string{"!keep", "a"}, 2},
		{"bare carriage return line", []string{"  \r", "a"}, 1},
		{"uncompilable pattern", []string{"["}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cost := compiledIgnoreRules([]byte(strings.Join(tc.lines, "\n")))
			if cost.rules != tc.wantRules {
				t.Fatalf("compiledIgnoreRules(%q) rules = %d, want %d", tc.lines, cost.rules, tc.wantRules)
			}
		})
	}

	lib := gitignore.CompileIgnoreLines(strings.Split("[\na\n", "\n")...)
	if !lib.MatchesPath("a") {
		t.Fatalf("go-gitignore did not exclude a path the ordinary rule beside an uncompilable line names; the counter's model of a rule line is wrong")
	}
	if lib.MatchesPath("keep") {
		t.Fatalf("go-gitignore excluded a path no compiled line names")
	}
}

// TestLoadIgnoreSetSkipsADotDirectoryAncestor pins that the ancestor read
// applies the dot-directory exclusion the subtree walk applies. IsDotPath
// drops every candidate underneath a dot-directory before a rule from one
// could apply, so reading such a rules file cannot change an answer — it only
// spends the rules budget, and it is the one asymmetry between the two halves
// of discovery that had no reason behind it.
//
// This is a separate concern from masking: masking is per path and set by
// policy, while this is the same dotfile convention the match filter uses.
func TestLoadIgnoreSetSkipsADotDirectoryAncestor(t *testing.T) {
	fsys := fstest.MapFS{
		".config/.gitignore":   &fstest.MapFile{Data: []byte("*.log\n")},
		".config/sub/keep.txt": &fstest.MapFile{Data: []byte("x")},
		".gitignore":           &fstest.MapFile{Data: []byte("root.log\n")},
	}

	set, err := loadIgnoreSet(t.Context(), fsys, nil, newGlobBudget("glob"), []ignoreScope{{prefix: ".config/sub", depth: 0, walk: true}})
	if err != nil {
		t.Fatalf("loadIgnoreSet scoped under a dot-directory: %v", err)
	}
	for _, d := range set.dirs {
		if d.rel == ".config" {
			t.Fatalf("retained rules from the dot-directory ancestor %q; every candidate below it is already dropped, so reading it only spends budget", d.rel)
		}
	}
}

// TestLoadIgnoreSetSkipsAScopeBeneathADotDirectory pins the mid-path half of
// the dot-directory exclusion: a scope like a/.config/sub sits beneath a
// dot-directory without naming one itself, so neither the basename ancestor
// check nor the walk's own d.Name() check fires. IsDotPath still drops every
// candidate beneath .config before a rule from inside could apply, so walking
// the scope and retaining its rules only spends the listing and rules budget
// for nothing — and a large enough subtree under it can refuse a glob whose
// answer is fixed (empty under the default exclusion) before it starts.
func TestLoadIgnoreSetSkipsAScopeBeneathADotDirectory(t *testing.T) {
	fsys := fstest.MapFS{
		"a/.config/sub/.gitignore": &fstest.MapFile{Data: []byte("*.log\n")},
		"a/.config/sub/keep.txt":   &fstest.MapFile{Data: []byte("x")},
		"a/keep2.txt":              &fstest.MapFile{Data: []byte("x")},
		".gitignore":               &fstest.MapFile{Data: []byte("root.log\n")},
	}

	budget := newGlobBudget("glob")
	set, err := loadIgnoreSet(t.Context(), fsys, nil, budget, []ignoreScope{{prefix: "a/.config/sub", depth: 0, walk: true}})
	if err != nil {
		t.Fatalf("loadIgnoreSet scoped beneath a dot-directory: %v", err)
	}
	for _, d := range set.dirs {
		if d.rel == "a/.config/sub" || d.rel == "a/.config" {
			t.Fatalf("collected rules from %q beneath a dot-directory; every candidate below it is already dropped, so reading them only spends budget", d.rel)
		}
	}
	if budget.listings != 0 {
		t.Fatalf("discovery spent %d listings walking beneath a dot-directory whose candidates are all dropped", budget.listings)
	}
}

// TestGlobAppliesRulesInsideAnEscapedMetacharacterDirectory pins the exclusion
// path for a pattern whose literal prefix contains an escaped metacharacter,
// so the directory it names is really called "*". The prefix has to reach that
// directory, or discovery reads rules only through its parent, misses the
// rules file inside it, and returns a path the caller asked to have excluded —
// a wrong answer rather than a refusal.
func TestGlobAppliesRulesInsideAnEscapedMetacharacterDirectory(t *testing.T) {
	root := t.TempDir()
	starred := filepath.Join(root, "a", "*")
	if err := os.MkdirAll(starred, 0o755); err != nil {
		t.Skipf("cannot create a directory named \"*\" on this platform: %v", err)
	}
	writeTestFile(t, filepath.Join(starred, ".gitignore"), "secret.txt\n")
	for _, name := range []string{"secret.txt", "target.txt"} {
		writeTestFile(t, filepath.Join(starred, name), "x")
	}

	env := NewLocalExecutionEnvironment(root)

	excluded, _, err := env.GlobWithExclusions(t.Context(), `a/\*/secret.txt`, root, false)
	if err != nil {
		t.Fatalf(`Glob("a/\*/secret.txt") = %v, want no error`, err)
	}
	if len(excluded) != 0 {
		t.Fatalf(`Glob("a/\*/secret.txt") = %v, want nothing: the .gitignore inside the directory named "*" excludes it, so those rules were never loaded`, excluded)
	}

	// The other half: the same shape must still match what is not excluded, so
	// this cannot be satisfied by matching nothing at all.
	kept, _, err := env.GlobWithExclusions(t.Context(), `a/\*/target.txt`, root, false)
	if err != nil {
		t.Fatalf(`Glob("a/\*/target.txt") = %v, want no error`, err)
	}
	if len(kept) != 1 {
		t.Fatalf(`Glob("a/\*/target.txt") = %v, want the one file`, kept)
	}
}

// TestGrepWalkListsEachDirectoryOnce proves the native grep pays one listing
// per searched directory: rule discovery rides the search walk, so a tree of
// N directories plus the base fits a listing budget of exactly N+1. The nested
// .gitignore proves the single walk still loads rules where they apply: the
// excluded file under dir03 is dropped while the same-named file in dir04
// stays findable, all inside the same exact budget.
func TestGrepWalkListsEachDirectoryOnce(t *testing.T) {
	root := t.TempDir()
	for i := range 6 {
		mkdirAll(t, filepath.Join(root, fmt.Sprintf("dir%02d", i)))
	}
	writeTestFile(t, filepath.Join(root, "dir03", ".gitignore"), "secret.txt\n")
	for _, dir := range []string{"dir03", "dir04"} {
		writeTestFile(t, filepath.Join(root, dir, "secret.txt"), "needle\n")
	}
	stubMaxGlobDirListings(t, 7)

	out, err := NewLocalExecutionEnvironment(root).grepNative(t.Context(), "needle", root, "", false, 100, "")
	if err != nil {
		t.Fatalf("grep over six directories with a listing budget of 7 = %v, want success: the walk lists each directory once", err)
	}
	if strings.Contains(out, "dir03/secret.txt") {
		t.Fatalf("grep matched the nested .gitignore's excluded file:\n%s", out)
	}
	if !strings.Contains(out, "dir04/secret.txt") {
		t.Fatalf("grep missed the same-named file outside the nested rule's reach:\n%s", out)
	}
}

func TestIgnoreSet_Matches(t *testing.T) {
	t.Parallel()
	pathEqualsDirFS := fstest.MapFS{
		"sub":            {Mode: os.ModeDir | 0o755},
		"sub/.gitignore": {Data: []byte("*.log\n")},
	}
	pathEqualsDirSet, err := loadIgnoreSet(t.Context(), pathEqualsDirFS, nil, newGlobBudget("glob"), wholeBaseIgnoreScope())
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name  string
		set   *ignoreSet
		path  string
		isDir bool
		want  bool
	}{
		// TestIgnoreSet_Matches_NilSet covers the nil-set path (line 99-100).
		{
			name: "nil set ignores file",
			set:  nil,
			path: "foo.txt",
			want: false,
		},
		{
			name:  "nil set ignores directory",
			set:   nil,
			path:  "foo/",
			isDir: true,
			want:  false,
		},
		// TestIgnoreSet_Matches_DotDir covers matching with rel == "." (line 106-107).
		{
			name: "root pattern ignores matching file",
			set:  loadIgnoreSetFromLines(t, ".", "*.tmp"),
			path: "file.tmp",
			want: true,
		},
		{
			name: "root pattern keeps non-matching file",
			set:  loadIgnoreSetFromLines(t, ".", "*.tmp"),
			path: "file.go",
			want: false,
		},
		// TestIgnoreSet_Matches_PathEqualsDir covers relPath == id.rel (line 108-109).
		// "sub" == id.rel, so rel becomes "." — "*.log" won't match "."
		{
			name: "directory's own path is not ignored",
			set:  pathEqualsDirSet,
			path: "sub",
			want: false,
		},
		// sub/file.log should be ignored because rel becomes "file.log"
		{
			name: "file under directory matches its rules",
			set:  pathEqualsDirSet,
			path: "sub/file.log",
			want: true,
		},
		// TestIgnoreSet_Matches_PrefixMatch covers the prefix match path (line 110-111).
		{
			name:  "path under directory matches directory-only rule",
			set:   loadIgnoreSetFromLines(t, "sub", "build/"),
			path:  "sub/build/",
			isDir: true,
			want:  true,
		},
		{
			name: "path under directory matches its rule",
			set:  loadIgnoreSetFromLines(t, "sub", "build/"),
			path: "sub/build/out.txt",
			want: true,
		},
		// TestIgnoreSet_Matches_DefaultContinue covers the default-continue path
		// (line 112-113) where relPath doesn't match any dir prefix.
		{
			name: "unrelated path is kept",
			set:  loadIgnoreSetFromLines(t, "sub", "*.log"),
			path: "other/file.txt",
			want: false,
		},
		// TestIgnoreSet_Matches_IsDir covers the isDir trailing-slash append (line 115-116).
		{
			name:  "directory matches trailing-slash pattern",
			set:   loadIgnoreSetFromLines(t, ".", "node_modules/"),
			path:  "node_modules",
			isDir: true,
			want:  true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.set.matches(tc.path, tc.isDir); got != tc.want {
				t.Fatalf("matches(%q, isDir=%t) = %v, want %v", tc.path, tc.isDir, got, tc.want)
			}
		})
	}
}

// TestIsDotPath covers the IsDotPath function (lines 139-146).
func TestIsDotPath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		path string
		want bool
	}{
		{"foo.txt", false},
		{".git", true},
		{"foo/bar.txt", false},
		{"foo/.hidden", true},
		{".claude/worktrees", true},
		{"./foo", false},
		{"", false},
	}
	for _, tc := range tests {
		if got := IsDotPath(tc.path); got != tc.want {
			t.Errorf("IsDotPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

// A skipped directory's rules are not loaded.
func TestLoadIgnoreSet_SkipsDirectories(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{
		".gitignore":        {Data: []byte("*.tmp\n")},
		"kept/.gitignore":   {Data: []byte("*.log\n")},
		"skipme/.gitignore": {Data: []byte("*.log\n")},
	}
	set, err := loadIgnoreSet(t.Context(), fsys, func(relPath string) bool {
		return relPath == "skipme"
	}, newGlobBudget("glob"), wholeBaseIgnoreScope())
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{"test.tmp": true, "kept/a.log": true, "skipme/a.log": false} {
		if got := set.matches(path, false); got != want {
			t.Errorf("%s ignored = %t, want %t", path, got, want)
		}
	}
}

// A line that is only a negation mark has no pattern, so it changes nothing.
func TestIgnoreSet_Matches_BareNegation(t *testing.T) {
	t.Parallel()
	set := loadIgnoreSetFromLines(t, ".", "*.tmp", "!")
	if !set.matches("a.tmp", false) || set.matches("a.txt", false) {
		t.Fatalf("after a bare negation: a.tmp ignored = %t, a.txt ignored = %t, want true and false", set.matches("a.tmp", false), set.matches("a.txt", false))
	}
}

// loadIgnoreSetFromLines builds an in-memory filesystem with a .gitignore
// in the given directory and returns the loaded ignoreSet.
func loadIgnoreSetFromLines(t *testing.T, dir string, lines ...string) *ignoreSet {
	t.Helper()
	var sb strings.Builder
	for _, l := range lines {
		sb.WriteString(l)
		sb.WriteByte('\n')
	}
	content := sb.String()
	path := ".gitignore"
	if dir != "." {
		path = dir + "/.gitignore"
	}
	fsys := fstest.MapFS{
		path: {Data: []byte(content)},
	}
	set, err := loadIgnoreSet(t.Context(), fsys, nil, newGlobBudget("glob"), wholeBaseIgnoreScope())
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// TestIgnoreMatcherCacheReusesACompiledMatcher covers the lifetime change the
// cache exists for: an operation over a tree another operation already read
// compiles no rules file again, and the reused matchers answer exactly as the
// freshly compiled ones did.
func TestIgnoreMatcherCacheReusesACompiledMatcher(t *testing.T) {
	fsys := fstest.MapFS{
		".gitignore":     {Data: []byte("*.log\n!keep.log\n")},
		"sub/.gitignore": {Data: []byte("*.tmp\n")},
		"sub/a.log":      {Data: []byte("x")},
		"sub/a.tmp":      {Data: []byte("x")},
		"keep.log":       {Data: []byte("x")},
		"a.go":           {Data: []byte("x")},
	}
	count, _ := countEntryPointCompiles(t)
	cache := newIgnoreMatcherCache()

	first, err := loadIgnoreSetCached(t.Context(), fsys, nil, newGlobBudget("glob"), wholeBaseIgnoreScope(), "", cache)
	if err != nil {
		t.Fatal(err)
	}
	if count() != 2 {
		t.Fatalf("compiles = %d after the first call, want 2: one per rules file", count())
	}

	second, err := loadIgnoreSetCached(t.Context(), fsys, nil, newGlobBudget("glob"), wholeBaseIgnoreScope(), "", cache)
	if err != nil {
		t.Fatal(err)
	}
	if count() != 2 {
		t.Fatalf("compiles = %d after the second call, want 2 unchanged: the cache recompiled a rules file whose size and mtime had not changed", count())
	}

	probes := []struct {
		path  string
		isDir bool
	}{
		{"sub/a.log", false},
		{"sub/a.tmp", false},
		{"keep.log", false},
		{"a.go", false},
		{"sub", true},
	}
	for _, p := range probes {
		if got, want := second.matches(p.path, p.isDir), first.matches(p.path, p.isDir); got != want {
			t.Fatalf("cached matches(%q, dir=%v) = %v, want %v: the reused matcher answered differently from the one it replaced", p.path, p.isDir, got, want)
		}
	}
	if !second.matches("sub/a.log", false) {
		t.Fatal("the cached set does not ignore sub/a.log, so reusing it lost the rules rather than the compile")
	}
	if second.matches("keep.log", false) {
		t.Fatal("the cached set ignores keep.log, so reusing it dropped the negation")
	}
}

// TestIgnoreMatcherCacheRecompilesOnAChangedRulesFile pins the staleness bound:
// a rules file that gained a rule, or was rewritten to the same byte count at a
// newer mtime, is recompiled rather than served from the cache.
func TestIgnoreMatcherCacheRecompilesOnAChangedRulesFile(t *testing.T) {
	base := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		data    string
		modTime time.Time
	}{
		{name: "appended rule", data: "*.log\n*.tmp\n", modTime: base},
		{name: "rewritten at the same size", data: "*.bak\n", modTime: base.Add(2 * time.Second)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			old := fstest.MapFS{
				".gitignore": {Data: []byte("*.log\n"), ModTime: base},
				"a.log":      {Data: []byte("x")},
				"a.tmp":      {Data: []byte("x")},
				"a.bak":      {Data: []byte("x")},
			}
			count, _ := countEntryPointCompiles(t)
			cache := newIgnoreMatcherCache()
			set, err := loadIgnoreSetCached(t.Context(), old, nil, newGlobBudget("glob"), wholeBaseIgnoreScope(), "", cache)
			if err != nil {
				t.Fatal(err)
			}
			if !set.matches("a.log", false) {
				t.Fatal("the first pass does not ignore a.log, so the rules file was not read")
			}

			changed := fstest.MapFS{
				".gitignore": {Data: []byte(tc.data), ModTime: tc.modTime},
				"a.log":      {Data: []byte("x")},
				"a.tmp":      {Data: []byte("x")},
				"a.bak":      {Data: []byte("x")},
			}
			set, err = loadIgnoreSetCached(t.Context(), changed, nil, newGlobBudget("glob"), wholeBaseIgnoreScope(), "", cache)
			if err != nil {
				t.Fatal(err)
			}
			if count() != 2 {
				t.Fatalf("compiles = %d after the rules file changed, want 2: the cache served a matcher built from the old bytes", count())
			}
			if tc.name == "appended rule" {
				if !set.matches("a.tmp", false) {
					t.Fatal("a.tmp is not ignored after the rules file gained *.tmp, so the appended rule was lost")
				}
			} else {
				if !set.matches("a.bak", false) {
					t.Fatal("a.bak is not ignored after the rules file was rewritten, so the same-size rewrite was not recompiled")
				}
				if set.matches("a.log", false) {
					t.Fatal("a.log is still ignored after the rules file dropped *.log, so the old matcher was reused")
				}
			}
		})
	}
}

// TestIgnoreMatcherCacheKeepsIgnoreSemanticsIdentical compares a cached pass
// with an uncached one over the shapes that make ignore handling subtle: a
// nested rules file that overrides its parent, a negation inside one file, a
// directory-only rule, and a path outside every rules file's reach.
func TestIgnoreMatcherCacheKeepsIgnoreSemanticsIdentical(t *testing.T) {
	fsys := fstest.MapFS{
		".gitignore":        {Data: []byte("*.log\n!important.log\nbuild/\n")},
		"sub/.gitignore":    {Data: []byte("!keep.log\n*.gen.go\n")},
		"sub/a.log":         {Data: []byte("x")},
		"sub/keep.log":      {Data: []byte("x")},
		"sub/a.gen.go":      {Data: []byte("x")},
		"sub/a.go":          {Data: []byte("x")},
		"build/out.bin":     {Data: []byte("x")},
		"important.log":     {Data: []byte("x")},
		"other/untouched.y": {Data: []byte("x")},
	}
	probes := []struct {
		path  string
		isDir bool
	}{
		{"sub/a.log", false},
		{"sub/keep.log", false},
		{"sub/a.gen.go", false},
		{"sub/a.go", false},
		{"build", true},
		{"build/out.bin", false},
		{"important.log", false},
		{"other/untouched.y", false},
	}
	cache := newIgnoreMatcherCache()
	uncached := make([]bool, len(probes))
	for pass := range 2 {
		set, err := func() (*ignoreSet, error) {
			if pass == 0 {
				return loadIgnoreSet(t.Context(), fsys, nil, newGlobBudget("glob"), wholeBaseIgnoreScope())
			}
			return loadIgnoreSetCached(t.Context(), fsys, nil, newGlobBudget("glob"), wholeBaseIgnoreScope(), "", cache)
		}()
		if err != nil {
			t.Fatal(err)
		}
		for i, p := range probes {
			got := set.matches(p.path, p.isDir)
			if pass == 0 {
				uncached[i] = got
				continue
			}
			if got != uncached[i] {
				t.Fatalf("cached matches(%q, dir=%v) = %v, want %v from the uncached pass: the cache changed ignore semantics", p.path, p.isDir, got, uncached[i])
			}
		}
	}
	if !slices.Contains(uncached, true) || !slices.Contains(uncached, false) {
		t.Fatalf("uncached answers = %v, want both true and false so the comparison exercises ignoring and keeping", uncached)
	}
}

// TestIgnoreMatcherCacheChargesAHitWhatTheReadPaid pins the budget interaction:
// a cache hit is charged exactly what the read that populated it paid, so a
// repeated operation spends the same rules budget as the first one.
func TestIgnoreMatcherCacheChargesAHitWhatTheReadPaid(t *testing.T) {
	fsys := fstest.MapFS{
		".gitignore":     {Data: []byte("# a comment\n*.log\n\n*.tmp\n")},
		"sub/.gitignore": {Data: []byte("build/\n")},
		"a.log":          {Data: []byte("x")},
	}
	cache := newIgnoreMatcherCache()
	firstBudget := newGlobBudget("glob")
	if _, err := loadIgnoreSetCached(t.Context(), fsys, nil, firstBudget, wholeBaseIgnoreScope(), "", cache); err != nil {
		t.Fatal(err)
	}
	hitBudget := newGlobBudget("glob")
	if _, err := loadIgnoreSetCached(t.Context(), fsys, nil, hitBudget, wholeBaseIgnoreScope(), "", cache); err != nil {
		t.Fatal(err)
	}
	if firstBudget.ruleBytes == 0 {
		t.Fatal("ruleBytes = 0 after reading two rules files, want a charge")
	}
	if hitBudget.ruleBytes != firstBudget.ruleBytes {
		t.Fatalf("ruleBytes = %d on a cache hit, want %d as the reading call paid: the hit skipped part of the charge, so repeating an operation could buy rules the budget refuses", hitBudget.ruleBytes, firstBudget.ruleBytes)
	}
}

// TestIgnoreMatcherCacheStillRefusesAHitWhenTheBudgetIsSpent pins the other
// half of that interaction: a hit whose charge would cross the call-wide rules
// budget is refused, not served. Without it a session could re-read a huge
// rules file any number of times for free.
func TestIgnoreMatcherCacheStillRefusesAHitWhenTheBudgetIsSpent(t *testing.T) {
	fsys := fstest.MapFS{
		".gitignore": {Data: []byte("*.log\n")},
		"a.log":      {Data: []byte("x")},
	}
	cache := newIgnoreMatcherCache()
	if _, err := loadIgnoreSetCached(t.Context(), fsys, nil, newGlobBudget("glob"), wholeBaseIgnoreScope(), "", cache); err != nil {
		t.Fatal(err)
	}
	count, _ := countEntryPointCompiles(t)
	stubMaxGlobIgnoreTotalBytes(t, 1)
	set, err := loadIgnoreSetCached(t.Context(), fsys, nil, newGlobBudget("glob"), wholeBaseIgnoreScope(), "", cache)
	if err == nil {
		t.Fatalf("no error with the rules budget at 1 byte and a warm cache, want a refusal: the hit bought the matcher for free (set has %d dirs)", len(set.dirs))
	}
	var budgetErr *globBudgetError
	if !errors.As(err, &budgetErr) {
		t.Fatalf("error = %v, want a *globBudgetError", err)
	}
	if budgetErr.kind != budgetRulesTotal {
		t.Fatalf("globBudgetError.kind = %v, want budgetRulesTotal", budgetErr.kind)
	}
	if count() != 0 {
		t.Fatalf("compiles = %d while refusing a hit, want 0: the refusal should come from the charge, not from a recompile", count())
	}
}

// TestIgnoreMatcherCacheIsNilSafe covers a nil environment, which answers a nil
// cache, and a nil cache, which drops a store and misses a lookup, so a search
// handed no cache still reads and compiles its rules.
func TestIgnoreMatcherCacheIsNilSafe(t *testing.T) {
	t.Parallel()
	if cache := (*LocalExecutionEnvironment)(nil).ignoreMatcherCacheFor(); cache != nil {
		t.Fatal("a nil environment answered a cache, want nil so its callers read rules uncached")
	}
	var c *ignoreMatcherCache
	c.store("", ".gitignore", ignoreMatcherEntry{})
	if _, ok := c.lookup("", ".gitignore", 0, time.Time{}); ok {
		t.Fatal("a nil cache answered a hit")
	}
	fsys := fstest.MapFS{
		".gitignore": {Data: []byte("*.log\n")},
	}
	if _, err := loadIgnoreSetCached(t.Context(), fsys, nil, newGlobBudget("glob"), wholeBaseIgnoreScope(), "", nil); err != nil {
		t.Fatalf("loadIgnoreSetCached with a nil cache: %v", err)
	}
}

// countEntryPointCompiles swaps the matcher compile seam for the duration of a
// test, returning a function that reports how many compiles have happened so
// far and a reset for measuring one call at a time.
func countEntryPointCompiles(t *testing.T) (count func() int, reset func()) {
	t.Helper()
	n := 0
	orig := compileIgnoreLines
	compileIgnoreLines = func(lines ...string) *gitignore.GitIgnore {
		n++
		return orig(lines...)
	}
	t.Cleanup(func() { compileIgnoreLines = orig })
	return func() int { return n }, func() { n = 0 }
}

// writeEntryPointIgnoreTree lays down a tree with a root rules file, a nested
// one carrying a negation, and files the rules select and spare.
func writeEntryPointIgnoreTree(t *testing.T) (root string) {
	t.Helper()
	root = t.TempDir()
	dirs := []string{"sub", "build"}
	for _, d := range dirs {
		mkdirAll(t, filepath.Join(root, d))
	}
	files := map[string]string{
		".gitignore":     "*.log\n!important.log\nbuild/\n",
		"sub/.gitignore": "*.tmp\n",
		"a.go":           "package a\n",
		"a.log":          "log\n",
		"important.log":  "keep\n",
		"sub/b.go":       "package b\n",
		"sub/b.log":      "log\n",
		"sub/b.tmp":      "tmp\n",
		"build/out.bin":  "bin\n",
		"keep.txt":       "keep\n",
	}
	for name, body := range files {
		writeTestFile(t, filepath.Join(root, name), body)
	}
	return root
}

// TestGlobReusesIgnoreMatchersAcrossCalls is the test the review asked for: two
// identical env.Glob calls on one environment, the second of which must compile
// nothing. It goes through the exported entry point rather than the helper,
// because the helper is handed a cache directly and therefore passed while no
// production call site passed one.
//
// It is not parallel: it counts compiles by swapping the package-level
// compileIgnoreLines seam, and a swap is only sound in the sequential phase.
func TestGlobReusesIgnoreMatchersAcrossCalls(t *testing.T) {
	root := writeEntryPointIgnoreTree(t)
	env := NewLocalExecutionEnvironment(root)
	count, reset := countEntryPointCompiles(t)

	glob := func() []string {
		matches, err := env.Glob(t.Context(), "**/*", "")
		if err != nil {
			t.Fatalf("Glob: %v", err)
		}
		return matches
	}
	first := glob()
	if firstCompiles := count(); firstCompiles == 0 {
		t.Fatal("the first env.Glob compiled no rules file, so the tree has no rules to cache and this test proves nothing")
	}
	reset()
	second := glob()
	if got := count(); got != 0 {
		t.Fatalf("the second env.Glob compiled %d rules file(s), want 0: the environment's cache is not reaching Glob's ignore load", got)
	}
	if !slices.Equal(first, second) {
		t.Fatalf("the two calls returned different results, so the cached matchers changed what is matched:\nfirst  = %v\nsecond = %v", first, second)
	}
	if slices.ContainsFunc(second, func(p string) bool { return filepath.Base(p) == "a.log" }) {
		t.Fatalf("an ignored file survived the cached pass: %v", second)
	}
	if !slices.ContainsFunc(second, func(p string) bool { return filepath.Base(p) == "important.log" }) {
		t.Fatalf("the negated file is missing from the cached pass: %v", second)
	}
}

// TestGrepReusesIgnoreMatchersAcrossCalls is the same assertion for grep, through
// the exported env.Grep. grep hands the search to ripgrep when ripgrep is
// installed, and that subprocess does its own ignore handling, so the test makes
// rg "absent" through the execLookPath seam to force the native walk — the arm
// that reads rules through grepTreeWalk. It is not parallel for that reason.
func TestGrepReusesIgnoreMatchersAcrossCalls(t *testing.T) {
	root := writeEntryPointIgnoreTree(t)
	env := NewLocalExecutionEnvironment(root)
	count, reset := countEntryPointCompiles(t)
	origLookPath := execLookPath
	execLookPath = func(string) (string, error) { return "", errors.New("no rg: force the native walk") }
	t.Cleanup(func() { execLookPath = origLookPath })

	grep := func() string {
		out, err := env.Grep(t.Context(), "log", root, "", false, 100, "files_with_matches")
		if err != nil {
			t.Fatalf("Grep: %v", err)
		}
		return out
	}
	first := grep()
	if firstCompiles := count(); firstCompiles == 0 {
		t.Fatal("the first env.Grep compiled no rules file, so this test proves nothing")
	}
	reset()
	second := grep()
	if got := count(); got != 0 {
		t.Fatalf("the second env.Grep compiled %d rules file(s), want 0: the environment's cache is not reaching grep's ignore load", got)
	}
	if first != second {
		t.Fatalf("the two grep calls disagreed:\nfirst  = %q\nsecond = %q", first, second)
	}
}

// TestGrepExclusionCountReusesIgnoreMatchers covers the second grep entry point,
// countNativeExcluded, which the rg arm calls to disclose what the default rules
// skipped. It builds its own grepTreeWalk, so it needs its own wiring.
// Not parallel, for the same compileIgnoreLines seam reason.
func TestGrepExclusionCountReusesIgnoreMatchers(t *testing.T) {
	root := writeEntryPointIgnoreTree(t)
	env := NewLocalExecutionEnvironment(root)
	count, reset := countEntryPointCompiles(t)

	excluded := func() int {
		n, err := env.countNativeExcluded(t.Context(), root, nil)
		if err != nil {
			t.Fatalf("countNativeExcluded: %v", err)
		}
		return n
	}
	first := excluded()
	if firstCompiles := count(); firstCompiles == 0 {
		t.Fatal("the first countNativeExcluded compiled no rules file, so this test proves nothing")
	}
	reset()
	second := excluded()
	if got := count(); got != 0 {
		t.Fatalf("the second countNativeExcluded compiled %d rules file(s), want 0: the environment's cache is not reaching the exclusion count's ignore load", got)
	}
	if first != second {
		t.Fatalf("the two exclusion counts disagreed: %d then %d", first, second)
	}
	if first == 0 {
		t.Fatal("countNativeExcluded reported nothing excluded, so the tree gave it nothing to count and this test proves nothing")
	}
}

// TestIgnoreMatcherCacheSeparatesTwoBasesWithIdenticalTimestamps pins the key:
// one environment, two bases, each with a .gitignore of the SAME size and the
// same modification time but different rules. Each call must get its own
// directory's rules. A cache keyed on the base-relative path serves the first
// directory's matcher to the second call and silently hides the wrong files.
func TestIgnoreMatcherCacheSeparatesTwoBasesWithIdenticalTimestamps(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	stamp := timeStamp(t)
	// Same byte count, same mtime, different rules.
	const firstRules = "*.aaa\n"
	const secondRules = "*.bbb\n"
	if len(firstRules) != len(secondRules) {
		t.Fatalf("the two rule files differ in length (%d vs %d), so this test cannot prove the key distinguishes them by path alone", len(firstRules), len(secondRules))
	}
	for _, d := range []struct{ name, rules string }{{"alpha", firstRules}, {"beta", secondRules}} {
		dir := filepath.Join(root, d.name)
		mkdirAll(t, dir)
		gi := filepath.Join(dir, ".gitignore")
		writeTestFile(t, gi, d.rules)
		if err := os.Chtimes(gi, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"x.aaa", "x.bbb", "x.go"} {
			writeTestFile(t, filepath.Join(dir, f), "x")
		}
	}

	env := NewLocalExecutionEnvironment(root)
	names := func(base string) []string {
		matches, _, err := env.GlobWithBudget(t.Context(), "**/*", base, false, NewGlobBudget())
		if err != nil {
			t.Fatalf("GlobWithBudget(%s): %v", base, err)
		}
		out := make([]string, 0, len(matches))
		for _, m := range matches {
			out = append(out, filepath.Base(m))
		}
		return out
	}
	alphaFirst := names(filepath.Join(root, "alpha"))
	if slices.Contains(alphaFirst, "x.aaa") {
		t.Fatalf("the alpha base did not apply its own *.aaa rule: %v", alphaFirst)
	}
	beta := names(filepath.Join(root, "beta"))
	if slices.Contains(beta, "x.bbb") {
		t.Fatalf("the beta base applied *.bbb, so its own rules were not read: %v", beta)
	}
	// beta's rules are *.bbb, so aaa must be VISIBLE there. Its absence is what
	// a leaked matcher looks like: alpha's *.aaa rule applied to beta's files.
	if !slices.Contains(beta, "x.aaa") {
		t.Fatalf("the beta base did not report x.aaa, so it applied alpha's *.aaa rule: the cache served alpha's matcher to beta, whose .gitignore has the same size and mtime but different rules: %v", beta)
	}
}

// timeStamp returns one modification time both rules files are set to.
func timeStamp(t *testing.T) (stamp time.Time) {
	t.Helper()
	probe := filepath.Join(t.TempDir(), "stamp")
	writeTestFile(t, probe, "x")
	info, err := os.Stat(probe)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime().Truncate(time.Second)
}

// TestIgnoreMatcherCacheDropsEverythingAtTheRetentionBound pins the ceiling the
// cache has to have: it accumulates every rules file an environment has ever
// searched, including files since deleted, so its retained total must not grow
// without limit. It is not enough to stop caching, either — the entries already
// held have to go, or a session that passed the bound once would sit just under
// it forever.
func TestIgnoreMatcherCacheDropsEverythingAtTheRetentionBound(t *testing.T) {
	// One entry's real charge, measured rather than assumed, so the stub bound
	// below means "exactly two rules files' worth" whatever the accounting is.
	fsys := fstest.MapFS{
		".gitignore": {Data: []byte("*.log\n")},
		"a.log":      {Data: []byte("x")},
		"a.go":       {Data: []byte("x")},
	}
	cost := ignoreFileCost{path: len(".gitignore"), rules: 1, source: len("*.log\n")}
	stubMaxGlobIgnoreTotalBytes(t, 2*cost.charge())
	cache := newIgnoreMatcherCache()
	if _, err := loadIgnoreSetCached(t.Context(), fsys, nil, newGlobBudget("glob"), wholeBaseIgnoreScope(), "", cache); err != nil {
		t.Fatal(err)
	}
	if len(cache.entries) != 1 {
		t.Fatalf("cache holds %d entries after one search, want 1: this test proves nothing unless the entry under the bound is retained", len(cache.entries))
	}
	count, reset := countEntryPointCompiles(t)
	if _, err := loadIgnoreSetCached(t.Context(), fsys, nil, newGlobBudget("glob"), wholeBaseIgnoreScope(), "", cache); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatalf("a repeated search of the same tree under the bound compiled %d rules file(s), want 0: the ceiling must not defeat reuse below it", count())
	}
	// Distinct roots give the same rules file three distinct keys, which is how
	// one environment accumulating many trees is modeled here. The second fills
	// the bound exactly; the third crosses it, and crossing is what must drop the
	// map — leaving only the entry that crossed, so the tree it names still hits.
	read := func(root string) {
		t.Helper()
		if _, err := loadIgnoreSetCached(t.Context(), fsys, nil, newGlobBudget("glob"), wholeBaseIgnoreScope(), root, cache); err != nil {
			t.Fatalf("loadIgnoreSetCached(%q): %v", root, err)
		}
	}
	read("/two")
	if len(cache.entries) != 2 {
		t.Fatalf("cache holds %d entries at the bound, want 2: a store that exactly reaches the bound must not evict", len(cache.entries))
	}
	read("/three")
	if len(cache.entries) != 1 {
		t.Fatalf("cache holds %d entries after crossing the bound, want 1: the retained total passed maxGlobIgnoreTotalBytes and the earlier trees' matchers were not released", len(cache.entries))
	}
	if _, ok := cache.entries[ignoreCacheKey("/three", ".gitignore")]; !ok {
		t.Fatalf("the entry that crossed the bound is not the one retained: cache holds %d entries, none of them %q", len(cache.entries), ignoreCacheKey("/three", ".gitignore"))
	}
	// The clear is a ceiling, not a switch: the tree that is now cached still
	// hits, so the next search recompiles nothing.
	reset()
	read("/three")
	if count() != 0 {
		t.Fatalf("a search of the tree cached by the evicting store compiled %d rules file(s), want 0: the clear must not stop the cache from working", count())
	}
}

// capThenStallFile supplies exactly its configured bytes, then blocks forever —
// the shape that makes a reader's own sentinel peek past its limit stall.
type capThenStallFile struct {
	remaining int
	blocked   chan struct{}
}

func (f *capThenStallFile) Read(p []byte) (int, error) {
	if f.remaining > 0 {
		n := min(len(p), f.remaining)
		for i := range p[:n] {
			p[i] = 'a'
		}
		f.remaining -= n
		return n, nil
	}
	<-f.blocked
	return 0, io.EOF
}

func (f *capThenStallFile) Close() error               { return nil }
func (f *capThenStallFile) Stat() (fs.FileInfo, error) { return capThenStallInfo{}, nil }

type capThenStallInfo struct{}

func (capThenStallInfo) Name() string       { return ".gitignore" }
func (capThenStallInfo) Size() int64        { return 0 }
func (capThenStallInfo) Mode() fs.FileMode  { return 0o644 }
func (capThenStallInfo) ModTime() time.Time { return time.Time{} }
func (capThenStallInfo) IsDir() bool        { return false }
func (capThenStallInfo) Sys() any           { return nil }

type capThenStallFS struct{ f *capThenStallFile }

func (s capThenStallFS) Open(string) (fs.File, error) { return s.f, nil }

// The cap+1 byte proves overflow. Peeking again would stall and turn the
// budget refusal into an unreadable file.
func TestReadIgnoreFileRefusesAnOverCapStallingStream(t *testing.T) {
	// Not parallel: shrinks maxGlobIgnoreFileBytes and grepReadStallTimeout.
	stubMaxGlobIgnoreFileBytes(t, 8)
	testswap.Swap(t, &grepReadStallTimeout, 50*time.Millisecond)

	f := &capThenStallFile{remaining: maxGlobIgnoreFileBytes + 1, blocked: make(chan struct{})}
	t.Cleanup(func() { close(f.blocked) })

	type result struct {
		read bool
		err  error
	}
	done := make(chan result, 1)
	go func() {
		_, read, _, err := readIgnoreFile(context.Background(), capThenStallFS{f: f}, ".gitignore", newGlobBudget("grep"))
		done <- result{read, err}
	}()
	select {
	case res := <-done:
		if res.err == nil {
			t.Fatalf("an over-cap ignore file that stalls at the cap returned no error (read=%v), want the over-cap budget refusal", res.read)
		}
		if _, ok := errors.AsType[*globBudgetError](res.err); !ok {
			t.Fatalf("over-cap ignore file err = %v, want a *globBudgetError", res.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("readIgnoreFile on an over-cap stalling stream never returned: the second sentinel read stalled")
	}
}

// A cancelled read must return before it waits for any pipe data.
func TestReadIgnoreFileBytesObservesCancellation(t *testing.T) {
	t.Parallel()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pr.Close() }()
	defer func() { _ = pw.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := &grepCtxFile{File: pr, ctx: ctx}
	if _, err := readIgnoreFileBytes(f, 1024); !errors.Is(err, context.Canceled) {
		t.Fatalf("readIgnoreFileBytes(cancelled) = %v, want context.Canceled", err)
	}
}

// globBenchTree writes the working tree these benchmarks search: 20 packages
// of 5 subdirectories, a rules file at the root and in every fourth package,
// ignored files and directories among the sources, and a dot-directory holding
// a second copy of the layout, the way a scratch checkout does. No rule names
// the dot-directory, so only its leading dot keeps ignore discovery out of it.
// The tree is fixed, so the counts the benchmarks report compare across
// checkouts.
func globBenchTree(b *testing.B) (root string) {
	b.Helper()
	root = b.TempDir()
	write := func(rel, data string) {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	// The root rules are all literal, so every path is tested by string scans.
	// One negation or character class sends its whole file to the regex
	// matcher, so those sit in the package files, which few paths reach.
	write(".gitignore", "/out\ncache/\nvendored\n*.log\nreports/*\n")
	for p := range 20 {
		pkg := fmt.Sprintf("pkg%02d", p)
		if p%4 == 0 {
			write(pkg+"/.gitignore", "*.tmp\n/generated/\n*.py[co]\n!keep.tmp\n")
		}
		write(pkg+"/cache/entry.bin", "")
		write(pkg+"/generated/types.go", "")
		for d := range 5 {
			dir := fmt.Sprintf("%s/sub%d", pkg, d)
			for _, name := range []string{"a.go", "b.go", "c.md", "d.txt", "e.tmp", "f.pyc", "g.log", "keep.tmp"} {
				write(dir+"/"+name, "")
			}
			write(".scratch/"+dir+"/a.go", "")
		}
	}
	return root
}

// BenchmarkGlobBraceExpansion measures one brace-expanded glob that expands
// to two recursive patterns under one prefix, which is the shape the shared
// walk collapses into a single traversal. It reports the directory listings the
// call charged its budget, next to the wall time, because the listing count is
// what sharing the walk moves and, unlike the wall time, it does not move with
// host load.
func BenchmarkGlobBraceExpansion(b *testing.B) {
	root := globBenchTree(b)
	env := NewLocalExecutionEnvironment(root)
	const pattern = "pkg00/**/*.{go,md}"
	reportListings := func(b *testing.B, budget *GlobBudget, matches int) {
		b.Helper()
		if matches == 0 {
			b.Fatalf("expected matches under %s", pattern)
		}
		if at := budget.TruncatedAt(); at != 0 {
			b.Fatalf("call was truncated at budget %d, so its listing count is a floor rather than the walk's cost", at)
		}
		b.ReportMetric(float64(budget.listings), "listings/op")
		// Both arms must report the same value here: the shared walk changes
		// what is traversed, never what is found.
		b.ReportMetric(float64(matches), "matches/op")
	}

	b.Run("per-pattern", func(b *testing.B) {
		// The loop the shared walk replaces: one walk per expanded alternative,
		// each matching the filesystem alone and merging with a seen set.
		patterns, err := expandSearchPattern(pattern)
		if err != nil {
			b.Fatalf("expandSearchPattern: %v", err)
		}
		var last *GlobBudget
		var count int
		for b.Loop() {
			budget := NewGlobBudget()
			fsys := cancelFS{ctx: b.Context(), fsys: globBaseFS(b.Context(), root, budget)}
			ignores, err := loadIgnoreSet(b.Context(), fsys, nil, budget, ignoreScopeForPatterns(patterns))
			if err != nil {
				b.Fatalf("loadIgnoreSet: %v", err)
			}
			seen := make(map[string]struct{})
			for _, p := range patterns {
				found, err := globMatches(b.Context(), fsys, p, budget)
				if err != nil {
					b.Fatalf("globMatches(%q): %v", p, err)
				}
				for _, m := range found {
					drop, err := globMatchExcluded(b.Context(), fsys, ignores, m.path, m.mode)
					if err != nil {
						b.Fatalf("globMatchExcluded: %v", err)
					}
					if drop {
						continue
					}
					seen[filepath.Join(root, m.path)] = struct{}{}
				}
			}
			last, count = budget, len(seen)
		}
		b.StopTimer()
		reportListings(b, last, count)
	})

	b.Run("shared-walk", func(b *testing.B) {
		var last *GlobBudget
		var count int
		for b.Loop() {
			budget := NewGlobBudget()
			matches, _, err := env.GlobWithBudget(b.Context(), pattern, "", false, budget)
			if err != nil {
				b.Fatalf("GlobWithBudget: %v", err)
			}
			last, count = budget, len(matches)
		}
		b.StopTimer()
		reportListings(b, last, count)
	})
}

// BenchmarkIgnoreMatcherReuse measures what the matcher cache buys, through the
// ENTRY POINT a tool call actually uses: env.GlobWithBudget. That distinction is
// load-bearing — an earlier version of this benchmark called
// loadIgnoreSetCached with a cache handed to it, which measured the helper and
// stayed green while no production call site passed a cache at all. It reports
// two per-call metrics, both load-independent: the matcher compiles, one per
// rules file on a cold call and none on a repeat over an unchanged tree, and
// the directory listings the call charged its budget, which the cache does not
// change. The listings rise if ignore discovery descends into the tree's
// dot-directory.
//
// The two arms differ only in whether the environment keeps its cache: the
// "unwarmed" arm gets a fresh environment each iteration, which is what a
// session that has not searched this tree yet looks like, and the "reused" arm
// keeps one environment, so only its first call compiles.
func BenchmarkIgnoreMatcherReuse(b *testing.B) {
	root := globBenchTree(b)
	const pattern = "**/*.{go,md}"
	compiles := new(int)
	orig := compileIgnoreLines
	compileIgnoreLines = func(lines ...string) *gitignore.GitIgnore {
		*compiles++
		return orig(lines...)
	}
	defer func() { compileIgnoreLines = orig }()

	b.Run("cold-environment", func(b *testing.B) {
		for b.Loop() {
			*compiles = 0
			// A fresh environment per iteration: nothing is cached yet, which is
			// the cost a session paid on every call before this change.
			env := NewLocalExecutionEnvironment(root)
			budget := NewGlobBudget()
			if _, _, err := env.GlobWithBudget(b.Context(), pattern, "", false, budget); err != nil {
				b.Fatalf("GlobWithBudget: %v", err)
			}
			b.ReportMetric(float64(*compiles), "compiles/op")
			b.ReportMetric(float64(budget.listings), "listings/op")
		}
	})
	b.Run("reused-environment", func(b *testing.B) {
		env := NewLocalExecutionEnvironment(root)
		// Warm the cache before timing: this arm is a session whose rules files
		// are already compiled, so its per-op compile count is exactly zero.
		if _, _, err := env.GlobWithBudget(b.Context(), pattern, "", false, NewGlobBudget()); err != nil {
			b.Fatalf("warming GlobWithBudget: %v", err)
		}
		for b.Loop() {
			*compiles = 0
			budget := NewGlobBudget()
			if _, _, err := env.GlobWithBudget(b.Context(), pattern, "", false, budget); err != nil {
				b.Fatalf("GlobWithBudget: %v", err)
			}
			b.ReportMetric(float64(*compiles), "compiles/op")
			b.ReportMetric(float64(budget.listings), "listings/op")
		}
	})
}

// BenchmarkIgnoreSetMatches measures the exclusion check itself: one
// ignoreSet built from the tree's .gitignore files, one pass of matches() over
// every path in it, files and directories both. The rule fold answers a
// file of literal rules with string scans and runs the regex only for a file
// carrying other syntax, so this is the cost the fast paths leave.
func BenchmarkIgnoreSetMatches(b *testing.B) {
	root := globBenchTree(b)
	fsys := os.DirFS(root)
	set, err := loadIgnoreSet(b.Context(), fsys, nil, newGlobBudget("glob"), wholeBaseIgnoreScope())
	if err != nil {
		b.Fatalf("loadIgnoreSet: %v", err)
	}
	var files, dirs []string
	err = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // best-effort candidate collection
		}
		if p == "." {
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		files = append(files, p)
		return nil
	})
	if err != nil {
		b.Fatalf("collecting candidates: %v", err)
	}
	b.ReportAllocs()
	hits := 0
	for b.Loop() {
		hits = 0
		for _, p := range files {
			if set.matches(p, false) {
				hits++
			}
		}
		for _, p := range dirs {
			if set.matches(p, true) {
				hits++
			}
		}
	}
	b.ReportMetric(float64(hits), "excluded/op")
}

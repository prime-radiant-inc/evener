package execenv

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"primeradiant.com/evener/agent/sandbox"
)

// Pins the capability both glob and list_dir type-assert for. Losing either
// method is otherwise silent: the tool falls to its unbudgeted arm with no
// error, so only a compile-time assertion catches a rename.
var _ GlobBudgeter = (*LocalExecutionEnvironment)(nil)
var _ DirListBudgeter = (*LocalExecutionEnvironment)(nil)

// stubMaxGlobMatches lowers the match-count budget for a test and restores it
// when the test ends.
func stubMaxGlobMatches(t *testing.T, n int) {
	t.Helper()
	orig := maxGlobMatches
	maxGlobMatches = n
	t.Cleanup(func() { maxGlobMatches = orig })
}

// TestGlobStopsAtTheDirectoryListingBudgetWithFileIdentity is the unit-scale
// reproduction of #497: maxUnidentifiedGlobDirs only ever counted directories
// whose FileInfo carries no file identity, but ext4/APFS/HFS+ give every
// directory (dev, ino) identity, so the bound was unreachable on a real
// filesystem. A `**` glob rooted at a huge real directory tree (like `/`) had
// termination (the ancestor/SameFile cycle check) but no bound on the work or
// memory it could spend getting there. This proves the bound now counts every
// listing, not only identity-less ones — using a real os-backed tree so the
// test cannot silently drift onto the identity-less arm the old bound covered.
// Not parallel: it lowers maxGlobDirListings and replaces globBaseFS.
func TestGlobStopsAtTheDirectoryListingBudgetWithFileIdentity(t *testing.T) {
	const dirCount = 40
	root := globBudgetFixture(t, dirCount)

	info, err := os.Stat(filepath.Join(root, "dir00"))
	if err != nil {
		t.Fatal(err)
	}
	if !hasFileIdentity(info) {
		t.Fatalf("a real directory must carry file identity, else this test exercises the wrong bound")
	}

	const budget = 8
	stubMaxGlobDirListings(t, budget)

	var counter *countingFS
	stubGlobBaseFS(t, func(ctx context.Context, dir string, budget *GlobBudget) fs.FS {
		counter = &countingFS{FS: boundedDirFS{FS: os.DirFS(dir), budget: budget, ctx: ctx}}
		return counter
	})

	matches, err := NewLocalExecutionEnvironment(root).Glob(t.Context(), "**/*.txt", root, true)
	if err == nil {
		t.Fatalf("Glob over a %d-directory tree with a listing budget of %d returned no error and %d matches; the listing budget was not enforced", dirCount, budget, len(matches))
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("budget refusal reported %v, which the walk skips silently; it must fail the glob visibly instead", err)
	}
	if counter.calls > budget+1 {
		t.Fatalf("walk made %d directory listings against a budget of %d, want at most %d", counter.calls, budget, budget+1)
	}
	if counter.calls >= dirCount+1 {
		t.Fatalf("walk listed all %d directories instead of stopping early (%d listings made)", dirCount+1, counter.calls)
	}
}

// TestGlobTruncatesAtTheMatchCap proves globMatches's other missing bound: the
// GlobWalk callback appended every match to the result slice forever, so a
// `**` pattern with millions of hits accumulated all of them in memory before
// GlobWithExclusions ever got a chance to return. The cap must also stop the
// walk itself once it trips, not merely truncate the slice after a full walk
// completes — a truncate-after-the-fact fix would satisfy the match count but
// still pay the full listing cost, which is the resource the bug actually
// wastes. That is why this compares against an uncapped control run over the
// identical tree rather than a hand-picked listing count.
// Not parallel: it replaces globBaseFS and lowers maxGlobMatches.
func TestGlobTruncatesAtTheMatchCap(t *testing.T) {
	const fileCount = 24
	root := globBudgetFixture(t, fileCount)

	var full *countingFS
	stubGlobBaseFS(t, func(ctx context.Context, dir string, budget *GlobBudget) fs.FS {
		full = &countingFS{FS: boundedDirFS{FS: os.DirFS(dir), budget: budget, ctx: ctx}}
		return full
	})
	fullBudget := NewGlobBudget()
	fullMatches, _, err := NewLocalExecutionEnvironment(root).GlobWithBudget(t.Context(), "**/*.txt", root, true, fullBudget)
	if err != nil {
		t.Fatalf("uncapped control run: %v", err)
	}
	if len(fullMatches) != fileCount || fullBudget.TruncatedAt() != 0 {
		t.Fatalf("uncapped control run = (%d matches, truncatedAt=%d), want (%d, 0)", len(fullMatches), fullBudget.TruncatedAt(), fileCount)
	}

	stubMaxGlobMatches(t, 5)

	var capped *countingFS
	stubGlobBaseFS(t, func(ctx context.Context, dir string, budget *GlobBudget) fs.FS {
		capped = &countingFS{FS: boundedDirFS{FS: os.DirFS(dir), budget: budget, ctx: ctx}}
		return capped
	})
	budget := NewGlobBudget()
	matches, _, err := NewLocalExecutionEnvironment(root).GlobWithBudget(t.Context(), "**/*.txt", root, true, budget)
	if err != nil {
		t.Fatalf("capped run: %v", err)
	}
	if len(matches) != 5 {
		t.Fatalf("capped run returned %d matches, want exactly 5", len(matches))
	}
	if budget.TruncatedAt() != 5 {
		t.Fatalf("capped run reported truncatedAt=%d, want 5", budget.TruncatedAt())
	}
	if capped.calls >= full.calls {
		t.Fatalf("capped run made %d directory listings, want fewer than the uncapped run's %d listings (the walk must stop once the match cap trips, not just truncate the result afterward)", capped.calls, full.calls)
	}
}

// TestGlobWithExclusionsRefusesRatherThanTruncatingSilently proves requirement
// (c): a caller with no budget of its own has no way to learn a result was
// truncated, so GlobWithExclusions must refuse outright — a non-nil error —
// rather than hand back a plausible-looking short list with a nil error.
// Not parallel: it lowers maxGlobMatches.
func TestGlobWithExclusionsRefusesRatherThanTruncatingSilently(t *testing.T) {
	const fileCount = 24
	root := globBudgetFixture(t, fileCount)

	stubMaxGlobMatches(t, 5)

	matches, excluded, err := NewLocalExecutionEnvironment(root).GlobWithExclusions(t.Context(), "**/*.txt", root, true)
	if err == nil {
		t.Fatalf("GlobWithExclusions over a %d-match tree with a cap of 5 returned (%v, %d, nil); a budget-less caller has no way to learn the list was truncated, so it must refuse instead", fileCount, matches, excluded)
	}
}

// TestGlobBudgetIsSharedAcrossBraceExpandedPatterns proves the budget has to
// live at the glob call, not at each expanded pattern:
// expandGlobPattern can turn one brace pattern into up to
// maxGlobPatternExpansions (256) separately-walked patterns, and globMatches
// runs a fresh globWalkFS per pattern. A budget scoped to that walk would let
// a 256-way brace expansion multiply the cap by 256 instead of bounding the
// call it belongs to. Two extensions stand in for two expansions here.
// Not parallel: it lowers maxGlobMatches.
func TestGlobBudgetIsSharedAcrossBraceExpandedPatterns(t *testing.T) {
	const fileCount = 24
	root := globBudgetFixture(t, fileCount)

	stubMaxGlobMatches(t, 5)

	budget := NewGlobBudget()
	matches, _, err := NewLocalExecutionEnvironment(root).GlobWithBudget(t.Context(), "**/*.{txt,md}", root, true, budget)
	if err != nil {
		t.Fatalf("GlobWithBudget: %v", err)
	}
	if len(matches) > 5 {
		t.Fatalf("brace-expanded glob (two patterns) returned %d matches, want at most 5 shared across the whole call, not 5 per expanded pattern", len(matches))
	}
	if budget.TruncatedAt() != 5 {
		t.Fatalf("brace-expanded glob reported truncatedAt=%d, want 5 (the call-wide cap)", budget.TruncatedAt())
	}
}

// TestGlobStopsOnADirectoryWithTooManyEntries is the unit-scale reproduction
// of #497's other half (roborev High): the listing budget and match cap only
// ever get a say once a directory's ReadDir call returns, and os.DirFS's
// ReadDir is os.ReadDir, which reads every entry before handing any of them
// back — so one directory with millions of entries can exhaust memory before
// either bound is ever consulted. pacedDirEntriesFS paces what a chunked
// reader gets per call, the same short-read shape a real filesystem can hand
// back, so a small fixture can still show a listing stopping after a few
// chunks instead of needing a directory too large to build here. The read
// counter and peakDirEntries are what tell a fix that stops early apart from
// one that reads the whole directory and only then reports the refusal — a
// result-only assertion cannot tell the two apart, but the OOM only the
// former avoids.
// Not parallel: it lowers maxGlobDirEntries and replaces globBaseFS.
func TestGlobStopsOnADirectoryWithTooManyEntries(t *testing.T) {
	const fileCount = 30
	root := flatEntriesFixture(t, fileCount)

	const budget = 10
	stubMaxGlobDirEntries(t, budget)

	var read int
	var seenBudget *GlobBudget
	stubGlobBaseFS(t, func(ctx context.Context, dir string, callBudget *GlobBudget) fs.FS {
		seenBudget = callBudget
		return boundedDirFS{FS: pacedDirEntriesFS{FS: os.DirFS(dir), read: &read, pace: 5}, budget: callBudget, ctx: ctx}
	})

	matches, err := NewLocalExecutionEnvironment(root).Glob(t.Context(), "*.txt", root, true)
	var budgetErr *globBudgetError
	if !errors.As(err, &budgetErr) {
		t.Fatalf("Glob over a %d-entry directory with an entry budget of %d = (%v, %v), want a *globBudgetError; nothing bounds how many entries one listing may materialize", fileCount, budget, matches, err)
	}
	if budgetErr.kind != budgetEntries {
		t.Fatalf("globBudgetError.kind = %v, want budgetEntries", budgetErr.kind)
	}
	if budgetErr.op != "glob" {
		t.Fatalf("globBudgetError.op = %q, want %q", budgetErr.op, "glob")
	}
	if read > fileCount {
		t.Fatalf("paced double reported %d entries read out of %d total in the directory, which is impossible", read, fileCount)
	}
	if read == fileCount {
		t.Fatalf("listing read all %d entries before refusing; it must stop near the entry budget of %d instead of materializing the whole directory", read, budget)
	}
	if seenBudget.peakDirEntries < budget || seenBudget.peakDirEntries >= fileCount {
		t.Fatalf("globBudget.peakDirEntries = %d, want at least the entry budget of %d but strictly less than the directory's %d entries (a listing that materializes everything before refusing must not pass this)", seenBudget.peakDirEntries, budget, fileCount)
	}
}

// TestGlobStopsWhenTooManyEntriesAreHeldLiveAcrossADeepTree proves the
// call-wide live-entry bound catches what maxGlobDirEntries cannot: a walk
// holds every ancestor directory's listing alive while it descends into a
// child, so a deep tree's peak live total is the per-directory entry count
// times its depth, not any single listing's size. Every directory in the
// chain here holds fewer entries than a lowered maxGlobDirEntries, so the
// per-directory cap never trips on its own, but the sum the walk is holding
// live grows with every level it descends and crosses a lowered
// maxGlobLiveEntries partway down. peakLiveEntries has to be checked
// directly, not just the refusal, because a fix that walked the whole tree
// and only complained at the end would return the same error this test's
// errors.As check accepts; comparing what was actually held live against the
// tree's full entry count is what tells the two apart.
// Not parallel: it lowers maxGlobDirEntries and maxGlobLiveEntries and replaces globBaseFS.
func TestGlobStopsWhenTooManyEntriesAreHeldLiveAcrossADeepTree(t *testing.T) {
	root := t.TempDir()

	const depth = 10    // d00..d09
	const perLevel = 5  // every directory in the chain holds this many entries
	const decoySize = 8 // files in a directory outside the chain
	const perDirBudget = 20
	const liveBudget = 30

	cur := root
	for i := range depth {
		cur = filepath.Join(cur, fmt.Sprintf("d%02d", i))
		mkdirAll(t, cur)
		// Every non-leaf directory holds perLevel-1 padding files plus the
		// subdirectory that continues the chain; the leaf holds perLevel
		// padding files and no subdirectory, so every level's own listing is
		// the same size.
		padding := perLevel - 1
		if i == depth-1 {
			padding = perLevel
		}
		for p := range padding {
			writeTestFile(t, filepath.Join(cur, fmt.Sprintf("pad%02d.txt", p)), "x")
		}
	}

	// zzz_decoy sorts after the whole d00..d09 chain, so the walk finishes
	// descending and backing out of the chain before it ever lists this
	// directory: it contributes to the tree's total entry count but is never
	// one of the chain's ancestors, so it can never be live at the same time
	// as the chain's peak.
	decoy := filepath.Join(root, "zzz_decoy")
	mkdirAll(t, decoy)
	for i := range decoySize {
		writeTestFile(t, filepath.Join(decoy, fmt.Sprintf("leaf%02d.txt", i)), "x")
	}

	// Total entries in the tree: root's own listing (d00 + zzz_decoy = 2),
	// plus the chain (depth*perLevel), plus the decoy's own files.
	totalEntries := 2 + depth*perLevel + decoySize

	stubMaxGlobDirEntries(t, perDirBudget)
	stubMaxGlobLiveEntries(t, liveBudget)

	var seenBudget *GlobBudget
	stubGlobBaseFS(t, func(ctx context.Context, dir string, budget *GlobBudget) fs.FS {
		seenBudget = budget
		return boundedDirFS{FS: os.DirFS(dir), budget: budget, ctx: ctx}
	})

	matches, err := NewLocalExecutionEnvironment(root).Glob(t.Context(), "**/*.txt", root, true)
	var budgetErr *globBudgetError
	if !errors.As(err, &budgetErr) {
		t.Fatalf("Glob over a %d-level tree (peak live so far: %d) with a live-entry budget of %d = (%d matches, %v), want a *globBudgetError; nothing bounds how many entries a walk may hold live across the listings it still has open", depth, seenBudget.peakLiveEntries, liveBudget, len(matches), err)
	}
	if budgetErr.kind != budgetLiveEntries {
		t.Fatalf("globBudgetError.kind = %v, want budgetLiveEntries", budgetErr.kind)
	}
	if seenBudget.peakLiveEntries < liveBudget {
		t.Fatalf("globBudget.peakLiveEntries = %d, want at least the live-entry budget of %d", seenBudget.peakLiveEntries, liveBudget)
	}
	if seenBudget.peakLiveEntries >= totalEntries {
		t.Fatalf("globBudget.peakLiveEntries = %d, want strictly less than the tree's %d total entries (a fix that walked the whole tree before complaining must not pass this)", seenBudget.peakLiveEntries, totalEntries)
	}
}

// TestGlobSucceedsOnAWideShallowTreeUnderTheLiveEntryCeiling is the control
// for TestGlobStopsWhenTooManyEntriesAreHeldLiveAcrossADeepTree above: it
// holds the same 60 total entries (10 sibling directories of 5 files each,
// plus the root's own 10-entry listing), but spread across siblings instead
// of nested, so the walk only ever holds the root's listing plus whichever
// one sibling it is currently reading — one directory's worth plus the root —
// no matter how many siblings it has already finished with. The live-entry
// budget is lowered to the same value the nested test uses, and the call
// still has to succeed and report every match: a naive cumulative counter
// that summed every listing ever made instead of releasing the ones the walk
// has left would grow with every sibling visited and refuse partway through
// this tree instead, which would break every large flat repository.
// Not parallel: it lowers maxGlobDirEntries and maxGlobLiveEntries.
func TestGlobSucceedsOnAWideShallowTreeUnderTheLiveEntryCeiling(t *testing.T) {
	root := t.TempDir()

	const siblings = 10
	const filesPerSibling = 5
	const perDirBudget = 20
	const liveBudget = 30

	for i := range siblings {
		dir := filepath.Join(root, fmt.Sprintf("sib%02d", i))
		mkdirAll(t, dir)
		for f := range filesPerSibling {
			writeTestFile(t, filepath.Join(dir, fmt.Sprintf("leaf%02d.txt", f)), "x")
		}
	}

	stubMaxGlobDirEntries(t, perDirBudget)
	stubMaxGlobLiveEntries(t, liveBudget)

	matches, err := NewLocalExecutionEnvironment(root).Glob(t.Context(), "**/*.txt", root, true)
	if err != nil {
		t.Fatalf("Glob over a %d-directory wide tree (same %d total entries as the nested tree above) under a live-entry budget of %d = %v, want nil error; the bound must charge only what the walk is currently holding live, not a running total across the whole call", siblings, siblings*(filesPerSibling+1), liveBudget, err)
	}
	if want := siblings * filesPerSibling; len(matches) != want {
		t.Fatalf("Glob over the wide tree returned %d matches, want %d", len(matches), want)
	}
}

// TestGlobMatchesStartsItsLiveEntryAccountingFresh pins the other half of the
// scoping rule: that globMatches actually applies it. Each expanded pattern
// is its own traversal, and the ignore-discovery pass before them is another,
// so a walk has to begin holding nothing. This hands globMatches a budget
// that is already holding a root listing, as a finished earlier traversal
// would leave it, and asks for a pattern whose own listing fits the ceiling
// comfortably on its own.
// Not parallel: it lowers maxGlobLiveEntries.
func TestGlobMatchesStartsItsLiveEntryAccountingFresh(t *testing.T) {
	const ceiling = 10
	const staleRootEntries = 8
	stubMaxGlobLiveEntries(t, ceiling)

	root := t.TempDir()
	nested := filepath.Join(root, "a", "b")
	mkdirAll(t, nested)
	for i := range 3 {
		writeTestFile(t, filepath.Join(nested, fmt.Sprintf("leaf%02d.txt", i)), "x")
	}

	budget := newGlobBudget("glob")
	if err := budget.holdEntries(".", staleRootEntries); err != nil {
		t.Fatalf("seeding a finished traversal's %d held entries: %v", staleRootEntries, err)
	}

	ctx := t.Context()
	fsys := boundedDirFS{FS: os.DirFS(root), budget: budget, ctx: ctx}
	matches, err := globMatches(ctx, fsys, "a/b/*.txt", budget)
	if err != nil {
		t.Fatalf("globMatches(a/b/*.txt) = %v, want no refusal: an earlier traversal's %d held entries are no longer live and must not be counted against the ceiling of %d", err, staleRootEntries, ceiling)
	}
	if len(matches) != 3 {
		t.Fatalf("globMatches(a/b/*.txt) returned %d matches, want 3", len(matches))
	}
}

// TestGlobLiveEntryTrackingIsScopedToOneTraversal proves the live-entry
// ceiling is bookkeeping about ONE traversal rather than about the budget
// object, which several traversals of a single call share. holdEntries keeps
// every entry that is an ancestor of the directory being listed, which is
// right inside a traversal — those listings really are still held — and wrong
// across two, because a directory the previous traversal was holding when it
// finished is not held any more. Root is an ancestor of everything, so
// without a reset it survives forever and is counted against every later
// traversal that starts beneath it.
//
// This drives the budget directly rather than through a glob call, so it
// pins the rule itself instead of whatever order a particular call happens to
// visit directories in.
// Not parallel: it lowers maxGlobLiveEntries.
func TestGlobLiveEntryTrackingIsScopedToOneTraversal(t *testing.T) {
	const ceiling = 10
	const rootEntries = 8
	const nestedEntries = 5
	stubMaxGlobLiveEntries(t, ceiling)

	// Within one traversal an ancestor's listing is still held, so its
	// entries count toward the ceiling alongside the directory below it.
	within := newGlobBudget("glob")
	if err := within.holdEntries(".", rootEntries); err != nil {
		t.Fatalf("holding %d entries under the root, within the ceiling of %d: %v", rootEntries, ceiling, err)
	}
	if err := within.holdEntries("a/b", nestedEntries); err == nil {
		t.Fatalf("holding %d entries under a/b while the root's %d are still held stayed within the ceiling of %d, want a refusal: an ancestor's listing is still live and has to be counted", nestedEntries, rootEntries, ceiling)
	}

	// Once a traversal ends, what it was holding is no longer held, so the
	// next traversal starts from nothing even where it shares ancestors.
	across := newGlobBudget("glob")
	if err := across.holdEntries(".", rootEntries); err != nil {
		t.Fatalf("first traversal holding %d entries under the root: %v", rootEntries, err)
	}
	across.resetLive()
	if err := across.holdEntries("a/b", nestedEntries); err != nil {
		t.Fatalf("second traversal holding %d entries under a/b = %v, want no refusal: the first traversal's root listing is no longer held and must not be counted against a ceiling of %d", nestedEntries, err, ceiling)
	}
}

// TestGlobStopsReadingAChunkedListingOnCancellation proves the other half of
// reading a directory in chunks: readDirChunked's loop checks ctx between one
// chunk and the next, so a cancellation landing mid-listing is noticed within
// about one more chunk of work rather than after the whole directory has been
// pulled through. cancelFS only checks ctx once, when a listing starts, and
// the walk callback that finally sees ctx.Err() only runs after ReadDir
// returns, so the call reports context.Canceled either way regardless of how
// much of the directory the loop actually read — a test that checked only
// the returned error would pass even if the loop read every remaining chunk
// before giving up. What has to be pinned is the chunk loop itself stopping
// promptly, which is why this also counts how many entries actually came out
// of the directory file, the same way pacedDirEntriesFS's read counter does
// for TestGlobStopsOnADirectoryWithTooManyEntries above. Losing the ctx check
// between chunks would let the loop keep pulling chunks until the directory
// is exhausted — up to maxGlobDirEntries/globDirChunk chunks of pointless
// work after the caller asked to stop — while still reporting the same
// context.Canceled this test's error check alone cannot tell apart from that.
// Not parallel: it lowers globDirChunk and replaces globBaseFS.
func TestGlobStopsReadingAChunkedListingOnCancellation(t *testing.T) {
	const fileCount = 40
	const chunkSize = 5
	root := flatEntriesFixture(t, fileCount)
	stubGlobDirChunk(t, chunkSize)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var read int
	stubGlobBaseFS(t, func(ctx context.Context, dir string, budget *GlobBudget) fs.FS {
		fsys := pacedDirEntriesFS{FS: os.DirFS(dir), read: &read, pace: chunkSize, cancelOn: 2, cancel: cancel}
		return boundedDirFS{FS: fsys, budget: budget, ctx: ctx}
	})

	matches, err := NewLocalExecutionEnvironment(root).Glob(ctx, "*.txt", root, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Glob over a listing cancelled mid-chunk = (%v, %v), want context.Canceled", matches, err)
	}
	if want := chunkSize * 3; read > want {
		t.Fatalf("listing kept reading after cancellation: read %d of %d entries in the directory, want at most %d (about one chunk past the one that observed the cancellation)", read, fileCount, want)
	}
}

// countingReadDirFS counts the directory listings a walk performs, so a test
// can tell a walk that stopped promptly from one that traversed the whole
// tree and only then reported the same capped result.
type countingReadDirFS struct {
	fs.FS
	n *int
}

func (c countingReadDirFS) ReadDir(name string) ([]fs.DirEntry, error) {
	*c.n++
	return fs.ReadDir(c.FS, name)
}

// TestGlobCapsASingleTermBraceWalkWhileWalking pins the High from the cdd6d21
// review: doublestar buffers brace-alternative matches internally
// (globAltsWalk) and only then invokes the walk callback, so a pattern like
// {**}/f.txt that our expansion left untouched materialized the whole subtree
// — 414 listings on the 200-directory fixture here — before budget.match()
// ever ran. Unwrapping single-term braces in Expand puts the walk on the plain
// ** shape, so the cap trips while walking: the brace walk must cost about
// the same handful of listings as the equivalent ** walk, not the whole tree.
// Not parallel: it overrides maxGlobMatches and replaces globBaseFS.
func TestGlobCapsASingleTermBraceWalkWhileWalking(t *testing.T) {
	root := t.TempDir()
	for i := range 200 {
		d := filepath.Join(root, "d", "s"+string(rune('a'+i%26))+string(rune('0'+i/26))+"/sub")
		mkdirAll(t, d)
		writeTestFile(t, filepath.Join(d, "f.txt"), "x")
	}
	restore := SetMaxGlobMatchesForTesting(5)
	defer restore()

	var braceRDs, plainRDs int
	which := &braceRDs
	stubGlobBaseFS(t, func(ctx context.Context, dir string, budget *GlobBudget) fs.FS {
		return cancelFS{ctx: ctx, fsys: countingReadDirFS{FS: os.DirFS(dir), n: which}}
	})
	env := NewLocalExecutionEnvironment(root)

	budget := newGlobBudget("glob")
	m, _, err := env.GlobWithBudget(t.Context(), "{**}/f.txt", root, true, budget)
	if err != nil {
		t.Fatalf("GlobWithBudget({**}/f.txt): %v", err)
	}
	if len(m) != 5 || budget.TruncatedAt() != 5 {
		t.Fatalf("GlobWithBudget({**}/f.txt) = %d matches truncatedAt %d, want 5 and 5", len(m), budget.TruncatedAt())
	}

	which = &plainRDs
	m2, _, err := env.GlobWithBudget(t.Context(), "**/f.txt", root, true, newGlobBudget("glob"))
	if err != nil || len(m2) != 5 {
		t.Fatalf("GlobWithBudget(**/f.txt) = %d matches err %v, want 5", len(m2), err)
	}
	// Slack is generous (2x): the two walks take the same shape now, and the
	// pre-fix brace walk took 414 listings against the plain walk's 23.
	if braceRDs > 2*plainRDs {
		t.Fatalf("{**}/f.txt cost %d listings against %d for **/f.txt: the cap fired only after the walk materialized", braceRDs, plainRDs)
	}
}

// TestGlobWalkRetainsIdentityOnlyForThePathBeingWalked pins the walk's own
// memory cost, the third defect behind #497. The ancestor cycle check in
// admit consults only the ancestors of the directory it is admitting, so what
// the walk holds has to scale with the depth of the path it is on and not
// with how many directories it has listed in total. A wide, shallow tree
// (siblings, not nesting) separates the two: 30 siblings are 30 listings at
// depth one. It builds a real tree so hasFileIdentity is true throughout, and
// reads retained() rather than measuring memory, which would be flaky to
// assert on directly.
func TestGlobWalkRetainsIdentityOnlyForThePathBeingWalked(t *testing.T) {
	t.Parallel()
	const siblingCount = 30
	root := globBudgetFixture(t, siblingCount)

	w := &globWalkFS{FS: os.DirFS(root), ctx: t.Context(), budget: newGlobBudget("glob")}
	if _, err := w.ReadDir("."); err != nil {
		t.Fatalf("listing the root: %v", err)
	}
	for i := range siblingCount {
		dir := fmt.Sprintf("dir%02d", i)
		if _, err := w.ReadDir(dir); err != nil {
			t.Fatalf("listing %s: %v", dir, err)
		}
	}

	if retained := w.retained(); retained > 2 {
		t.Fatalf("walk retained %d directory identities after listing %d sibling directories; retained count grew with the number of directories listed, not with the depth of the path being walked (want at most 2: the root plus the sibling being listed)", retained, siblingCount)
	}

	// The cycle check must still work after whatever pruning made the count
	// above small — a fix that throws identity away entirely would pass the
	// retention assertion but silently reopen #369 (the `**` / never
	// terminating). A directory symlink back at the tree root must still be
	// refused as a readdir on an already-listed ancestor.
	if err := os.Symlink(root, filepath.Join(root, "loop")); err != nil {
		t.Skipf("directory symlinks unavailable on this platform: %v", err)
	}
	_, err := w.ReadDir("loop")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadDir(loop) through a symlink back at the tree root = %v, want an fs.ErrNotExist PathError (the walk refusing an already-listed ancestor)", err)
	}
}

// TestGlobWalkRefusesACycleThroughAnUnlistedAncestor pins the ancestor check
// for the exact shape doublestar creates when a pattern's meta-free prefix
// names a path directly: the very first listing the walk ever makes can be
// several levels below the root, so neither the root (".") nor the path's own
// parent has ever been pushed onto the chain. identity's fallback (a fresh
// fs.Stat on a chain miss) has to find the cycle anyway, by walking up to an
// ancestor it has never listed and stat'ing it fresh.
//
// This is a characterization pin, not a red test: it already passes on the
// current tree. It would fail if identity's chain-miss fallback were replaced
// by an always-false lookup, since then nothing would catch the cycle before
// the walk ever lists "." or "a".
func TestGlobWalkRefusesACycleThroughAnUnlistedAncestor(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	mkdirAll(t, filepath.Join(root, "a"))
	if err := os.Symlink(root, filepath.Join(root, "a", "loop")); err != nil {
		t.Skipf("directory symlinks unavailable on this platform: %v", err)
	}

	w := &globWalkFS{FS: os.DirFS(root), ctx: t.Context(), budget: newGlobBudget("glob")}
	_, err := w.ReadDir("a/loop")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadDir(a/loop) as the walk's first-ever listing = %v, want an fs.ErrNotExist PathError (the ancestor cycle back to root, caught via a fresh stat rather than the chain)", err)
	}
	if _, ok := errors.AsType[*fs.PathError](err); !ok {
		t.Fatalf("ReadDir(a/loop) = %v (%T), want an *fs.PathError", err, err)
	}
}

// TestGlobBudgetErrorRecordsWhetherTheWalkCouldDetectCycles asserts the
// budget refusal structurally rather than by matching its prose: a caller
// (or a test) has to be able to tell "this filesystem could never have
// detected a symlink cycle" from "this really is an enormous tree" without
// parsing a sentence. cycleSafe carries that distinction — false for an
// identity-less fstest.MapFS, which can never rule out a cycle, true for an
// os.DirFS tree, which can — and budget records the bound that was crossed.
// Not parallel: it lowers maxGlobDirListings.
func TestGlobBudgetErrorRecordsWhetherTheWalkCouldDetectCycles(t *testing.T) {
	stubMaxGlobDirListings(t, 1)

	mapTree := fstest.MapFS{"dir00/leaf.txt": &fstest.MapFile{Data: []byte("x")}}
	mw := &globWalkFS{FS: mapTree, ctx: t.Context(), budget: newGlobBudget("glob")}
	if _, err := mw.ReadDir("."); err != nil {
		t.Fatalf("listing the MapFS root: %v", err)
	}
	_, err := mw.ReadDir("dir00")
	var mapErr *globBudgetError
	if !errors.As(err, &mapErr) {
		t.Fatalf("tripping the budget over an identity-less MapFS = %v (%T), want a *globBudgetError", err, err)
	}
	if mapErr.cycleSafe {
		t.Fatalf("globBudgetError.cycleSafe = true for an identity-less filesystem that can never detect a cycle, want false")
	}
	if mapErr.budget != maxGlobDirListings {
		t.Fatalf("globBudgetError.budget = %d, want %d (the active budget)", mapErr.budget, maxGlobDirListings)
	}

	root := globBudgetFixture(t, 1)
	ow := &globWalkFS{FS: os.DirFS(root), ctx: t.Context(), budget: newGlobBudget("glob")}
	if _, err := ow.ReadDir("."); err != nil {
		t.Fatalf("listing the os.DirFS root: %v", err)
	}
	_, err = ow.ReadDir("dir00")
	var osErr *globBudgetError
	if !errors.As(err, &osErr) {
		t.Fatalf("tripping the budget over an os.DirFS tree = %v (%T), want a *globBudgetError", err, err)
	}
	if !osErr.cycleSafe {
		t.Fatalf("globBudgetError.cycleSafe = false for an os-backed filesystem that can detect a cycle, want true")
	}
	if osErr.budget != maxGlobDirListings {
		t.Fatalf("globBudgetError.budget = %d, want %d (the active budget)", osErr.budget, maxGlobDirListings)
	}
}

// TestSandboxedGlobTruncatesToAStablePrefix proves the sandboxed walk's match
// cap truncates to a deterministic prefix rather than to whichever entries
// the filesystem's raw directory order happened to hand back first.
// secureDirFS.ReadDir sorts its entries lexically after reading a directory,
// so which files survive a cap tripping mid-listing is the glob's business,
// not an accident of the fd-backed listing's own order (which has no
// ordering guarantee of its own to begin with). Every file is written in
// reverse-lexical order and given an identical mtime, so neither creation
// order nor modification time can accidentally line up with the alphabetical
// order the sort guarantees, and two back-to-back runs over the unchanged
// tree must agree with each other and with that order. An unsorted ReadDir
// would let the raw fd order decide which files survive truncation instead,
// breaking the fixture's guarantee that both runs and the lexically-first
// "want" prefix agree with each other: that is the only way this test can
// fail.
// Not parallel: it lowers maxGlobMatches.
func TestSandboxedGlobTruncatesToAStablePrefix(t *testing.T) {
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)

	const fileCount = 12
	fixedMod := time.Now()
	for i := fileCount - 1; i >= 0; i-- {
		p := filepath.Join(worktree, fmt.Sprintf("file%02d.txt", i))
		writeTestFile(t, p, "x")
		if err := os.Chtimes(p, fixedMod, fixedMod); err != nil {
			t.Fatal(err)
		}
	}

	stubMaxGlobMatches(t, 4)

	want := []string{
		filepath.Join(worktree, "file00.txt"),
		filepath.Join(worktree, "file01.txt"),
		filepath.Join(worktree, "file02.txt"),
		filepath.Join(worktree, "file03.txt"),
	}

	firstBudget := NewGlobBudget()
	first, _, err := env.GlobWithBudget(t.Context(), "*.txt", worktree, true, firstBudget)
	if err != nil {
		t.Fatalf("first sandboxed glob: %v", err)
	}
	if firstBudget.TruncatedAt() != 4 {
		t.Fatalf("first run truncatedAt = %d, want 4", firstBudget.TruncatedAt())
	}
	second, _, err := env.GlobWithBudget(t.Context(), "*.txt", worktree, true, NewGlobBudget())
	if err != nil {
		t.Fatalf("second sandboxed glob: %v", err)
	}

	if !slices.Equal(first, second) {
		t.Fatalf("two sandboxed globs over the same unchanged tree returned different truncated prefixes: %v vs %v", first, second)
	}
	if !slices.Equal(first, want) {
		t.Fatalf("sandboxed glob truncated to %v, want the lexically first 4: %v", first, want)
	}
}

// TestGlobMatchesReportsCancellationAfterTheCapTripped proves globMatches's
// cap fast path does not shadow a cancellation that landed at the same
// moment: budget.full() returning early must still check ctx first, or a
// call cancelled right after the cap tripped comes back reporting truncated
// success instead of the cancellation the caller actually asked for.
func TestGlobMatchesReportsCancellationAfterTheCapTripped(t *testing.T) {
	t.Parallel()
	budget := newGlobBudget("glob")
	budget.truncated = true
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	matches, err := globMatches(ctx, fstest.MapFS{}, "*.txt", budget)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("globMatches with a tripped cap and a cancelled context = (%v, %v), want context.Canceled", matches, err)
	}
}

// TestGlobChargesThePatternWalkOnTheDefaultIgnoreExclusionPath covers the
// arm the tool actually calls: include_ignored defaults to false, so a
// .gitignore scan runs over the base before the pattern walk starts. That
// scan is a separate traversal with its own bound (see the stacked PR that
// budgets it); what this pins is that its presence does not stop the pattern
// walk's own listings from being charged, so the default path is bounded
// rather than silently exempt.
// Not parallel: it lowers maxGlobDirListings.
func TestGlobChargesThePatternWalkOnTheDefaultIgnoreExclusionPath(t *testing.T) {
	const dirCount = 40
	const budget = 8
	root := globBudgetFixture(t, dirCount)
	stubMaxGlobDirListings(t, budget)

	matches, err := NewLocalExecutionEnvironment(root).Glob(t.Context(), "**/*.txt", root, false)
	budgetErr, refused := errors.AsType[*globBudgetError](err)
	if !refused {
		t.Fatalf("Glob(include_ignored=false) over a %d-directory tree with a listing budget of %d = (%d matches, %v), want a *globBudgetError; the pattern walk's listings are not being charged on the default path", dirCount, budget, len(matches), err)
	}
	if budgetErr.count <= budget {
		t.Fatalf("globBudgetError.count = %d, want more than the budget of %d", budgetErr.count, budget)
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("budget refusal reported %v, which the walk skips silently; it must fail the glob visibly instead", err)
	}
}

// TestGlobBudgetErrorAdviceDependsOnTheOperationAndTheBound pins that advice
// and entryAdvice each name the lever that can actually fix the refusal they
// describe, not one that only sounds plausible. A model acts on this advice
// directly: a grep's pattern is a regex applied to file contents after the
// walk has already listed everything, so narrowing it cannot reduce how much
// the walk lists, while a glob's pattern controls what gets listed in the
// first place, and one oversized directory is a different lever again from a
// whole call's listing count. Advice that names the wrong lever sends a model
// off to change something that cannot help, so this asserts the three
// distinctions structurally instead of embedding any method's wording:
// collapsing any one of them to a single return value still passes every
// other test in this package.
func TestGlobBudgetErrorAdviceDependsOnTheOperationAndTheBound(t *testing.T) {
	t.Parallel()
	grepListings := &globBudgetError{op: "grep", kind: budgetListings}
	globListings := &globBudgetError{op: "glob", kind: budgetListings}
	if grepAdvice, globAdvice := grepListings.advice(), globListings.advice(); grepAdvice == globAdvice {
		t.Fatalf("advice() collapsed the grep/glob distinction for a listings refusal: grep = %q, glob = %q; narrowing a grep's pattern cannot reduce how much it lists, so the two operations need different advice", grepAdvice, globAdvice)
	}

	grepEntries := &globBudgetError{op: "grep", kind: budgetEntries}
	globEntries := &globBudgetError{op: "glob", kind: budgetEntries}
	if grepEntryAdvice, globEntryAdvice := grepEntries.entryAdvice(), globEntries.entryAdvice(); grepEntryAdvice == globEntryAdvice {
		t.Fatalf("entryAdvice() collapsed the grep/glob distinction for an entries refusal: grep = %q, glob = %q; a grep cannot spell a pattern that lists less of one directory, so the two operations need different advice", grepEntryAdvice, globEntryAdvice)
	}

	if entryAdvice, callAdvice := globEntries.entryAdvice(), globListings.advice(); entryAdvice == callAdvice {
		t.Fatalf("entryAdvice() collapsed into advice() for the same operation: entryAdvice = %q, advice = %q; one oversized directory and a whole call's listing count are not the same lever, so they need different advice", entryAdvice, callAdvice)
	}
}

// TestTruncatedAtReportsTheCapThatTripped pins that the reported cap is the
// one in force when truncation happened, not whatever the global holds when
// the caller gets around to reading it. Reading the global would misreport any
// time the two differ, and the value goes into a message a model acts on, so
// it has to describe the bound that actually cut the listing short.
// Not parallel: it overrides maxGlobMatches.
func TestTruncatedAtReportsTheCapThatTripped(t *testing.T) {
	const trippedAt = 3

	budget := newGlobBudget("glob")
	restore := SetMaxGlobMatchesForTesting(trippedAt)
	for range trippedAt {
		if !budget.match() {
			t.Fatalf("match() refused before the cap of %d was reached", trippedAt)
		}
	}
	if budget.match() {
		t.Fatalf("match() allowed a %dth match against a cap of %d", trippedAt+1, trippedAt)
	}
	// The cap moves after the walk, as another test lowering it would do.
	restore()

	if got := budget.TruncatedAt(); got != trippedAt {
		t.Fatalf("TruncatedAt() = %d, want %d: it reported the current cap rather than the one that cut the listing short", got, trippedAt)
	}
}

// countingFS counts the ReadDir and Stat calls a walk makes and, when cancel
// is set, cancels the walk's context on the cancelOn'th ReadDir.
//
// It must sit OUTSIDE the ctx-observing wrapper: a counter placed inside it
// stops being reached the moment the wrapper starts short-circuiting, so it
// can never show whether the walk kept going after the cancellation — which is
// exactly the question a promptness assertion asks.
type countingFS struct {
	fs.FS
	cancelOn int
	cancel   context.CancelFunc
	calls    int
	stats    int
}

func (c *countingFS) ReadDir(name string) ([]fs.DirEntry, error) {
	c.calls++
	if c.cancel != nil && c.calls == c.cancelOn {
		c.cancel()
	}
	return fs.ReadDir(c.FS, name)
}

func (c *countingFS) Stat(name string) (fs.FileInfo, error) {
	c.stats++
	return fs.Stat(c.FS, name)
}

// globCancelTree is a 24-file tree deep enough that a completed `**` walk
// takes many more ReadDir calls than an aborted one.
func globCancelTree() fstest.MapFS {
	tree := fstest.MapFS{}
	for _, dir := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		for _, sub := range []string{"one", "two", "three"} {
			tree[filepath.Join(dir, sub, "needle.txt")] = &fstest.MapFile{Data: []byte("x")}
		}
	}
	return tree
}

// TestGlobMatchesStopsOnContextCancellation proves the other half of #369: an
// in-flight glob must abort when its context is cancelled and report the
// cancellation, so job_stop and session teardown can actually stop a walk
// instead of only asking. doublestar swallows I/O errors, so a cancelled walk
// would otherwise come back as a short result with a nil error.
//
// The promptness half is measured against a completed walk over the same tree
// rather than a hand-picked constant, so the bound stays meaningful if
// doublestar's traversal changes shape.
func TestGlobMatchesStopsOnContextCancellation(t *testing.T) {
	tree := globCancelTree()

	full := &countingFS{FS: cancelFS{ctx: t.Context(), fsys: tree}}
	if _, err := globMatches(t.Context(), full, "**/needle.txt", newGlobBudget("glob")); err != nil {
		t.Fatalf("uncancelled globMatches: %v", err)
	}
	if full.calls < 20 {
		t.Fatalf("completed walk took only %d ReadDir calls; the fixture is too small to measure promptness", full.calls)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	counter := &countingFS{FS: cancelFS{ctx: ctx, fsys: tree}, cancelOn: 3, cancel: cancel}

	matches, err := globMatches(ctx, counter, "**/needle.txt", newGlobBudget("glob"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("globMatches after mid-walk cancellation = (%v, %v), want context.Canceled", matches, err)
	}
	if matches != nil {
		t.Fatalf("globMatches after cancellation returned partial matches %v, want none", matches)
	}
	// The walk must unwind at the cancelled call, not grind through the
	// siblings its parent frames already listed. One extra call is slack for
	// the frame that observes the cancellation.
	if counter.calls > counter.cancelOn+1 {
		t.Fatalf("walk kept reading after cancellation: %d ReadDir calls (a completed walk takes %d)", counter.calls, full.calls)
	}
}

// TestGlobMatchesSurvivesAnUnreadableDirectory pins the property that makes
// the abort safe to build on: aborting on the cancellation must not turn every
// other I/O failure into a failed glob. A directory the walk cannot read is
// still skipped, and the matches around it are still returned.
func TestGlobMatchesSurvivesAnUnreadableDirectory(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"readable", "locked"} {
		mkdirAll(t, filepath.Join(root, dir))
		writeTestFile(t, filepath.Join(root, dir, "needle.txt"), "x")
	}
	locked := filepath.Join(root, "locked")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if _, err := os.ReadDir(locked); err == nil {
		t.Skip("this user can read a 0000 directory; cannot stage an unreadable directory")
	}

	matches, err := NewLocalExecutionEnvironment(root).Glob(t.Context(), "**/needle.txt", root, true)
	if err != nil {
		t.Fatalf("Glob past an unreadable directory: %v", err)
	}
	want := []string{filepath.Join(root, "readable", "needle.txt")}
	if len(matches) != 1 || matches[0] != want[0] {
		t.Fatalf("Glob past an unreadable directory = %v, want %v", matches, want)
	}
}

// TestGlobWithExclusionsReportsCancellation checks the contract through the
// exported entry point the find_files tool calls, so the cancellation is
// surfaced to the tool rather than being flattened into an empty result.
func TestGlobWithExclusionsReportsCancellation(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "needle.txt"), "x")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	matches, excluded, err := NewLocalExecutionEnvironment(root).GlobWithExclusions(ctx, "**/needle.txt", root, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("GlobWithExclusions with a cancelled context = (%v, %d, %v), want context.Canceled", matches, excluded, err)
	}
}

// TestGlobWithExclusionsStopsMidWalk is the exported-entry-point version of
// the contract: a walk cancelled once it is already under way must come back
// as a cancellation, not as the partial list it had collected by then.
//
// Promptness is not measured here and cannot be: the counter reaches the walk
// only from inside GlobWithExclusions' own ctx wrapper, which short-circuits
// before delegating, so post-cancellation calls never reach it. That
// measurement lives in TestGlobMatchesStopsOnContextCancellation, where the
// test owns the layering.
func TestGlobWithExclusionsStopsMidWalk(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stubGlobBaseFS(t, func(context.Context, string, *GlobBudget) fs.FS {
		return &countingFS{FS: globCancelTree(), cancelOn: 3, cancel: cancel}
	})

	root := t.TempDir()
	matches, excluded, err := NewLocalExecutionEnvironment(root).GlobWithExclusions(ctx, "**/needle.txt", root, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("GlobWithExclusions cancelled mid-walk = (%v, %d, %v), want context.Canceled", matches, excluded, err)
	}
	if matches != nil {
		t.Fatalf("GlobWithExclusions cancelled mid-walk returned partial matches %v, want none", matches)
	}
}

// TestLoadIgnoreSetReportsCancellation pins the discovery half of the
// cancellation contract: a discovery walk over an already-cancelled context
// reports the cancellation rather than a partial (here empty) rule set with a
// nil error. Without it a default glob or grep keeps traversing after
// cancellation and only surfaces the cancellation once discovery finishes —
// or never, if the walk completes while cancelled.
func TestLoadIgnoreSetReportsCancellation(t *testing.T) {
	tree := fstest.MapFS{
		"a/b/.gitignore": &fstest.MapFile{Data: []byte("*.log\n")},
		"a/b/keep.txt":   &fstest.MapFile{Data: []byte("x")},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	set, err := loadIgnoreSet(ctx, cancelFS{ctx: ctx, fsys: tree}, nil, newGlobBudget("glob"), wholeBaseIgnoreScope())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("loadIgnoreSet with a cancelled context = (%v, %v), want context.Canceled", set, err)
	}
}

// cancelOnDirReadFS fires its cancel the first time ReadDir succeeds for dir,
// so entries already read keep flowing through the walk callback with a nil
// error — the shape a cancellation landing mid-directory takes.
type cancelOnDirReadFS struct {
	fs.FS
	cancel context.CancelFunc
	dir    string
	fired  bool
}

func (c *cancelOnDirReadFS) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := fs.ReadDir(c.FS, name)
	if err == nil && !c.fired && name == c.dir {
		c.fired = true
		c.cancel()
	}
	return entries, nil
}

// TestLoadIgnoreSetStopsBetweenEntries pins the promptness half the error-path
// check cannot see: a cancellation landing after a directory was successfully
// read keeps delivering that directory's remaining entries with a nil error,
// and no file is ever opened again, so nothing observes the cancellation. The
// walk must still report it rather than a partial rule set with a nil error.
func TestLoadIgnoreSetStopsBetweenEntries(t *testing.T) {
	t.Run("between entries", func(t *testing.T) {
		tree := fstest.MapFS{".gitignore": &fstest.MapFile{Data: []byte("root.log\n")}}
		for i := range 200 {
			name := "d/f" + string(rune('a'+i%26)) + string(rune('0'+i/26)) + ".txt"
			tree[name] = &fstest.MapFile{Data: []byte("x")}
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fsys := cancelFS{ctx: ctx, fsys: &cancelOnDirReadFS{FS: tree, cancel: cancel, dir: "d"}}
		set, err := loadIgnoreSet(ctx, fsys, nil, newGlobBudget("glob"), wholeBaseIgnoreScope())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("loadIgnoreSet cancelled mid-directory = (%v, %v), want context.Canceled", set, err)
		}
	})
	t.Run("stops promptly mid-walk", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		counter := &countingFS{FS: globCancelTree(), cancelOn: 2, cancel: cancel}
		if _, err := loadIgnoreSet(ctx, cancelFS{ctx: ctx, fsys: counter}, nil, newGlobBudget("glob"), wholeBaseIgnoreScope()); !errors.Is(err, context.Canceled) {
			t.Fatalf("loadIgnoreSet cancelled mid-walk = %v, want context.Canceled", err)
		}
		if counter.calls > counter.cancelOn+2 {
			t.Fatalf("discovery kept walking after cancellation: %d ReadDir calls", counter.calls)
		}
	})
}

// TestGlobWithBudgetRefusesANilBudget pins the entry-point half of the nil
// budget finding: a caller that omits the budget gets an error, not a panic
// via budget.full(), budget.listing() or budget.match() deeper in the walk.
func TestGlobWithBudgetRefusesANilBudget(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "needle.txt"), "x")

	matches, excluded, err := NewLocalExecutionEnvironment(root).GlobWithBudget(t.Context(), "**/needle.txt", root, true, nil)
	if err == nil {
		t.Fatalf("GlobWithBudget with a nil budget = (%v, %d, nil), want an error", matches, excluded)
	}
}

// TestSandboxedGlobReportsCancellation covers the arm the off-sandbox tests
// never reach: sandboxed sessions run the same walk over a secureDirFS, and a
// cancellation there must surface as an error too rather than as a
// plausible-looking empty result.
func TestSandboxedGlobReportsCancellation(t *testing.T) {
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)
	nest := filepath.Join(worktree, "deep", "nest")
	mkdirAll(t, nest)
	writeTestFile(t, filepath.Join(nest, "needle.txt"), "x")

	// Sanity: the same glob finds the file when nobody cancels it, so a
	// cancelled empty result cannot be mistaken for "there was nothing here".
	found, _, err := env.GlobWithExclusions(t.Context(), "**/needle.txt", worktree, true)
	if err != nil || len(found) != 1 {
		t.Fatalf("sandboxed glob = (%v, %v), want the one needle", found, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	matches, excluded, err := env.GlobWithExclusions(ctx, "**/needle.txt", worktree, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("sandboxed GlobWithExclusions with a cancelled context = (%v, %d, %v), want context.Canceled", matches, excluded, err)
	}
	if matches != nil {
		t.Fatalf("sandboxed GlobWithExclusions after cancellation returned %v, want no matches", matches)
	}
}

// TestGlobMatchExcludedReportsCancellation covers the post-walk exclusion
// filter: a cancellation landing between the walk and the filter must be
// reported rather than answered as a plausible result with a nil error —
// the failure mode the walk itself no longer has.
func TestGlobMatchExcludedReportsCancellation(t *testing.T) {
	ignores := loadIgnoreSetFromLines(t, ".", "dir/")

	if drop, err := globMatchExcluded(t.Context(), fstest.MapFS{}, ignores, "dir", fs.ModeDir); err != nil || !drop {
		t.Fatalf("globMatchExcluded(dir) = (%v, %v), want (true, nil)", drop, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	drop, err := globMatchExcluded(ctx, fstest.MapFS{}, ignores, "dir", fs.ModeDir)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("globMatchExcluded after cancellation = (%v, %v), want context.Canceled", drop, err)
	}
	if drop {
		t.Fatalf("globMatchExcluded after cancellation = true, want false")
	}
}

// TestSortPathsByMtimeDescStopsOnCancellation pins the last uncancellable
// stretch of the glob: stat'ing a large result set to order it. The check has
// to sit inside the stat loop, so cancelling part-way through stops the
// remaining stats rather than only being noticed once they are all done.
func TestSortPathsByMtimeDescStopsOnCancellation(t *testing.T) {
	paths := mtimeFixture(t, 10)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stats := 0
	stubSortPathStat(t, func(string) {
		stats++
		if stats == 3 {
			cancel()
		}
	})

	err := sortPathsByMtimeDesc(ctx, paths)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("sortPathsByMtimeDesc cancelled part-way = %v, want context.Canceled", err)
	}
	if stats > 3 {
		t.Fatalf("sort kept stat'ing after cancellation: %d of %d stats", stats, len(paths))
	}
}

// stubGlobBaseFS interposes on the fs.FS the off-sandbox glob walks, so a test
// can drive the exported entry point over a filesystem it controls, and
// restores the seam when the test ends.
func stubGlobBaseFS(t *testing.T, open func(ctx context.Context, dir string, budget *GlobBudget) fs.FS) {
	t.Helper()
	orig := globBaseFS
	globBaseFS = open
	t.Cleanup(func() { globBaseFS = orig })
}

// writeScopingFixtureAt builds a tree that exercises every unscoped-search
// noise source named in the bug report: VCS internals (.git), a worktree
// scratch dir (.claude/worktrees/x), a gitignored dependency dir
// (node_modules), a gitignored file pattern (*.log), and one ordinary tracked
// file (src/main.go) that must always survive filtering. It writes into an
// existing directory so callers that need a specific root (e.g. a sandboxed
// worktree) can use the fixture without a fresh t.TempDir().
func writeScopingFixtureAt(t *testing.T, dir string) {
	t.Helper()
	files := map[string]string{
		".gitignore":                      "node_modules/\n*.log\n",
		".git/HEAD":                       "ref: refs/heads/main\n",
		".claude/worktrees/x/scratch.txt": "scratch\n",
		"node_modules/pkg/index.js":       "module.exports = {}\n",
		"build.log":                       "build output\n",
		"src/main.go":                     "package main\n",
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		mkdirAll(t, filepath.Dir(full))
		writeTestFile(t, full, content)
	}
}

// grepArm is one environment and the grep entry point a folded test pins.
type grepArm struct {
	envArm
	grep func(env *LocalExecutionEnvironment, pattern, path, globFilter string, maxResults int, outputMode string) (string, error)
}

// grepArms returns the plain and sandboxed grep entry points a folded test
// runs its body against.
func grepArms() []grepArm {
	return []grepArm{
		{
			envArm: plainEnvArm(),
			grep: func(env *LocalExecutionEnvironment, pattern, path, globFilter string, maxResults int, outputMode string) (string, error) {
				return env.grepNative(context.Background(), pattern, path, globFilter, false, maxResults, outputMode)
			},
		},
		{
			envArm: sandboxedEnvArm(),
			grep: func(env *LocalExecutionEnvironment, pattern, path, globFilter string, maxResults int, outputMode string) (string, error) {
				return env.Grep(context.Background(), pattern, path, globFilter, false, maxResults, outputMode)
			},
		},
	}
}

// TestGlob_ScopedDefaultsExcludeDotAndIgnoredPaths pins both arms' default
// glob scoping: the tracked file survives while VCS internals, worktree
// scratch dirs, gitignored dependency dirs and gitignored file patterns stay
// out. The sandboxed arm routes through sandboxFS.glob (env.Sandbox set),
// which duplicates rather than shares the off path's exclusion wiring in
// securepath_browse.go — without it a divergence between the two
// implementations would go undetected.
func TestGlob_ScopedDefaultsExcludeDotAndIgnoredPaths(t *testing.T) {
	t.Parallel()
	for _, arm := range envArms() {
		t.Run(arm.name, func(t *testing.T) {
			env, dir := arm.build(t)
			writeScopingFixtureAt(t, dir)

			got, err := env.Glob(t.Context(), "**/*", dir)
			if err != nil {
				t.Fatalf("Glob: %v", err)
			}

			for _, want := range []string{"main.go"} {
				found := false
				for _, m := range got {
					if strings.HasSuffix(m, want) {
						found = true
					}
				}
				if !found {
					t.Fatalf("expected tracked file %q in default (scoped) glob results, got: %v", want, got)
				}
			}

			for _, noise := range []string{".git", ".claude", "node_modules", "build.log"} {
				for _, m := range got {
					if strings.Contains(m, noise) {
						t.Fatalf("expected %q to be excluded from default glob results, but found %q in: %v", noise, m, got)
					}
				}
			}
		})
	}
}

// TestGlob_IncludeIgnoredRestoresScopedPaths pins both arms' include_ignored
// behaviour: passing true restores every path the defaults excluded.
func TestGlob_IncludeIgnoredRestoresScopedPaths(t *testing.T) {
	t.Parallel()
	for _, arm := range envArms() {
		t.Run(arm.name, func(t *testing.T) {
			env, dir := arm.build(t)
			writeScopingFixtureAt(t, dir)

			got, err := env.Glob(t.Context(), "**/*", dir, true)
			if err != nil {
				t.Fatalf("Glob: %v", err)
			}

			for _, want := range []string{".git", ".claude", "node_modules", "build.log"} {
				found := false
				for _, m := range got {
					if strings.Contains(m, want) {
						found = true
					}
				}
				if !found {
					t.Fatalf("expected include_ignored=true to restore %q, got: %v", want, got)
				}
			}
		})
	}
}

// TestGrepNative_ScopedDefaultsExcludeDotAndIgnored pins both arms' default
// grep scoping: a common needle in every fixture file surfaces only the
// ordinary tracked file. The sandboxed arm routes through sandboxFS.grepNative
// (env.Sandbox set), which is the code path a real sandboxed session always
// uses for grep — see LocalExecutionEnvironment.Grep.
func TestGrepNative_ScopedDefaultsExcludeDotAndIgnored(t *testing.T) {
	t.Parallel()
	for _, arm := range grepArms() {
		t.Run(arm.name, func(t *testing.T) {
			env, dir := arm.build(t)
			writeScopingFixtureAt(t, dir)
			// Overwrite every fixture file's content with a common needle so a
			// single grep pattern would match all of them if scoping failed to
			// exclude any.
			for _, rel := range []string{
				".git/HEAD",
				".claude/worktrees/x/scratch.txt",
				"node_modules/pkg/index.js",
				"build.log",
				"src/main.go",
			} {
				full := filepath.Join(dir, filepath.FromSlash(rel))
				writeTestFile(t, full, "needle\n")
			}

			result, err := arm.grep(env, "needle", dir, "", 100, "files_with_matches")
			if err != nil {
				t.Fatalf("grep: %v", err)
			}

			if !strings.Contains(result, "main.go") {
				t.Fatalf("expected tracked file to match, got: %q", result)
			}
			for _, noise := range []string{".git", ".claude", "node_modules", "build.log"} {
				if strings.Contains(result, noise) {
					t.Fatalf("expected %q to be excluded from grep results, got: %q", noise, result)
				}
			}
		})
	}
}

// TestGrepNative_GlobFilterSelectsHiddenAndIgnoredFiles pins the adopted
// ripgrep -g override semantics (#6201) on both arms: an explicit glob filter
// selects the dot-prefixed and gitignored FILES it names, so they are searched
// instead of dropped by the defaults. The override never un-prunes a
// directory — hidden and gitignored directories stay excluded even when the
// filter matches a file inside them, exactly as ripgrep behaves — and with no
// filter the defaults hold unchanged (pinned by the test above). The sandboxed
// arm mirrors the plain path through sandboxFS.grepNative, which shares the
// walk but must be pinned separately: it is the code path a real sandboxed
// session always uses.
func TestGrepNative_GlobFilterSelectsHiddenAndIgnoredFiles(t *testing.T) {
	t.Parallel()
	for _, arm := range grepArms() {
		t.Run(arm.name, func(t *testing.T) {
			env, dir := arm.build(t)
			writeScopingFixtureAt(t, dir)
			// A hidden file at a visited level; every file that could match gets
			// the needle so one pattern surfaces exactly what scoping lets
			// through.
			for _, rel := range []string{".hidden-probe", "build.log", "node_modules/pkg/index.js", "src/main.go"} {
				full := filepath.Join(dir, filepath.FromSlash(rel))
				writeTestFile(t, full, "needle\n")
			}

			// The filter names the gitignored file: it is searched, and nothing else is.
			result, err := arm.grep(env, "needle", dir, "build.log", 100, "files_with_matches")
			if err != nil {
				t.Fatalf("grep(build.log): %v", err)
			}
			if !strings.Contains(result, "build.log") {
				t.Fatalf("expected the gitignored file named by the glob filter to be searched, got: %q", result)
			}
			if strings.Contains(result, "main.go") {
				t.Fatalf("expected the glob filter to select only build.log, got: %q", result)
			}

			// The filter names the hidden file: it is searched.
			result, err = arm.grep(env, "needle", dir, ".hidden-probe", 100, "files_with_matches")
			if err != nil {
				t.Fatalf("grep(.hidden-probe): %v", err)
			}
			if !strings.Contains(result, ".hidden-probe") {
				t.Fatalf("expected the hidden file named by the glob filter to be searched, got: %q", result)
			}

			// A filter matching a basename inside a pruned directory resurrects
			// nothing: node_modules is a gitignored directory, so its file stays
			// excluded however the filter names it.
			result, err = arm.grep(env, "needle", dir, "index.js", 100, "files_with_matches")
			if err != nil {
				t.Fatalf("grep(index.js): %v", err)
			}
			if strings.Contains(result, "node_modules") {
				t.Fatalf("expected a gitignored directory to stay pruned despite a filter naming a file inside it, got: %q", result)
			}
		})
	}
}

// TestSandboxedGrepNative_GlobFilterNeverSurfacesAMaskedPath pins the one
// hard constraint of the override (#6201): a positive glob never surfaces a
// masked permission-boundary path. The masked check runs before the filter is
// consulted, so a file in a denylisted directory stays excluded no matter what
// the filter names, while an unmasked file the same filter names is searched.
func TestSandboxedGrepNative_GlobFilterNeverSurfacesAMaskedPath(t *testing.T) {
	t.Parallel()
	env, home, _ := sandboxedEnvWithDenylist(t, sandbox.ModeReadOnly, filepath.Join("~", "vault"))
	mkdirAll(t, filepath.Join(home, "vault"))
	writeTestFile(t, filepath.Join(home, "vault", "needle.txt"), "needle\n")
	writeTestFile(t, filepath.Join(home, "needle.txt"), "needle\n")

	result, err := env.Grep(context.Background(), "needle", home, "needle.txt", false, 100, "files_with_matches")
	if err != nil {
		t.Fatalf("Grep(needle.txt): %v", err)
	}
	if strings.Contains(result, "vault") {
		t.Fatalf("expected the masked path to stay excluded despite the glob filter naming a file inside it, got: %q", result)
	}
	if !strings.Contains(result, "needle.txt") {
		t.Fatalf("expected the unmasked file the filter names to be searched, got: %q", result)
	}
}

// TestGlobWithExclusions_FullyFilteredReportsExcludedCount proves D2 on both
// arms: a glob pattern that only matches paths the default dotfile/gitignore
// exclusion drops returns zero matches AND a non-zero excluded count, so a
// caller can tell "genuinely nothing matched" apart from "everything matched
// was filtered out". include_ignored=true must restore both the match and
// report zero excluded (nothing was filtered).
func TestGlobWithExclusions_FullyFilteredReportsExcludedCount(t *testing.T) {
	t.Parallel()
	for _, arm := range envArms() {
		t.Run(arm.name, func(t *testing.T) {
			env, dir := arm.build(t)
			writeScopingFixtureAt(t, dir)

			matches, excluded, err := env.GlobWithExclusions(t.Context(), "node_modules/**/*.js", dir, false)
			if err != nil {
				t.Fatalf("GlobWithExclusions: %v", err)
			}
			if len(matches) != 0 {
				t.Fatalf("expected no matches (node_modules is gitignored), got: %v", matches)
			}
			if excluded == 0 {
				t.Fatal("expected a non-zero excluded count for a fully-filtered glob")
			}

			matches, excluded, err = env.GlobWithExclusions(t.Context(), "node_modules/**/*.js", dir, true)
			if err != nil {
				t.Fatalf("GlobWithExclusions include_ignored: %v", err)
			}
			if len(matches) != 1 {
				t.Fatalf("expected include_ignored=true to restore the match, got: %v", matches)
			}
			if excluded != 0 {
				t.Fatalf("expected excluded=0 when include_ignored is set, got %d", excluded)
			}
		})
	}
}

// TestGrepNative_FullyFilteredReportsExclusion proves D2's grep half on both
// arms: a pattern that only matches inside a gitignored path (node_modules)
// returns an explanatory "0 matches; N ... excluded" string rather than a bare
// "", which would be indistinguishable from a genuine no-match.
func TestGrepNative_FullyFilteredReportsExclusion(t *testing.T) {
	t.Parallel()
	for _, arm := range grepArms() {
		t.Run(arm.name, func(t *testing.T) {
			env, dir := arm.build(t)
			writeScopingFixtureAt(t, dir)

			result, err := arm.grep(env, "module\\.exports", dir, "", 100, "content")
			if err != nil {
				t.Fatalf("grep: %v", err)
			}
			if result == "" {
				t.Fatal("expected an explanatory message, not a bare empty string, for a fully-excluded grep")
			}
			if !strings.Contains(result, "0 matches") || !strings.Contains(result, "excluded") {
				t.Fatalf("expected an exclusion explanation, got: %q", result)
			}
		})
	}
}

// TestBestEffortCount pins the best-effort disclosure rule the grep count
// sites share: a successful count passes through (even under a cancelled
// context — the call sites check cancellation themselves afterward), a count
// that failed while the search was cancelled reports the cancellation, and
// any other failure reads as zero so a failed listing is never disclosed as
// an empty one.
func TestBestEffortCount(t *testing.T) {
	t.Parallel()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	countErr := errors.New("listing failed")
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		count   int
		err     error
		want    int
		wantErr error
	}{
		{name: "success passes through", ctx: context.Background(), count: 7, want: 7},
		{name: "success under a cancelled context still passes through", ctx: cancelled, count: 3, want: 3},
		{name: "failure with a live context reads as zero", ctx: context.Background(), err: countErr, want: 0},
		{name: "failure under cancellation reports the cancellation", ctx: cancelled, err: countErr, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := bestEffortCount(tc.ctx, func() (int, error) { return tc.count, tc.err })
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("bestEffortCount error = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("bestEffortCount = %d, want %d", got, tc.want)
			}
		})
	}
}

// globLoopFixture builds a tree holding one real match plus a directory
// symlink that points back at the tree root — the shape /proc/<pid>/root has,
// where following the link re-enters the tree it lives in. It returns the
// fixture root and the absolute path of the one file a `**` glob should match.
func globLoopFixture(t *testing.T) (root, wantMatch string) {
	t.Helper()
	root = t.TempDir()
	nest := filepath.Join(root, "deep", "nest")
	mkdirAll(t, nest)
	wantMatch = filepath.Join(nest, "needle.txt")
	writeTestFile(t, wantMatch, "found\n")
	if err := os.Symlink(root, filepath.Join(root, "deep", "loop")); err != nil {
		t.Skipf("directory symlinks unavailable on this platform: %v", err)
	}
	return root, wantMatch
}

// globAliasFixture builds the shape this repo's own fleet layout documents:
// one real directory of sources reachable under a second name through a
// directory symlink (node_modules/lib -> ../packages/lib). The link points
// sideways, never at one of its own ancestors, so nothing here is a cycle and
// every source file must be reported under both names.
func globAliasFixture(t *testing.T) (root string, wantBothPaths []string) {
	t.Helper()
	root = t.TempDir()
	sources := filepath.Join(root, "packages", "lib")
	mkdirAll(t, sources)
	for _, name := range []string{"a.ts", "b.ts"} {
		writeTestFile(t, filepath.Join(sources, name), "export {}\n")
	}
	mkdirAll(t, filepath.Join(root, "node_modules"))
	if err := os.Symlink(filepath.Join("..", "packages", "lib"), filepath.Join(root, "node_modules", "lib")); err != nil {
		t.Skipf("directory symlinks unavailable on this platform: %v", err)
	}
	return root, []string{
		filepath.Join(root, "node_modules", "lib", "a.ts"),
		filepath.Join(root, "node_modules", "lib", "b.ts"),
		filepath.Join(root, "packages", "lib", "a.ts"),
		filepath.Join(root, "packages", "lib", "b.ts"),
	}
}

// sortedCopy returns paths in lexical order, so a test can compare match sets
// without depending on the newest-mtime-first order Glob returns them in.
func sortedCopy(paths []string) []string {
	out := slices.Clone(paths)
	slices.Sort(out)
	return out
}

// TestGlobDoesNotTraverseDirectorySymlinkLoops is the unit-scale reproduction
// of #369: find_files with a `**` pattern rooted at / never returned because
// the walk followed /proc/<pid>/root back to / and recursed. The glob must
// terminate and must report the single real match, not the copies reachable
// through the loop.
func TestGlobDoesNotTraverseDirectorySymlinkLoops(t *testing.T) {
	t.Parallel()
	root, wantMatch := globLoopFixture(t)

	// t.Context() is cancelled when the test ends, so a walk that ignores the
	// loop bound unwinds instead of spinning on past the failure.
	ctx := t.Context()

	type outcome struct {
		matches []string
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		matches, err := NewLocalExecutionEnvironment(root).Glob(ctx, "**/needle.txt", root, true)
		done <- outcome{matches, err}
	}()

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("Glob over a symlink loop: %v", got.err)
		}
		if want := []string{wantMatch}; !reflect.DeepEqual(got.matches, want) {
			t.Fatalf("Glob over a symlink loop = %v, want %v (the loop must not be traversed)", got.matches, want)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Glob over a directory symlink loop did not terminate")
	}
}

// TestGlobReportsMatchesThroughANonCyclicDirectorySymlink pins the cost of
// getting termination wrong: refusing every directory symlink (rather than
// only the ones that re-enter the walk) silently drops every file reachable
// through a node_modules-style link, which is exactly how this repo's own
// fleets are laid out. Both names for the same sources must match.
func TestGlobReportsMatchesThroughANonCyclicDirectorySymlink(t *testing.T) {
	t.Parallel()
	root, want := globAliasFixture(t)

	got, err := NewLocalExecutionEnvironment(root).Glob(t.Context(), "**/*.ts", root)
	if err != nil {
		t.Fatalf("Glob over an aliased directory: %v", err)
	}
	if gotSorted := sortedCopy(got); !reflect.DeepEqual(gotSorted, want) {
		t.Fatalf("Glob(**/*.ts) = %v, want %v (matches through the symlinked name must not be dropped)", gotSorted, want)
	}
}

// TestGlobLiteralAndWildcardSegmentsAgreeThroughASymlink covers the
// self-inconsistency the same over-broad rule produced: doublestar never
// consults directory-ness for the meta-free prefix of a pattern, so a
// literally-spelled symlinked directory was traversed while a wildcard segment
// naming that same directory was not. Spelling must not change the answer.
func TestGlobLiteralAndWildcardSegmentsAgreeThroughASymlink(t *testing.T) {
	t.Parallel()
	root, _ := globAliasFixture(t)
	env := NewLocalExecutionEnvironment(root)

	literal, err := env.Glob(t.Context(), "node_modules/lib/*.ts", root)
	if err != nil {
		t.Fatalf("Glob with a literal symlinked segment: %v", err)
	}
	wildcard, err := env.Glob(t.Context(), "node_modules/*/*.ts", root)
	if err != nil {
		t.Fatalf("Glob with a wildcard segment: %v", err)
	}
	if len(literal) == 0 {
		t.Fatalf("Glob(node_modules/lib/*.ts) = %v, want the two sources behind the link", literal)
	}
	if !reflect.DeepEqual(sortedCopy(literal), sortedCopy(wildcard)) {
		t.Fatalf("Glob(node_modules/lib/*.ts) = %v but Glob(node_modules/*/*.ts) = %v; the two spellings must agree",
			sortedCopy(literal), sortedCopy(wildcard))
	}
}

// TestGlobWalkFSBoundsAFilesystemWithoutFileIdentity covers the backstop for
// the case cycle detection cannot serve: a filesystem whose entries carry no
// (device, inode) identity to compare. The walk is bounded by how many
// listings it makes there, and running out says so rather than handing back
// the short list it happened to collect.
func TestGlobWalkFSBoundsAFilesystemWithoutFileIdentity(t *testing.T) {
	t.Parallel()
	tree := fstest.MapFS{"dir/file.txt": &fstest.MapFile{Data: []byte("x")}}
	if info, err := fs.Stat(tree, "dir"); err != nil || hasFileIdentity(info) {
		t.Fatalf("fstest.MapFS should carry no file identity: (%v, %v)", info, err)
	}

	w := &globWalkFS{FS: tree, ctx: t.Context(), budget: newGlobBudget("glob")}
	if _, err := w.ReadDir("dir"); err != nil {
		t.Fatalf("first listing: %v", err)
	}
	w.budget.listings = maxGlobDirListings
	_, err := w.ReadDir("dir")
	if err == nil {
		t.Fatal("listing past the bound succeeded, want a refusal")
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("listing past the bound reported %v, which the walk skips silently; it must fail the glob", err)
	}
}

// TestGlobWalkFSKnowsWhenIdentityIsAvailable pins the discrimination the
// backstop turns on: identity decides how running out of budget is EXPLAINED,
// not whether a listing counts toward it. An os-backed filesystem is bounded
// by the cycle check too, so its listings are charged to the budget exactly
// like an identity-less filesystem's — only the message a refusal gives once
// the bound trips differs.
func TestGlobWalkFSKnowsWhenIdentityIsAvailable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	mkdirAll(t, filepath.Join(root, "sub"))
	w := &globWalkFS{FS: os.DirFS(root), ctx: t.Context(), budget: newGlobBudget("glob")}
	if _, err := w.ReadDir("sub"); err != nil {
		t.Fatalf("listing an os-backed directory: %v", err)
	}
	if w.budget.listings != 1 {
		t.Fatalf("os-backed listing charged %d to the budget, want 1", w.budget.listings)
	}
	info, err := fs.Stat(w.FS, "sub")
	if err != nil {
		t.Fatalf("stat sub: %v", err)
	}
	if !hasFileIdentity(info) {
		t.Fatalf("an os-backed directory must carry file identity")
	}
}

// TestSortPathsByMtimeDescStatsEachPathOnce guards the post-walk phase against
// the shape it had before: two Stat calls inside the sort comparator, so an
// n-path result cost O(n log n) stats and a large one spent seconds in an
// uninterruptible sort. Decorating once means exactly one stat per path.
// Not parallel: it replaces sortPathStat.
func TestSortPathsByMtimeDescStatsEachPathOnce(t *testing.T) {
	paths := mtimeFixture(t, 8)

	counts := map[string]int{}
	stubSortPathStat(t, func(p string) { counts[p]++ })

	if err := sortPathsByMtimeDesc(t.Context(), paths); err != nil {
		t.Fatalf("sortPathsByMtimeDesc: %v", err)
	}
	if len(counts) != len(paths) {
		t.Fatalf("stat'ed %d distinct paths, want %d", len(counts), len(paths))
	}
	for p, n := range counts {
		if n != 1 {
			t.Errorf("stat(%s) called %d times, want 1", p, n)
		}
	}
}

// TestSortPathsByMtimeDescOrdersNewestFirst pins the ordering contract the
// decorate-sort-undecorate rewrite has to preserve.
func TestSortPathsByMtimeDescOrdersNewestFirst(t *testing.T) {
	t.Parallel()
	paths := mtimeFixture(t, 4)
	// Age them in reverse: paths[0] oldest ... paths[3] newest.
	base := time.Now().Add(-time.Hour)
	for i, p := range paths {
		when := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}
	shuffled := []string{paths[1], paths[3], paths[0], paths[2]}
	if err := sortPathsByMtimeDesc(t.Context(), shuffled); err != nil {
		t.Fatalf("sortPathsByMtimeDesc: %v", err)
	}
	want := []string{paths[3], paths[2], paths[1], paths[0]}
	if !reflect.DeepEqual(shuffled, want) {
		t.Fatalf("sortPathsByMtimeDesc = %v, want newest first %v", shuffled, want)
	}
}

// Files removed between the match and the sort have no modification time, so
// they come back in path order.
func TestSortPathsByMtimeDescOrdersMissingFilesByPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, b, c := filepath.Join(dir, "a"), filepath.Join(dir, "b"), filepath.Join(dir, "c")
	paths := []string{c, a, b}
	if err := sortPathsByMtimeDesc(t.Context(), paths); err != nil {
		t.Fatal(err)
	}
	if want := []string{a, b, c}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("sortPathsByMtimeDesc = %v, want %v", paths, want)
	}
}

// stubSortPathStat interposes on the stat seam sortPathsByMtimeDesc uses,
// reporting every path it stats to observe before delegating to the real stat,
// and restores the seam when the test ends.
func stubSortPathStat(t *testing.T, observe func(path string)) {
	t.Helper()
	orig := sortPathStat
	sortPathStat = func(p string) (os.FileInfo, error) {
		observe(p)
		return orig(p)
	}
	t.Cleanup(func() { sortPathStat = orig })
}

// mtimeFixture creates n files and returns their absolute paths.
func mtimeFixture(t *testing.T, n int) []string {
	t.Helper()
	dir := t.TempDir()
	paths := make([]string, 0, n)
	for i := range n {
		p := filepath.Join(dir, string(rune('a'+i))+".txt")
		writeTestFile(t, p, "x")
		paths = append(paths, p)
	}
	return paths
}

// listCountingFS counts every directory listing a walk makes of it, so a test
// can assert on how much walking a pattern costs rather than only on what it
// found. A listing count is the resource the shared-walk change exists to spend
// once instead of once per brace alternative, and unlike elapsed time it does
// not depend on host load.
type listCountingFS struct {
	fs.FS
	dirs []string
}

func (c *listCountingFS) ReadDir(name string) ([]fs.DirEntry, error) {
	c.dirs = append(c.dirs, name)
	return fs.ReadDir(c.FS, name)
}

func (c *listCountingFS) Stat(name string) (fs.FileInfo, error) { return fs.Stat(c.FS, name) }

// globBraceTree builds the shape a brace expansion's alternatives overlap on: a
// tree several levels deep whose files sort into more than one extension group,
// nested .gitignore files carrying an exclusion and a negation, and a dot
// directory the default exclusion drops.
//
// It is built entirely in t.TempDir(), because the equivalence these tests check
// is a property of the pattern handling, not of this repository. A live checkout
// would make the test's runtime follow the developer's working tree and let a
// concurrent edit change the tree between two walks (#6649). The fixture carries
// a file whose name holds braces, so a path is proven to be matched literally
// and never re-expanded, and a noise directory no pattern here selects, standing
// in for the unrelated content a real working tree holds.
func globBraceTree(t *testing.T) (root string) {
	t.Helper()
	root = t.TempDir()
	write := func(rel, data string) {
		full := filepath.Join(root, filepath.FromSlash(rel))
		mkdirAll(t, filepath.Dir(full))
		writeTestFile(t, full, data)
	}
	write(".gitignore", "*.log\n!keep.log\n")
	for _, pkg := range []string{"alpha", "beta", "gamma", "delta", "epsilon", "zeta"} {
		write(pkg+"/a.go", "package a\n")
		write(pkg+"/a.md", "doc\n")
		write(pkg+"/sub/b.go", "package b\n")
		write(pkg+"/sub/b.md", "doc\n")
		write(pkg+"/sub/deep/c.go", "package c\n")
		write(pkg+"/skip.log", "log\n")
		write(pkg+"/keep.log", "keep\n")
		write(pkg+"/.hidden/h.go", "package h\n")
		if pkg == "alpha" || pkg == "beta" {
			write(pkg+"/.gitignore", "*.md\n!README.md\n")
			write(pkg+"/README.md", "readme\n")
		}
	}
	write("top.go", "package top\n")
	write("top.md", "doc\n")
	write("alpha/a{b,c}.go", "package alpha\n")
	write("noise/unrelated.txt", "not part of any pattern here\n")
	write("noise/scratch{1,2}.log", "ignored by the root rules file\n")
	return root
}

// globPerPatternResult is the answer the per-pattern loop produced before the
// walk was shared: each expanded pattern walked separately, its matches
// filtered and counted one at a time, with duplicates dropped after filtering.
// The shared walk has to reproduce it exactly, so these tests compare against it
// rather than against hand-written expectations.
func globPerPatternResult(t *testing.T, root, pattern string, includeIgnored bool) (matches []string, excluded int) {
	t.Helper()
	patterns, err := expandSearchPattern(pattern)
	if err != nil {
		t.Fatalf("expandSearchPattern(%q): %v", pattern, err)
	}
	budget := NewGlobBudget()
	fsys := cancelFS{ctx: t.Context(), fsys: globBaseFS(t.Context(), root, budget)}
	var ignores *ignoreSet
	if !includeIgnored {
		ignores, err = loadIgnoreSet(t.Context(), fsys, nil, budget, ignoreScopeForPatterns(patterns))
		if err != nil {
			t.Fatalf("loadIgnoreSet: %v", err)
		}
	}
	seen := make(map[string]struct{})
	for _, p := range patterns {
		found, merr := globMatches(t.Context(), fsys, p, budget)
		if merr != nil {
			t.Fatalf("globMatches(%q): %v", p, merr)
		}
		for _, m := range found {
			if !includeIgnored {
				drop, derr := globMatchExcluded(t.Context(), fsys, ignores, m.path, m.mode)
				if derr != nil {
					t.Fatalf("globMatchExcluded(%q): %v", m.path, derr)
				}
				if drop {
					excluded++
					continue
				}
			}
			abs := filepath.Join(root, m.path)
			if _, ok := seen[abs]; ok {
				continue
			}
			seen[abs] = struct{}{}
			matches = append(matches, abs)
		}
	}
	if err := sortPathsByMtimeDesc(t.Context(), matches); err != nil {
		t.Fatalf("sortPathsByMtimeDesc: %v", err)
	}
	return matches, excluded
}

// TestGlobExclusionDoesNotRestatTheWalk pins the cost shape of the default
// exclusion path: a match's directory-ness arrives from the walk's own
// directory entry, so filtering the matches against the .gitignore rules
// spends no stat of its own. Both arms below walk the same tree under the
// same patterns — only the filter differs — so any extra stat the filtered
// arm spends is the filter re-asking a question the walk already answered.
func TestGlobExclusionDoesNotRestatTheWalk(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, rel := range []string{
		"a/one.txt", // one single-pattern walk
		"b/two.txt", // a second single with a different root
		"src/x.txt", // one shared walk under src
		"src/y.md",
	} {
		full := filepath.Join(root, rel)
		mkdirAll(t, filepath.Dir(full))
		writeTestFile(t, full, "x")
	}
	// The two rootless singles keep their own walks; the two src patterns
	// share one. A nil ignoreSet keeps the filter running (it drops nothing)
	// while leaving both arms' walk floors identical.
	patterns := []string{"a/*.txt", "b/*.txt", "src/**/*.txt", "src/**/*.md"}

	run := func(includeIgnored bool) (matches []string, stats int) {
		counted := &countingFS{FS: os.DirFS(root)}
		matches, _, err := globExpandedMatches(t.Context(), counted, root, patterns, includeIgnored, nil, newGlobBudget("glob"), nil)
		if err != nil {
			t.Fatalf("globExpandedMatches(includeIgnored=%v): %v", includeIgnored, err)
		}
		return matches, counted.stats
	}
	kept, keptStats := run(true)
	filtered, filteredStats := run(false)

	if !slices.Equal(filtered, kept) {
		t.Fatalf("the exclusion filter changed the matches: %v, want %v", filtered, kept)
	}
	if extra := filteredStats - keptStats; extra != 0 {
		t.Fatalf("the exclusion filter spent %d stats beyond the walk it filters, want 0: each match's type is the walk's own directory entry", extra)
	}
}

// TestGlobDirOnlyIgnoreRulesFollowTheMatchType pins what the carried
// directory entry must preserve in the filter: a trailing-slash .gitignore
// rule drops a matched directory and keeps a matched file of the same name,
// through both traversal shapes.
func TestGlobDirOnlyIgnoreRulesFollowTheMatchType(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, layout []string, links [][2]string, patterns []string) (root string, matches []string, excluded int) {
		t.Helper()
		root = t.TempDir()
		writeTestFile(t, filepath.Join(root, ".gitignore"), "gen/\n")
		for _, rel := range layout {
			full := filepath.Join(root, rel)
			mkdirAll(t, filepath.Dir(full))
			writeTestFile(t, full, "x")
		}
		for _, link := range links {
			if err := os.Symlink(filepath.Join(root, link[1]), filepath.Join(root, link[0])); err != nil {
				t.Skipf("symlinks unavailable on this platform: %v", err)
			}
		}
		budget := newGlobBudget("glob")
		fsys := cancelFS{ctx: t.Context(), fsys: os.DirFS(root)}
		ignores, err := loadIgnoreSet(t.Context(), fsys, nil, budget, ignoreScopeForPatterns(patterns))
		if err != nil {
			t.Fatalf("loadIgnoreSet: %v", err)
		}
		matches, excluded, err = globExpandedMatches(t.Context(), fsys, root, patterns, false, ignores, budget, nil)
		if err != nil {
			t.Fatalf("globExpandedMatches: %v", err)
		}
		return root, matches, excluded
	}

	t.Run("single walk drops a matched directory", func(t *testing.T) {
		_, matches, excluded := run(t, []string{"gen/inner.txt"}, nil, []string{"gen"})
		if excluded != 1 {
			t.Fatalf("excluded = %d, want 1 (the directory-only rule drops the matched directory)", excluded)
		}
		if len(matches) != 0 {
			t.Fatalf("matches = %v, want none", matches)
		}
	})
	t.Run("single walk keeps a matched file the same rule text cannot drop", func(t *testing.T) {
		root, matches, excluded := run(t, []string{"gen"}, nil, []string{"gen"})
		if excluded != 0 {
			t.Fatalf("excluded = %d, want 0 (the rule is directory-only)", excluded)
		}
		want := filepath.Join(root, "gen")
		if len(matches) != 1 || matches[0] != want {
			t.Fatalf("matches = %v, want [%s]", matches, want)
		}
	})
	t.Run("shared walk drops a matched directory", func(t *testing.T) {
		root, matches, excluded := run(t, []string{"src/gen/inner.txt", "src/other"}, nil, []string{"src/**/gen", "src/**/other"})
		if excluded != 1 {
			t.Fatalf("excluded = %d, want 1 (the directory-only rule drops the matched directory)", excluded)
		}
		want := filepath.Join(root, "src", "other")
		if len(matches) != 1 || matches[0] != want {
			t.Fatalf("matches = %v, want [%s]", matches, want)
		}
	})
	t.Run("single walk drops a symlinked directory", func(t *testing.T) {
		// A directory-only rule asks about what the link points at, so the
		// filter must follow the link exactly the way its old per-match stat
		// did: the walk's entry reports the link itself.
		_, matches, excluded := run(t, []string{"real/inner.txt"}, [][2]string{{"gen", "real"}}, []string{"gen"})
		if excluded != 1 {
			t.Fatalf("excluded = %d, want 1 (the directory-only rule drops the symlinked directory)", excluded)
		}
		if len(matches) != 0 {
			t.Fatalf("matches = %v, want none", matches)
		}
	})
	t.Run("shared walk drops a symlinked directory", func(t *testing.T) {
		root, matches, excluded := run(t, []string{"src/real/inner.txt", "src/other"}, [][2]string{{"src/gen", "src/real"}}, []string{"src/**/gen", "src/**/other"})
		if excluded != 1 {
			t.Fatalf("excluded = %d, want 1 (the directory-only rule drops the symlinked directory)", excluded)
		}
		want := filepath.Join(root, "src", "other")
		if len(matches) != 1 || matches[0] != want {
			t.Fatalf("matches = %v, want [%s]", matches, want)
		}
	})
}

// TestGlobBraceExpansionMatchesEveryAlternativeIdentically is the equivalence
// half of the shared-walk change: a brace pattern must report exactly the paths,
// exclusion count and order the per-pattern loop reported, whether or not its
// alternatives overlap. Its tree is built in t.TempDir(), never taken from the
// checkout, so a developer's working tree — large, and changing under a
// concurrent editor or agent — cannot slow it or flake it (#6649).
//
// The table's axis is why a pattern does or does not share its walk. Two
// recursive alternatives under one prefix are the case the shared walk
// collapses; alternatives with different roots, a selective first component,
// one literal term, or distinct last components each exercise a different reason
// a pattern keeps its own walk, and all of them must still agree.
func TestGlobBraceExpansionMatchesEveryAlternativeIdentically(t *testing.T) {
	t.Parallel()
	root := globBraceTree(t)
	env := NewLocalExecutionEnvironment(root)

	for _, tc := range []struct {
		name    string
		pattern string
	}{
		{"overlapping recursive alternatives", "{alpha,beta}/**/*.{go,md}"},
		{"one prefix two extensions", "alpha/**/*.{go,md}"},
		{"three extensions one prefix", "alpha/**/*.{go,md,log}"},
		{"alternatives under different roots", "{top.go,top.md}"},
		{"recursive and literal alternatives", "{**/*.go,top.md}"},
		{"selective first component", "alpha/{sub,deep}/**/*.go"},
		{"alternative naming a directory", "alpha/**/{sub,deep}"},
		{"single alternative", "alpha/**/*.go"},
		{"no alternatives at all", "alpha/**/*"},
		{"trailing separator alternative", "{alpha/,beta/}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, includeIgnored := range []bool{false, true} {
				want, wantExcluded := globPerPatternResult(t, root, tc.pattern, includeIgnored)
				got, gotExcluded, err := env.GlobWithExclusions(t.Context(), tc.pattern, root, includeIgnored)
				if err != nil {
					t.Fatalf("GlobWithExclusions(%q, includeIgnored=%v): %v", tc.pattern, includeIgnored, err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("GlobWithExclusions(%q, includeIgnored=%v) = %v, want %v (the per-pattern answer it must reproduce)", tc.pattern, includeIgnored, got, want)
				}
				if gotExcluded != wantExcluded {
					t.Fatalf("GlobWithExclusions(%q, includeIgnored=%v) excluded = %d, want %d (one exclusion per pattern that selected the path)", tc.pattern, includeIgnored, gotExcluded, wantExcluded)
				}
			}
		})
	}
}

// TestGlobBraceExpansionListsOverlappingSubtreesOnce is the work half: two
// recursive alternatives sharing a prefix must cost one traversal of that
// subtree, not one each. The bound is expressed against the single-pattern walk
// over the same tree rather than against a constant, so it stays meaningful if
// the walk itself changes shape.
// Not parallel: it replaces globBaseFS.
func TestGlobBraceExpansionListsOverlappingSubtreesOnce(t *testing.T) {
	root := globBraceTree(t)
	env := NewLocalExecutionEnvironment(root)

	listings := func(pattern string) int {
		t.Helper()
		var counter *listCountingFS
		stubGlobBaseFS(t, func(ctx context.Context, dir string, budget *GlobBudget) fs.FS {
			counter = &listCountingFS{FS: boundedDirFS{FS: os.DirFS(dir), budget: budget, ctx: ctx}}
			return counter
		})
		if _, _, err := env.GlobWithBudget(t.Context(), pattern, root, true, NewGlobBudget()); err != nil {
			t.Fatalf("GlobWithBudget(%q): %v", pattern, err)
		}
		return len(counter.dirs)
	}

	single := listings("alpha/**/*.go")
	if single == 0 {
		t.Fatal("the single-pattern control made no listings; the fixture proves nothing")
	}
	// doublestar lists a directory more than once for some pattern shapes (a
	// `**` component is entered through two code paths), so the exact number is
	// its business. The contract is the direction: the brace call may not cost
	// more than one alternative's own walk, where walking each alternative
	// separately cost their sum.
	brace := listings("alpha/**/*.{go,md}")
	if brace > single {
		t.Fatalf("brace glob over one prefix made %d directory listings, want at most %d, the one-alternative walk it replaces", brace, single)
	}
	if separate := brace + listings("alpha/**/*.md"); separate <= brace {
		t.Fatalf("the two alternatives walked separately cost %d listings, want more than the shared walk's %d; the control proves nothing", separate, brace)
	}

	// Two prefixes are two subtrees, so two walks; each is still walked once
	// rather than once per alternative.
	wantTwo := single + listings("beta/**/*.go")
	if twoRoots := listings("{alpha,beta}/**/*.go"); twoRoots > wantTwo {
		t.Fatalf("brace glob over two prefixes made %d directory listings, want at most %d (one traversal per prefix)", twoRoots, wantTwo)
	}
}

// TestGlobSharedWalkRefusesWhenTheBudgetRunsOut pins the hazard a shared walk
// creates: one traversal serving several alternatives must still honour the
// call's listing budget, and must refuse rather than hand back the subtree it
// managed to list. A shared walk that quietly stopped listing would return a
// plausible-looking short answer for every alternative at once, which is exactly
// the silent-empty answer the budget exists to prevent.
// Not parallel: it replaces globBaseFS and lowers maxGlobDirListings.
func TestGlobSharedWalkRefusesWhenTheBudgetRunsOut(t *testing.T) {
	root := globBraceTree(t)
	env := NewLocalExecutionEnvironment(root)

	// Size the budget below what the call actually needs, measured rather than
	// guessed, so the refusal is provoked by the walk rather than by the
	// fixture happening to be shallow.
	full := 0
	stubGlobBaseFS(t, func(ctx context.Context, dir string, budget *GlobBudget) fs.FS {
		return countingReadDirFS{FS: boundedDirFS{FS: os.DirFS(dir), budget: budget, ctx: ctx}, n: &full}
	})
	if _, _, err := env.GlobWithBudget(t.Context(), "alpha/**/*.{go,md}", root, true, NewGlobBudget()); err != nil {
		t.Fatalf("control run: %v", err)
	}
	if full < 3 {
		t.Fatalf("the control call made %d listings; too shallow to provoke a refusal", full)
	}
	stubMaxGlobDirListings(t, full/2)

	matches, _, err := env.GlobWithBudget(t.Context(), "alpha/**/*.{go,md}", root, true, NewGlobBudget())
	budgetErr, refused := errors.AsType[*globBudgetError](err)
	if !refused {
		t.Fatalf("shared brace walk needing %d listings against a budget of %d = (%d matches, %v), want a budget refusal", full, full/2, len(matches), err)
	}
	if budgetErr.kind != budgetListings {
		t.Fatalf("refusal kind = %v, want budgetListings", budgetErr.kind)
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the budget refusal came back as %v, which a walk skips silently", err)
	}
}

// TestGlobSharedWalkSharesTheMatchCapAcrossAlternatives pins that a shared walk
// charges the call's match cap once per candidate path rather than once per
// alternative, and so shares one cap across the alternatives exactly as the
// per-pattern loop did.
// Not parallel: it lowers maxGlobMatches.
func TestGlobSharedWalkSharesTheMatchCapAcrossAlternatives(t *testing.T) {
	root := globBraceTree(t)
	env := NewLocalExecutionEnvironment(root)

	stubMaxGlobMatches(t, 3)
	budget := NewGlobBudget()
	got, _, err := env.GlobWithBudget(t.Context(), "alpha/**/*.{go,md}", root, true, budget)
	if err != nil {
		t.Fatalf("GlobWithBudget: %v", err)
	}
	if budget.TruncatedAt() != 3 {
		t.Fatalf("truncatedAt = %d, want 3 (the call-wide cap)", budget.TruncatedAt())
	}
	if len(got) == 0 {
		t.Fatal("returned no matches against a cap of 3; the cap must still admit the candidates it charged")
	}
	if len(got) > 3 {
		t.Fatalf("returned %d matches against a cap of 3", len(got))
	}
}

// TestGlobBraceExpansionNeverListsASubtreeItsPatternsCannotReach pins that
// grouping is by literal prefix plus a **-rooted remainder: a pattern whose
// first component after the prefix is selective keeps its own walk, so a shared
// cover never lists a directory that pattern's own walk would leave out. The
// fixture has a large sibling directory the pattern cannot match inside, which
// is what a too-eager cover would walk into.
// Not parallel: it replaces globBaseFS.
func TestGlobBraceExpansionNeverListsASubtreeItsPatternsCannotReach(t *testing.T) {
	root := t.TempDir()
	mkdirAll(t, filepath.Join(root, "sub", "huge"))
	writeTestFile(t, filepath.Join(root, "sub", "a.txt"), "x")
	for i := range 20 {
		writeTestFile(t, filepath.Join(root, "sub", "huge", fmt.Sprintf("bulk%02d.txt", i)), "x")
	}

	var listed []string
	stubGlobBaseFS(t, func(ctx context.Context, dir string, budget *GlobBudget) fs.FS {
		return &recordingFS{
			listCountingFS: &listCountingFS{FS: boundedDirFS{FS: os.DirFS(dir), budget: budget, ctx: ctx}},
			listed:         &listed,
		}
	})
	if _, _, err := NewLocalExecutionEnvironment(root).GlobWithBudget(t.Context(), "sub/*.{txt,md}", root, true, NewGlobBudget()); err != nil {
		t.Fatalf("GlobWithBudget: %v", err)
	}
	if len(listed) == 0 {
		t.Fatal("no directory was listed; the fixture proves nothing")
	}
	for _, dir := range listed {
		if strings.HasPrefix(dir, "sub/huge") {
			t.Fatalf("the walk listed %q; a pattern whose remainder holds no ** never reaches that subtree, so no shared cover may list it either", dir)
		}
	}
}

// TestGlobBraceExpansionRejectsAMalformedAlternative pins that sharing a walk
// does not turn a bad pattern into an empty success. A per-pattern walk gets
// that check from doublestar.GlobWalk, which validates before walking; the
// shared walk's only validator is doublestar.Match inside the visit callback,
// so it rejected a malformed alternative only where the cover walk happened to
// offer it a path. "missing/**/{a,b}[" against a base with no "missing" walked
// nowhere, matched nothing, and answered a nil error.
//
// Both tree shapes are exercised, because the empty one is what hid the defect:
// with files present the walk reached a path and the error surfaced, so a test
// over a populated tree alone would have passed against the bug.
func TestGlobBraceExpansionRejectsAMalformedAlternative(t *testing.T) {
	t.Parallel()
	empty := t.TempDir()
	populated := t.TempDir()
	for _, rel := range []string{"a.go", "sub/b.go"} {
		p := filepath.Join(populated, rel)
		mkdirAll(t, filepath.Dir(p))
		writeTestFile(t, p, "package b\n")
	}
	for _, tree := range []struct{ name, root string }{{"empty", empty}, {"populated", populated}} {
		env := NewLocalExecutionEnvironment(tree.root)
		for _, pattern := range []string{
			"missing/**/{a,b}[",
			"**/{a,b}[",
			"**/a[",
			"{**/a[,x.go}",
		} {
			t.Run(tree.name+"/"+pattern, func(t *testing.T) {
				for _, includeIgnored := range []bool{false, true} {
					matches, _, err := env.GlobWithExclusions(t.Context(), pattern, tree.root, includeIgnored)
					if err == nil {
						t.Fatalf("GlobWithExclusions(%q, includeIgnored=%v) on the %s tree = (%v, nil error), want the bad-pattern error: a malformed alternative must fail however much of the tree the walk reaches", pattern, includeIgnored, tree.name, matches)
					}
				}
			})
		}
	}
}

// recordingFS is a listCountingFS that also records every listed directory name,
// so a test can assert on which directories a walk entered rather than only how
// many.
type recordingFS struct {
	*listCountingFS
	listed *[]string
}

func (r *recordingFS) ReadDir(name string) ([]fs.DirEntry, error) {
	*r.listed = append(*r.listed, name)
	return r.listCountingFS.ReadDir(name)
}

func (r *recordingFS) Stat(name string) (fs.FileInfo, error) { return fs.Stat(r.FS, name) }

func TestExpandPatterns(t *testing.T) {
	tests := []struct {
		name      string
		pattern   string
		want      []string
		wantErr   bool
		wantLimit bool
	}{
		{name: "ordinary glob", pattern: "src/**/*.go", want: []string{"src/**/*.go"}},
		{name: "alternatives", pattern: "*.{ts,tsx,css}", want: []string{"*.ts", "*.tsx", "*.css"}},
		{name: "nested alternatives", pattern: "src/{a,{b,c}}/*.go", want: []string{"src/a/*.go", "src/b/*.go", "src/c/*.go"}},
		{name: "empty alternative", pattern: "report{,.md}", want: []string{"report", "report.md"}},
		{name: "single-term braces unwrap", pattern: "{**}", want: []string{"**"}},
		{name: "single-term braces unwrap in path", pattern: "{foo/**}/f.txt", want: []string{"foo/**/f.txt"}},
		{name: "single-term braces unwrap literal", pattern: "{a}", want: []string{"a"}},
		{name: "nested single-term braces unwrap", pattern: "{a,{b}}", want: []string{"a", "b"}},
		{name: "escaped braces", pattern: `literal\{name\}.go`, want: []string{`literal\{name\}.go`}},
		{name: "braces in character class", pattern: "*.[{a,b}]", want: []string{"*.[{a,b}]"}},
		{name: "escaped close bracket in character class", pattern: `[a\]b]{x,y}`, want: []string{`[a\]b]x`, `[a\]b]y`}},
		{name: "escaped backslash in character class", pattern: `[\\]{a,b}c`, want: []string{`[\\]ac`, `[\\]bc`}},
		{name: "trailing escape in character class", pattern: `foo[\{ts,tsx}`, want: []string{`foo[\{ts,tsx}`}},
		{name: "comma in character class", pattern: `file[{,}].{x,y}`, want: []string{`file[{,}].x`, `file[{,}].y`}},
		{name: "unmatched close brace in character class", pattern: `x[}]{a,b}`, want: []string{`x[}]a`, `x[}]b`}},
		{name: "nested character classes with braces", pattern: `{[a,b],[c,d]}`, want: []string{`[a,b]`, `[c,d]`}},
		{name: "escaped close bracket in group character class", pattern: `{[a\]b,],x}`, want: []string{`[a\]b,]`, `x`}},
		{name: "brace inside character class", pattern: `[{]a{b,c}`, want: []string{`[{]ab`, `[{]ac`}},
		{name: "dedup", pattern: `{a,a}.go`, want: []string{"a.go"}},
		{name: "malformed unmatched opening brace", pattern: "a/{b,c", wantErr: true},
		{name: "malformed unmatched closing brace", pattern: "a/b}", wantErr: true},
		{name: "malformed nested unmatched brace", pattern: "a/{b,{c,d}", wantErr: true},
		{name: "caps alternatives", pattern: strings.Repeat("{a,b}", 9), wantErr: true, wantLimit: true},
		{name: "depth limit", pattern: strings.Repeat("{a,", maxGlobPatternExpansions+1) + strings.Repeat("}", maxGlobPatternExpansions+1), wantErr: true, wantLimit: true},
		{name: "result count limit", pattern: strings.Repeat("{a,b,c}", 6), wantErr: true, wantLimit: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := expandGlobPattern(tt.pattern)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expandGlobPattern(%q) succeeded, want error", tt.pattern)
				}
				if tt.wantLimit && !strings.Contains(err.Error(), "limit") {
					t.Fatalf("expandGlobPattern(%q) error = %v, want expansion-limit error", tt.pattern, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expandGlobPattern(%q): %v", tt.pattern, err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("expandGlobPattern(%q) = %#v, want %#v", tt.pattern, got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("expandGlobPattern(%q)[%d] = %q, want %q", tt.pattern, i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestHasTopLevelComma(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{name: "comma inside nested braces", content: "{a,b}", want: false},
		{name: "comma before nested braces", content: "a,{b,c}", want: true},
		{name: "comma after nested braces", content: "a,{b,c},d", want: true},
		{name: "truncated escape in character class", content: "[a\\", want: false},
		{name: "comma inside character class", content: "[a,b]", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := hasTopLevelComma(tt.content); got != tt.want {
				t.Fatalf("hasTopLevelComma(%q) = %v, want %v", tt.content, got, tt.want)
			}
		})
	}
}

func TestFindExpandableGroup(t *testing.T) {
	tests := []struct {
		name      string
		pattern   string
		wantStart int
		wantEnd   int
		wantAlt   bool
		wantErr   bool
	}{
		{name: "truncated escape in character class", pattern: "[a\\{b}"},
		{name: "unmatched closing brace", pattern: "}", wantErr: true},
		{name: "unmatched opening brace", pattern: "{", wantErr: true},
		{name: "no braces", pattern: "no braces here"},
		{name: "brace without top-level comma", pattern: "{abc}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			start, end, alternatives, err := findExpandableGroup(tt.pattern)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("findExpandableGroup(%q) = err nil, want error", tt.pattern)
				}
				return
			}
			if err != nil {
				t.Fatalf("findExpandableGroup(%q) err = %v, want nil", tt.pattern, err)
			}
			if start != tt.wantStart || end != tt.wantEnd || alternatives != tt.wantAlt {
				t.Fatalf("findExpandableGroup(%q) = start %d end %d alternatives %v, want start %d end %d alternatives %v",
					tt.pattern, start, end, alternatives, tt.wantStart, tt.wantEnd, tt.wantAlt)
			}
		})
	}
}

func TestSplitAlternatives(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{name: "top-level comma", content: "a,b", want: []string{"a", "b"}},
		{name: "comma inside character class", content: "[a,b],c", want: []string{"[a,b]", "c"}},
		{name: "truncated escape in character class", content: "[a\\", want: []string{"[a\\"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := splitAlternatives(tt.content)
			if len(got) != len(tt.want) {
				t.Fatalf("splitAlternatives(%q) = %v, want %v", tt.content, got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Fatalf("splitAlternatives(%q)[%d] = %q, want %q", tt.content, i, got[i], tt.want[i])
				}
			}
		})
	}
}

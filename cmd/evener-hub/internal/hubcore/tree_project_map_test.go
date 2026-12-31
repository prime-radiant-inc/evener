package hubcore

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testswap"
)

// TestResolveProjectMapSkippingMissingRejectsAnUnresolvableLivePath pins that
// skipping resolution fails the whole capture, returning no map, when a live
// entry's working directory fails for a reason other than absence.
func TestResolveProjectMapSkippingMissingRejectsAnUnresolvableLivePath(t *testing.T) {
	notDirectory := filepath.Join(t.TempDir(), "regular-file")
	if err := os.WriteFile(notDirectory, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	live := []LiveEntry{
		{SessionID: "02wMz5Txv1C3Hut0M8GCeB", WorkingDir: notDirectory},
	}
	projects, err := ResolveProjectMapSkippingMissing(nil, live)
	if err == nil {
		t.Fatal("ResolveProjectMapSkippingMissing accepted an unresolvable live working directory")
	}
	if projects != nil {
		t.Fatalf("ResolveProjectMapSkippingMissing projects = %v, want nil on error", projects)
	}
}

// TestResolveProjectMapRepeatedMissingPathsBoundAllocations proves that
// repeating the same unresolvable path across metadata and live entries costs
// constant allocation work per capture. It measures allocation work, not an
// exact syscall count.
func TestResolveProjectMapRepeatedMissingPathsBoundAllocations(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing-child")
	if _, err := os.Stat(missing); err == nil {
		t.Fatalf("fixture path %q unexpectedly exists", missing)
	}
	singleMetas := []schema.SessionMeta{
		{ID: "single-meta", EnvInfo: schema.EnvironmentInfo{WorkingDir: missing}},
	}
	singleLive := []LiveEntry{
		{SessionID: "single-live", WorkingDir: missing},
	}
	const occurrences = 256
	repeatedMetas := make([]schema.SessionMeta, occurrences)
	repeatedLive := make([]LiveEntry, occurrences)
	for i := range repeatedMetas {
		repeatedMetas[i] = schema.SessionMeta{EnvInfo: schema.EnvironmentInfo{WorkingDir: missing}}
		repeatedLive[i] = LiveEntry{WorkingDir: missing}
	}
	measure := func(metas []schema.SessionMeta, live []LiveEntry) float64 {
		t.Helper()
		nonEmpty := false
		allocs := testing.AllocsPerRun(20, func() {
			if len(ResolveProjectMap(metas, live)) != 0 {
				nonEmpty = true
			}
		})
		if nonEmpty {
			t.Fatalf("ResolveProjectMap returned a project for the missing path %q", missing)
		}
		return allocs
	}
	singleAllocs := measure(singleMetas, singleLive)
	repeatedAllocs := measure(repeatedMetas, repeatedLive)
	if repeatedAllocs >= 2*singleAllocs {
		t.Fatalf("repeated allocations %g, single allocations %g", repeatedAllocs, singleAllocs)
	}
}

// TestResolveProjectMapFailedPathAcceptsCarriedLiveIdentity pins the
// precedence among failed lookups and carried identities inside one capture.
func TestResolveProjectMapFailedPathAcceptsCarriedLiveIdentity(t *testing.T) {
	t.Run("carried identity after failed attempts", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing")
		carried := identifier.ProjectFromCanonicalPath(missing)
		metas := []schema.SessionMeta{
			{ID: "meta", EnvInfo: schema.EnvironmentInfo{WorkingDir: missing}},
		}
		live := []LiveEntry{
			{SessionID: "live-failed", WorkingDir: missing},
			{SessionID: "live-carried", WorkingDir: missing, Project: carried},
		}
		projects := ResolveProjectMap(metas, live)
		want := map[string]identifier.Project{missing: carried}
		if !reflect.DeepEqual(projects, want) {
			t.Fatalf("projects = %#v, want %#v", projects, want)
		}
	})

	t.Run("successful metadata resolution wins", func(t *testing.T) {
		dir := t.TempDir()
		resolved, err := identifier.ResolveProject(dir)
		if err != nil {
			t.Fatal(err)
		}
		carried := identifier.ProjectFromCanonicalPath(filepath.Join(t.TempDir(), "elsewhere"))
		metas := []schema.SessionMeta{
			{ID: "meta", EnvInfo: schema.EnvironmentInfo{WorkingDir: dir}},
		}
		live := []LiveEntry{
			{SessionID: "live", WorkingDir: dir, Project: carried},
		}
		projects := ResolveProjectMap(metas, live)
		want := map[string]identifier.Project{dir: resolved}
		if !reflect.DeepEqual(projects, want) {
			t.Fatalf("projects = %#v, want the metadata resolution %#v", projects, want)
		}
	})

	t.Run("first carried identity wins", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing")
		first := identifier.ProjectFromCanonicalPath(filepath.Join(t.TempDir(), "first"))
		second := identifier.ProjectFromCanonicalPath(filepath.Join(t.TempDir(), "second"))
		live := []LiveEntry{
			{SessionID: "live-first", WorkingDir: missing, Project: first},
			{SessionID: "live-second", WorkingDir: missing, Project: second},
		}
		projects := ResolveProjectMap(nil, live)
		want := map[string]identifier.Project{missing: first}
		if !reflect.DeepEqual(projects, want) {
			t.Fatalf("projects = %#v, want the first carried identity %#v", projects, want)
		}
	})
}

// TestResolveProjectMapRetriesOnNextCapture proves failed-path state stays
// local to one capture: a directory created after a failed capture resolves on
// the next one, while the still-missing path remains absent.
func TestResolveProjectMapRetriesOnNextCapture(t *testing.T) {
	root := t.TempDir()
	createdLater := filepath.Join(root, "created-later")
	stillMissing := filepath.Join(root, "still-missing")
	metas := []schema.SessionMeta{
		{ID: "created", EnvInfo: schema.EnvironmentInfo{WorkingDir: createdLater}},
		{ID: "missing", EnvInfo: schema.EnvironmentInfo{WorkingDir: stillMissing}},
	}
	if projects := ResolveProjectMap(metas, nil); len(projects) != 0 {
		t.Fatalf("first capture projects = %#v, want none", projects)
	}
	if err := os.MkdirAll(createdLater, 0o755); err != nil {
		t.Fatal(err)
	}
	resolved, err := identifier.ResolveProject(createdLater)
	if err != nil {
		t.Fatal(err)
	}
	projects := ResolveProjectMap(metas, nil)
	want := map[string]identifier.Project{createdLater: resolved}
	if !reflect.DeepEqual(projects, want) {
		t.Fatalf("second capture projects = %#v, want %#v", projects, want)
	}
}

// TestResolveProjectMapSkippingMissingRejectsBeforeCarriedIdentity proves
// skipping mode returns its first non-absent resolution error before any
// carried identity is consulted.
func TestResolveProjectMapSkippingMissingRejectsBeforeCarriedIdentity(t *testing.T) {
	failing := filepath.Join(t.TempDir(), "regular-file")
	if err := os.WriteFile(failing, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	carried := identifier.ProjectFromCanonicalPath(filepath.Join(t.TempDir(), "carried"))
	metas := []schema.SessionMeta{
		{ID: "meta", EnvInfo: schema.EnvironmentInfo{WorkingDir: failing}},
	}
	live := []LiveEntry{
		{SessionID: "live", WorkingDir: failing, Project: carried},
	}
	projects, err := ResolveProjectMapSkippingMissing(metas, live)
	if err == nil {
		t.Fatal("ResolveProjectMapSkippingMissing accepted an unresolvable path")
	}
	if projects != nil {
		t.Fatalf("ResolveProjectMapSkippingMissing projects = %#v, want nil", projects)
	}
}

// TestResolveProjectMapSkippingMissingDropsOnlyMissingPaths proves the
// skipping resolver omits a path that no longer exists, continues the walk to
// keep a resolvable project that follows it.
func TestResolveProjectMapSkippingMissingDropsOnlyMissingPaths(t *testing.T) {
	root := t.TempDir()
	present := filepath.Join(root, "project")
	if err := os.MkdirAll(present, 0o755); err != nil {
		t.Fatal(err)
	}
	resolved, err := identifier.ResolveProject(present)
	if err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(root, "missing")
	metas := []schema.SessionMeta{
		{ID: "missing", EnvInfo: schema.EnvironmentInfo{WorkingDir: missing}},
		{ID: "present", EnvInfo: schema.EnvironmentInfo{WorkingDir: present}},
	}
	projects, err := ResolveProjectMapSkippingMissing(metas, nil)
	if err != nil {
		t.Fatalf("ResolveProjectMapSkippingMissing rejected a missing path: %v", err)
	}
	want := map[string]identifier.Project{present: resolved}
	if !reflect.DeepEqual(projects, want) {
		t.Fatalf("projects = %#v, want %#v", projects, want)
	}
}

// TestResolveProjectMapSkippingMissingRejectsNonAbsentFailures proves only a
// path that is itself absent is skipped: a non-ENOENT resolution failure, a
// dangling symlink, and an existing worktree whose gitdir target is missing
// all stay fatal.
func TestResolveProjectMapSkippingMissingRejectsNonAbsentFailures(t *testing.T) {
	root := t.TempDir()
	regular := filepath.Join(root, "regular-file")
	if err := os.WriteFile(regular, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(root, "dangling-link")
	if err := os.Symlink(filepath.Join(root, "missing-target"), dangling); err != nil {
		t.Fatal(err)
	}
	brokenWorktree := filepath.Join(root, "broken-worktree")
	if err := os.MkdirAll(brokenWorktree, 0o755); err != nil {
		t.Fatal(err)
	}
	missingGitdir := filepath.Join(root, ".git", "worktrees", "gone")
	if err := os.WriteFile(filepath.Join(brokenWorktree, ".git"), []byte("gitdir: "+missingGitdir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "regular file", path: regular},
		{name: "dangling symlink", path: dangling},
		{name: "worktree with missing gitdir", path: brokenWorktree},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metas := []schema.SessionMeta{
				{ID: "session", EnvInfo: schema.EnvironmentInfo{WorkingDir: tc.path}},
			}
			projects, err := ResolveProjectMapSkippingMissing(metas, nil)
			if err == nil {
				t.Fatalf("ResolveProjectMapSkippingMissing accepted %q: %#v", tc.path, projects)
			}
			if projects != nil {
				t.Fatalf("ResolveProjectMapSkippingMissing projects = %#v, want nil on error", projects)
			}
		})
	}
}

// makeRepoRootAt creates a directory with a .git subdirectory at path, the
// shape mainCheckoutLocal resolves as a plain repository root.
func makeRepoRootAt(path string) error {
	return os.MkdirAll(filepath.Join(path, ".git"), 0o755)
}

// makeLinkedWorktreeAt creates a linked-worktree lane whose .git pointer file
// names root's worktrees/<name> admin directory, the same shape git writes, so
// identifier.ResolveProject validates it without a git binary.
func makeLinkedWorktreeAt(lane, root, name string) error {
	if err := os.MkdirAll(lane, 0o755); err != nil {
		return err
	}
	admin := filepath.Join(root, ".git", "worktrees", name)
	if err := os.MkdirAll(admin, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(lane, ".git"), []byte("gitdir: "+admin+"\n"), 0o644)
}

func projectMapCacheMetas(pairs ...string) []schema.SessionMeta {
	metas := make([]schema.SessionMeta, 0, len(pairs))
	for i, path := range pairs {
		metas = append(metas, schema.SessionMeta{ID: fmt.Sprintf("meta-%d", i), EnvInfo: schema.EnvironmentInfo{WorkingDir: path}})
	}
	return metas
}

// TestProjectMapCacheMatchesUncachedResolution proves a cached capture equals
// the uncached one across every resolution shape: plain repository roots,
// linked worktrees, non-git directories, repository subdirectories, and
// symlinks. The second pass re-resolves through populated cache entries.
func TestProjectMapCacheMatchesUncachedResolution(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	if err := makeRepoRootAt(root); err != nil {
		t.Fatal(err)
	}
	lane := filepath.Join(base, "lane")
	if err := makeLinkedWorktreeAt(lane, root, "w1"); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(base, "plain")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	subdir := filepath.Join(root, "subdir")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	metas := projectMapCacheMetas(root, lane, plain, subdir, link)
	live := []LiveEntry{
		{SessionID: "live-root", WorkingDir: root},
		{SessionID: "live-lane", WorkingDir: lane, Project: identifier.ProjectFromCanonicalPath(root)},
	}
	want := ResolveProjectMap(metas, live)
	cache := NewProjectMapCache()
	for pass := range 2 {
		got := cache.ResolveProjectMap(metas, live)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("cached pass %d projects = %#v, want uncached %#v", pass, got, want)
		}
	}
}

// TestProjectMapCacheReResolvesRetargetedSymlink pins the freshness contract
// from resolveProjectMap's own comment: a directory identity that changed
// between captures must resolve anew on the next capture, not replay a cached
// answer. A retargeted symlink is the observable shape of that change.
func TestProjectMapCacheReResolvesRetargetedSymlink(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	repoA := filepath.Join(base, "repoA")
	repoB := filepath.Join(base, "repoB")
	for _, repo := range []string{repoA, repoB} {
		if err := makeRepoRootAt(repo); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(repoA, link); err != nil {
		t.Fatal(err)
	}
	metas := projectMapCacheMetas(link)
	cache := NewProjectMapCache()
	first := cache.ResolveProjectMap(metas, nil)
	if got, ok := first[link]; !ok || got.ID != identifier.ProjectFromCanonicalPath(repoA).ID {
		t.Fatalf("first capture projects[%q] = %#v, want repoA identity", link, first[link])
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repoB, link); err != nil {
		t.Fatal(err)
	}
	second := cache.ResolveProjectMap(metas, nil)
	if got, ok := second[link]; !ok || got.ID != identifier.ProjectFromCanonicalPath(repoB).ID {
		t.Fatalf("capture after retarget projects[%q] = %#v, want repoB identity (fresh resolution, not the cached answer)", link, second[link])
	}
}

// TestProjectMapCacheNoticesWorktreePointerChange proves a lane re-registered
// onto a different main checkout resolves to the new checkout, not the cached
// one: the pointer file's identity is part of every cache hit's guard set.
func TestProjectMapCacheNoticesWorktreePointerChange(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	rootA := filepath.Join(base, "rootA")
	rootB := filepath.Join(base, "rootB")
	for _, root := range []string{rootA, rootB} {
		if err := makeRepoRootAt(root); err != nil {
			t.Fatal(err)
		}
	}
	lane := filepath.Join(base, "lane")
	if err := makeLinkedWorktreeAt(lane, rootA, "w1"); err != nil {
		t.Fatal(err)
	}
	metas := projectMapCacheMetas(lane)
	cache := NewProjectMapCache()
	first := cache.ResolveProjectMap(metas, nil)
	if got, ok := first[lane]; !ok || got.ID != identifier.ProjectFromCanonicalPath(rootA).ID {
		t.Fatalf("first capture projects[%q] = %#v, want rootA identity", lane, first[lane])
	}
	if err := makeLinkedWorktreeAt(lane, rootB, "w1"); err != nil {
		t.Fatal(err)
	}
	second := cache.ResolveProjectMap(metas, nil)
	if got, ok := second[lane]; !ok || got.ID != identifier.ProjectFromCanonicalPath(rootB).ID {
		t.Fatalf("capture after pointer rewrite projects[%q] = %#v, want rootB identity", lane, second[lane])
	}
}

// TestProjectMapCacheNoticesPrunedWorktreeAdmin proves a cache hit whose lane's
// worktree admin directory was pruned fails resolution like a fresh capture,
// instead of replaying the cached success.
func TestProjectMapCacheNoticesPrunedWorktreeAdmin(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if err := makeRepoRootAt(root); err != nil {
		t.Fatal(err)
	}
	lane := filepath.Join(base, "lane")
	if err := makeLinkedWorktreeAt(lane, root, "w1"); err != nil {
		t.Fatal(err)
	}
	metas := projectMapCacheMetas(lane)
	cache := NewProjectMapCache()
	first := cache.ResolveProjectMap(metas, nil)
	if _, ok := first[lane]; !ok {
		t.Fatalf("first capture omitted the linked worktree %q", lane)
	}
	if err := os.RemoveAll(filepath.Join(root, ".git", "worktrees", "w1")); err != nil {
		t.Fatal(err)
	}
	second := cache.ResolveProjectMap(metas, nil)
	if _, ok := second[lane]; ok {
		t.Fatalf("capture after prune kept %q: %#v, want it absent like an uncached capture", lane, second[lane])
	}
	if _, ok := ResolveProjectMap(metas, nil)[lane]; ok {
		t.Fatal("uncached capture kept the pruned lane; parity baseline changed")
	}
}

// TestProjectMapCacheNoticesRemovedMainCheckout proves a cache hit guarded by
// the resolved main checkout's identity fails when that checkout is deleted,
// matching fresh resolution.
func TestProjectMapCacheNoticesRemovedMainCheckout(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if err := makeRepoRootAt(root); err != nil {
		t.Fatal(err)
	}
	lane := filepath.Join(base, "lane")
	if err := makeLinkedWorktreeAt(lane, root, "w1"); err != nil {
		t.Fatal(err)
	}
	metas := projectMapCacheMetas(lane)
	cache := NewProjectMapCache()
	if _, ok := cache.ResolveProjectMap(metas, nil)[lane]; !ok {
		t.Fatalf("first capture omitted the linked worktree %q", lane)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	second := cache.ResolveProjectMap(metas, nil)
	if _, ok := second[lane]; ok {
		t.Fatalf("capture after main checkout removal kept %q: %#v, want it absent like an uncached capture", lane, second[lane])
	}
}

// TestProjectMapCacheConcurrentCaptures verifies concurrent captures over one
// cache stay race-free and agree with the uncaptured answer: hub start runs
// the periodic wake, the prefetch, and first requests together.
func TestProjectMapCacheConcurrentCaptures(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if err := makeRepoRootAt(root); err != nil {
		t.Fatal(err)
	}
	lane := filepath.Join(base, "lane")
	if err := makeLinkedWorktreeAt(lane, root, "w1"); err != nil {
		t.Fatal(err)
	}
	metas := projectMapCacheMetas(root, lane)
	want := ResolveProjectMap(metas, nil)
	cache := NewProjectMapCache()
	var captures sync.WaitGroup
	for range 8 {
		captures.Go(func() {
			got := cache.ResolveProjectMap(metas, nil)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("concurrent capture projects = %#v, want %#v", got, want)
			}
		})
	}
	captures.Wait()
}

// TestProjectMapCacheDoesNotCacheAncestorDecidedPaths proves a directory
// whose project was decided by an ancestor's .git re-resolves when it gains
// a repository of its own: the uncaptureable shape must never pin the
// ancestor's answer.
func TestProjectMapCacheDoesNotCacheAncestorDecidedPaths(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	root := filepath.Join(base, "repo")
	if err := makeRepoRootAt(root); err != nil {
		t.Fatal(err)
	}
	subdir := filepath.Join(root, "subdir")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	metas := projectMapCacheMetas(subdir)
	cache := NewProjectMapCache()
	first := cache.ResolveProjectMap(metas, nil)
	if got, ok := first[subdir]; !ok || got.ID != identifier.ProjectFromCanonicalPath(root).ID {
		t.Fatalf("first capture projects[%q] = %#v, want the ancestor root's identity", subdir, first[subdir])
	}
	if err := makeRepoRootAt(subdir); err != nil {
		t.Fatal(err)
	}
	second := cache.ResolveProjectMap(metas, nil)
	if got, ok := second[subdir]; !ok || got.ID != identifier.ProjectFromCanonicalPath(subdir).ID {
		t.Fatalf("capture after the subdirectory gained a repository projects[%q] = %#v, want its own identity (fresh resolution, not the cached ancestor answer)", subdir, second[subdir])
	}
}

// TestProjectMapCacheLeavesGitBinaryPointersUncached proves the cache gate:
// pointer shapes whose resolution falls through to the git binary (a
// submodule's .git/modules pointer) are never admitted, because no stat
// guard can re-check what git reads, while linked-worktree pointers stay
// cacheable.
func TestProjectMapCacheLeavesGitBinaryPointersUncached(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if err := makeRepoRootAt(root); err != nil {
		t.Fatal(err)
	}
	lane := filepath.Join(base, "lane")
	if err := os.MkdirAll(lane, 0o755); err != nil {
		t.Fatal(err)
	}
	modulesDir := filepath.Join(root, ".git", "modules", "sub")
	if err := os.MkdirAll(modulesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A submodule config with [include] can pull in arbitrary external files
	// that stat guards cannot mirror, so git-binary resolution stays uncached.
	if err := os.WriteFile(filepath.Join(modulesDir, "config"), []byte("[include]\n\tpath = external.conf\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lane, ".git"), []byte("gitdir: "+modulesDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cache := NewProjectMapCache()
	var gitPointerCalls int
	cache.resolve = func(string) (identifier.Project, error) {
		gitPointerCalls++
		return identifier.ProjectFromCanonicalPath(root), nil
	}
	if _, err := cache.ResolveProject(lane); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.ResolveProject(lane); err != nil {
		t.Fatal(err)
	}
	if gitPointerCalls != 2 {
		t.Fatalf("git-binary pointer shape resolved %d times across two calls, want 2 (uncached)", gitPointerCalls)
	}
	worktreeLane := filepath.Join(base, "wl")
	if err := makeLinkedWorktreeAt(worktreeLane, root, "w1"); err != nil {
		t.Fatal(err)
	}
	var worktreeCalls int
	cache.resolve = func(string) (identifier.Project, error) {
		worktreeCalls++
		return identifier.ProjectFromCanonicalPath(root), nil
	}
	if _, err := cache.ResolveProject(worktreeLane); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.ResolveProject(worktreeLane); err != nil {
		t.Fatal(err)
	}
	if worktreeCalls != 1 {
		t.Fatalf("linked-worktree pointer shape resolved %d times across two calls, want 1 (cached)", worktreeCalls)
	}
}

// TestProjectMapCacheOversizePointerDoesNotReplayStaleEntry proves a pointer
// that grew past the guarded reader's cap fails the guard and the fresh
// resolution alike, instead of replaying the cached answer.
func TestProjectMapCacheOversizePointerDoesNotReplayStaleEntry(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if err := makeRepoRootAt(root); err != nil {
		t.Fatal(err)
	}
	lane := filepath.Join(base, "lane")
	if err := makeLinkedWorktreeAt(lane, root, "w1"); err != nil {
		t.Fatal(err)
	}
	metas := projectMapCacheMetas(lane)
	cache := NewProjectMapCache()
	if _, ok := cache.ResolveProjectMap(metas, nil)[lane]; !ok {
		t.Fatal("first capture omitted the linked worktree")
	}
	if err := os.WriteFile(filepath.Join(lane, ".git"), bytes.Repeat([]byte("x"), 5000), 0o644); err != nil {
		t.Fatal(err)
	}
	second := cache.ResolveProjectMap(metas, nil)
	if _, ok := second[lane]; ok {
		t.Fatalf("oversize pointer replayed a cached entry: %#v", second[lane])
	}
	if _, ok := ResolveProjectMap(metas, nil)[lane]; ok {
		t.Fatal("uncached capture kept the lane; parity baseline changed")
	}
}

// TestProjectMapCacheRequiresGuardableRoot pins that an answer whose
// canonical root cannot be stat'd is never admitted: a missing guard would
// leave a dependency re-checked by nothing, so a main checkout that vanishes
// mid-capture must not pin a stale project across later captures.
func TestProjectMapCacheRequiresGuardableRoot(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	root := filepath.Join(base, "root")
	if err := makeRepoRootAt(root); err != nil {
		t.Fatal(err)
	}
	lane := filepath.Join(base, "lane")
	if err := makeLinkedWorktreeAt(lane, root, "w1"); err != nil {
		t.Fatal(err)
	}
	deadRoot := identifier.ProjectFromCanonicalPath(filepath.Join(base, "gone"))
	cache := NewProjectMapCache()
	var calls int
	cache.resolve = func(string) (identifier.Project, error) {
		calls++
		return deadRoot, nil
	}
	if _, err := cache.ResolveProject(lane); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.ResolveProject(lane); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("unguardable canonical root resolved %d times across two calls, want 2 (uncached)", calls)
	}
}

// TestProjectMapCacheNoticesSymlinkedCanonical pins the moved-checkout
// shape: a rename preserves device, inode, mtime, and size, so when a
// checkout moves and a symlink is left at its old path every stat guard
// still matches. The cached canonical path must therefore still BE the
// canonical path, not a symlink to the moved directory, or later captures
// keep the session grouped under the old project while a fresh resolution
// derives the new one.
func TestProjectMapCacheNoticesSymlinkedCanonical(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	repo := filepath.Join(base, "repo")
	if err := makeRepoRootAt(repo); err != nil {
		t.Fatal(err)
	}
	metas := projectMapCacheMetas(repo)
	cache := NewProjectMapCache()
	first := cache.ResolveProjectMap(metas, nil)
	if got, ok := first[repo]; !ok || got.ID != identifier.ProjectFromCanonicalPath(repo).ID {
		t.Fatalf("first capture projects[%q] = %#v, want the checkout's own identity", repo, first[repo])
	}
	moved := filepath.Join(base, "moved")
	if err := os.Rename(repo, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, repo); err != nil {
		t.Fatal(err)
	}
	second := cache.ResolveProjectMap(metas, nil)
	want := identifier.ProjectFromCanonicalPath(moved).ID
	if got, ok := second[repo]; !ok || got.ID != want {
		t.Fatalf("capture after the checkout moved behind a symlink projects[%q] = %#v, want the moved path's identity (fresh resolution, not the cached answer)", repo, second[repo])
	}
	if uncached := ResolveProjectMap(metas, nil); uncached[repo].ID != want {
		t.Fatalf("uncached capture = %#v, want the moved path's identity; parity baseline changed", uncached[repo])
	}
}

// TestProjectMapCacheNoticesRelocatedParent pins the parent-relocation
// shape: Lstat refuses only the leaf's symlink, so a parent directory that
// moved with a symlink left behind still looks like itself to a per-leaf
// check, and the rename keeps every inode. The cached canonical path must
// resolve through the whole path to itself, or later captures keep grouping
// the session under the old project while a fresh resolution derives the
// new one.
func TestProjectMapCacheNoticesRelocatedParent(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	repo := filepath.Join(base, "src", "repo")
	if err := makeRepoRootAt(repo); err != nil {
		t.Fatal(err)
	}
	metas := projectMapCacheMetas(repo)
	cache := NewProjectMapCache()
	first := cache.ResolveProjectMap(metas, nil)
	if got, ok := first[repo]; !ok || got.ID != identifier.ProjectFromCanonicalPath(repo).ID {
		t.Fatalf("first capture projects[%q] = %#v, want the checkout's own identity", repo, first[repo])
	}
	code := filepath.Join(base, "code")
	if err := os.Rename(filepath.Join(base, "src"), code); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(code, filepath.Join(base, "src")); err != nil {
		t.Fatal(err)
	}
	second := cache.ResolveProjectMap(metas, nil)
	want := identifier.ProjectFromCanonicalPath(filepath.Join(code, "repo")).ID
	if got, ok := second[repo]; !ok || got.ID != want {
		t.Fatalf("capture after the parent moved behind a symlink projects[%q] = %#v, want the relocated path's identity (fresh resolution, not the cached answer)", repo, second[repo])
	}
	if uncached := ResolveProjectMap(metas, nil); uncached[repo].ID != want {
		t.Fatalf("uncached capture = %#v, want the relocated path's identity; parity baseline changed", uncached[repo])
	}
}

// TestProjectMapCacheNoticesRelativePointerWorktreeRelocation pins the one
// worktree shape whose meaning moves with the checkout: a relative gitdir
// pointer names its admin directory relative to the worktree's physical
// location, so after the containing directory moves behind a symlink — with
// the main checkout left in place — the guarded absolute admin path still
// exists while a fresh resolution joins the pointer at the new location and
// finds nothing. The cached capture must agree with the fresh one.
func TestProjectMapCacheNoticesRelativePointerWorktreeRelocation(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	main := filepath.Join(base, "main")
	lane := filepath.Join(base, "trees", "lane")
	if err := makeRepoRootAt(main); err != nil {
		t.Fatal(err)
	}
	if err := makeLinkedWorktreeAt(lane, main, "lane"); err != nil {
		t.Fatal(err)
	}
	relative := "gitdir: ../../main/.git/worktrees/lane\n"
	if err := os.WriteFile(filepath.Join(lane, ".git"), []byte(relative), 0o644); err != nil {
		t.Fatal(err)
	}
	metas := projectMapCacheMetas(lane)
	cache := NewProjectMapCache()
	first := cache.ResolveProjectMap(metas, nil)
	want := identifier.ProjectFromCanonicalPath(main)
	if got, ok := first[lane]; !ok || got.ID != want.ID {
		t.Fatalf("first capture projects[%q] = %#v, want the main checkout's identity %#v; the relative pointer must resolve in-process or this test proves nothing", lane, first[lane], want)
	}
	if err := os.MkdirAll(filepath.Join(base, "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(base, "trees"), filepath.Join(base, "deep", "trees")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "deep", "trees"), filepath.Join(base, "trees")); err != nil {
		t.Fatal(err)
	}
	second := cache.ResolveProjectMap(metas, nil)
	if got, ok := second[lane]; ok {
		t.Fatalf("capture after the move reports %q for a worktree whose relative pointer names no admin directory at its new location; a fresh resolution reports nothing", got.ID)
	}
	if fresh := ResolveProjectMap(metas, nil); len(fresh) != 0 {
		t.Fatalf("uncached capture = %#v, want no project; parity baseline changed", fresh)
	}
}

// TestProjectMapCacheOverflowKeepsWarmEntries pins the overflow contract:
// admitting a new key at capacity evicts one entry and keeps the rest, so a
// history larger than the cache costs the overflow per capture — the entries
// that still fit stay warm. A whole-map flush instead re-resolves every
// directory on every capture once the history passes capacity, which the
// allocation ratio catches: warm captures stay far under cold ones when the
// cache retains entries, and sit at the cold count when it does not.
func TestProjectMapCacheOverflowKeepsWarmEntries(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	const paths = 5
	dirs := make([]string, paths)
	metas := make([]schema.SessionMeta, 0, paths)
	for i := range paths {
		dirs[i] = filepath.Join(base, fmt.Sprintf("repo-%02d", i))
		if err := makeRepoRootAt(dirs[i]); err != nil {
			t.Fatal(err)
		}
		metas = append(metas, schema.SessionMeta{ID: fmt.Sprintf("meta-%d", i), EnvInfo: schema.EnvironmentInfo{WorkingDir: dirs[i]}})
	}
	newFullCache := func() *ProjectMapCache {
		cache := NewProjectMapCache()
		cache.maxEntries = 4
		return cache
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	newFullCache().ResolveProjectMap(metas, nil)
	runtime.ReadMemStats(&after)
	cold := after.Mallocs - before.Mallocs

	cache := newFullCache()
	cache.ResolveProjectMap(metas, nil)
	warm := testing.AllocsPerRun(20, func() { cache.ResolveProjectMap(metas, nil) })
	if projects := cache.ResolveProjectMap(metas, nil); len(projects) != paths {
		t.Fatalf("overflowing capture produced %d projects, want %d; the fixture stopped exercising the path", len(projects), paths)
	}
	if 4*warm >= 3*float64(cold) {
		t.Fatalf("overflowing warm capture made %.0f allocations against %d cold, want under three quarters; admission at capacity is discarding the whole cache instead of one entry", warm, cold)
	}
}

// TestProjectMapCacheCleanThenResolveMatchesResolver verifies that paths
// containing a symlink followed by ".." watch the cleaned ancestor chain that
// identifier.ResolveProject inspects, while preserving the raw path key.
func TestProjectMapCacheCleanThenResolveMatchesResolver(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require privilege on Windows")
	}
	base := testfs.CanonicalTempDir(t)
	ancestor := filepath.Join(base, "ancestor")
	work := filepath.Join(ancestor, "work")
	target := filepath.Join(base, "target", "nested")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(work, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	rawPath := link + string(os.PathSeparator) + ".."
	cache := NewProjectMapCache()
	var resolveCalls int
	cache.resolve = func(p string) (identifier.Project, error) {
		resolveCalls++
		return identifier.ResolveProject(p)
	}
	first, err := cache.ResolveProject(rawPath)
	if err != nil {
		t.Fatal(err)
	}
	wantFirst, err := identifier.ResolveProject(rawPath)
	if err != nil {
		t.Fatal(err)
	}
	if first != wantFirst {
		t.Fatalf("first ResolveProject(%q) = %#v, want %#v", rawPath, first, wantFirst)
	}
	warmFirst, err := cache.ResolveProject(rawPath)
	if err != nil {
		t.Fatal(err)
	}
	if warmFirst != first {
		t.Fatalf("warm ResolveProject(%q) = %#v, want %#v", rawPath, warmFirst, first)
	}
	if resolveCalls != 1 {
		t.Fatalf("expected warm hit before git init (resolveCalls=%d, want 1)", resolveCalls)
	}
	if err := makeRepoRootAt(ancestor); err != nil {
		t.Fatal(err)
	}
	second, err := cache.ResolveProject(rawPath)
	if err != nil {
		t.Fatal(err)
	}
	wantSecond, err := identifier.ResolveProject(rawPath)
	if err != nil {
		t.Fatal(err)
	}
	if second == first {
		t.Fatalf("expected git init on cleaned ancestor %q to change resolved project from %#v", ancestor, first)
	}
	if second != wantSecond {
		t.Fatalf("ResolveProject(%q) after git init on cleaned ancestor = %#v, want %#v", rawPath, second, wantSecond)
	}
}

// TestProjectMapCacheLeavesForeignOwnedSubmodulesUncached verifies that a
// submodule depending on cross-UID ownership exceptions stays uncached while an
// ordinary submodule owned by the effective user stays cached.
func TestProjectMapCacheLeavesForeignOwnedSubmodulesUncached(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	root := filepath.Join(base, "root")
	if err := makeRepoRootAt(root); err != nil {
		t.Fatal(err)
	}
	lane := filepath.Join(base, "lane")
	if err := os.MkdirAll(lane, 0o755); err != nil {
		t.Fatal(err)
	}
	modulesDir := filepath.Join(root, ".git", "modules", "sub")
	if err := os.MkdirAll(modulesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitPointer := filepath.Join(lane, ".git")
	if err := os.WriteFile(gitPointer, []byte("gitdir: "+modulesDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Foreign-owned submodule: never cached.
	testswap.Swap(t, &sameEffectiveOwnerFn, func(info os.FileInfo) bool {
		return !samePathStat(info, modulesDir)
	})
	cache := NewProjectMapCache()
	var foreignCalls int
	cache.resolve = func(string) (identifier.Project, error) {
		foreignCalls++
		return identifier.ProjectFromCanonicalPath(root), nil
	}
	if _, err := cache.ResolveProject(lane); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.ResolveProject(lane); err != nil {
		t.Fatal(err)
	}
	if foreignCalls != 2 {
		t.Fatalf("foreign-owned submodule resolved %d times across two calls, want 2 (uncached)", foreignCalls)
	}

	// Self-rooted submodule with foreign-owned .git pointer: never cached.
	testswap.Swap(t, &sameEffectiveOwnerFn, func(info os.FileInfo) bool {
		return !samePathStat(info, gitPointer)
	})
	foreignPtrCache := NewProjectMapCache()
	var foreignPtrCalls int
	foreignPtrCache.resolve = func(string) (identifier.Project, error) {
		foreignPtrCalls++
		return identifier.ProjectFromCanonicalPath(lane), nil
	}
	if _, err := foreignPtrCache.ResolveProject(lane); err != nil {
		t.Fatal(err)
	}
	if _, err := foreignPtrCache.ResolveProject(lane); err != nil {
		t.Fatal(err)
	}
	if foreignPtrCalls != 2 {
		t.Fatalf("self-rooted submodule with foreign-owned .git pointer resolved %d times, want 2 (uncached)", foreignPtrCalls)
	}

	// Owned submodule: cached after first resolution.
	testswap.Swap(t, &sameEffectiveOwnerFn, func(os.FileInfo) bool { return true })
	ownedCache := NewProjectMapCache()
	var ownedCalls int
	ownedCache.resolve = func(string) (identifier.Project, error) {
		ownedCalls++
		return identifier.ProjectFromCanonicalPath(root), nil
	}
	if _, err := ownedCache.ResolveProject(lane); err != nil {
		t.Fatal(err)
	}
	if _, err := ownedCache.ResolveProject(lane); err != nil {
		t.Fatal(err)
	}
	if ownedCalls != 1 {
		t.Fatalf("owned submodule resolved %d times across two calls, want 1 (cached)", ownedCalls)
	}

	// Self-rooted owned submodule: metadata change on .git pointer invalidates cache.
	selfOwnedCache := NewProjectMapCache()
	var selfOwnedCalls int
	selfOwnedCache.resolve = func(string) (identifier.Project, error) {
		selfOwnedCalls++
		return identifier.ProjectFromCanonicalPath(lane), nil
	}
	if _, err := selfOwnedCache.ResolveProject(lane); err != nil {
		t.Fatal(err)
	}
	if _, err := selfOwnedCache.ResolveProject(lane); err != nil {
		t.Fatal(err)
	}
	if selfOwnedCalls != 1 {
		t.Fatalf("self-rooted owned submodule resolved %d times across warm hit, want 1", selfOwnedCalls)
	}
	if err := os.Chmod(gitPointer, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := selfOwnedCache.ResolveProject(lane); err != nil {
		t.Fatal(err)
	}
	if selfOwnedCalls != 2 {
		t.Fatalf("self-rooted owned submodule after .git pointer chmod resolved %d times, want 2", selfOwnedCalls)
	}
}

func samePathStat(info os.FileInfo, target string) bool {
	targetInfo, err := os.Stat(target)
	return err == nil && os.SameFile(info, targetInfo)
}

// BenchmarkProjectMapResolve measures one capture over a fleet of repository
// roots and linked worktrees, uncached versus a warmed ProjectMapCache.
func BenchmarkProjectMapResolve(b *testing.B) {
	base := b.TempDir()
	var metas []schema.SessionMeta
	for i := range 64 {
		root := filepath.Join(base, "repo", strconv.Itoa(i))
		if err := makeRepoRootAt(root); err != nil {
			b.Fatal(err)
		}
		lane := filepath.Join(base, "lane", strconv.Itoa(i))
		if err := makeLinkedWorktreeAt(lane, root, "w"+strconv.Itoa(i)); err != nil {
			b.Fatal(err)
		}
		metas = append(metas,
			schema.SessionMeta{ID: fmt.Sprintf("root-%d", i), EnvInfo: schema.EnvironmentInfo{WorkingDir: root}},
			schema.SessionMeta{ID: fmt.Sprintf("lane-%d", i), EnvInfo: schema.EnvironmentInfo{WorkingDir: lane}},
		)
	}
	b.Run("uncached", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ResolveProjectMap(metas, nil)
		}
	})
	b.Run("cached", func(b *testing.B) {
		cache := NewProjectMapCache()
		cache.ResolveProjectMap(metas, nil)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			cache.ResolveProjectMap(metas, nil)
		}
	})
}

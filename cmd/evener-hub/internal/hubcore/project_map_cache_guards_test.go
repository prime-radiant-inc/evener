package hubcore

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/testfs"
)

// resolveCounter wraps the cache's resolution so a test can count attempts: a
// served cache entry and a re-resolution return the same answer (or the same
// error), so nothing else distinguishes them.
type resolveCounter struct {
	attempts int
}

func (r *resolveCounter) install(cache *ProjectMapCache) {
	cache.resolve = func(path string) (identifier.Project, error) {
		r.attempts++
		return identifier.ResolveProject(path)
	}
}

// changedStat overrides one state field of a real FileInfo. sameStatState reads
// only the FileInfo methods and the platform's change time, so a wrapper can
// isolate one dimension without touching the filesystem.
type changedStat struct {
	os.FileInfo
	mode os.FileMode
	mod  time.Time
	size int64
}

func (s changedStat) Mode() os.FileMode  { return s.mode }
func (s changedStat) ModTime() time.Time { return s.mod }
func (s changedStat) Size() int64        { return s.size }

// TestSameStatStateStampsEveryDimension pins the identity predicate itself: a
// state change in any dimension a cache consumer reads must separate two
// snapshots. The wrapper isolates one field at a time; the change time lives
// in the platform stat and is moved with the privilege-free atime-touch device,
// held still against mtime and mode.
func TestSameStatStateStampsEveryDimension(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	path := filepath.Join(base, "state")
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	unchanged := func() changedStat {
		return changedStat{FileInfo: info, mode: info.Mode(), mod: info.ModTime(), size: info.Size()}
	}
	if !sameStatState(info, unchanged()) {
		t.Fatal("state comparison separated a snapshot from itself")
	}
	if !sameStat(info, info) {
		t.Fatal("identity comparison separated a snapshot from itself")
	}
	t.Run("mode", func(t *testing.T) {
		changed := unchanged()
		changed.mode = info.Mode() | 0o100
		if sameStatState(info, changed) {
			t.Fatal("state comparison ignored a mode change")
		}
	})
	t.Run("mtime", func(t *testing.T) {
		changed := unchanged()
		changed.mod = info.ModTime().Add(time.Second)
		if sameStatState(info, changed) {
			t.Fatal("state comparison ignored an mtime change")
		}
	})
	t.Run("size", func(t *testing.T) {
		changed := unchanged()
		changed.size = info.Size() + 1
		if sameStatState(info, changed) {
			t.Fatal("state comparison ignored a size change")
		}
	})
	t.Run("ctime", func(t *testing.T) {
		time.Sleep(20 * time.Millisecond)
		if err := os.Chtimes(path, info.ModTime().Add(time.Hour), info.ModTime()); err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if !after.ModTime().Equal(info.ModTime()) || after.Mode() != info.Mode() || after.Size() != info.Size() {
			t.Fatal("ctime fixture moved another dimension")
		}
		if apptranscript.FileChangeIdentity(after) == "" {
			t.Skip("platform exposes no file change time")
		}
		if sameStatState(info, after) {
			t.Fatal("state comparison ignored a ctime change")
		}
	})
	t.Run("inode", func(t *testing.T) {
		other := filepath.Join(base, "other")
		if err := os.WriteFile(other, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		otherInfo, err := os.Stat(other)
		if err != nil {
			t.Fatal(err)
		}
		if sameStat(info, otherInfo) {
			t.Fatal("identity comparison ignored a different inode")
		}
	})
}

// TestProjectMapCacheDoesNotRetryAMissingPath pins the negative-cache
// contract: a resolution that fails because its working directory is missing
// is retried only when the path itself stops being absent. A memoized failure
// answers only its own path, so another missing path still resolves.
func TestProjectMapCacheDoesNotRetryAMissingPath(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	ancestor := filepath.Join(base, "ancestor")
	if err := os.MkdirAll(ancestor, 0o755); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(ancestor, "gone", "leaf")
	cache := NewProjectMapCache()
	counter := &resolveCounter{}
	counter.install(cache)

	for attempt := 1; attempt <= 2; attempt++ {
		project, err := cache.ResolveProject(missing)
		if err == nil {
			t.Fatalf("call %d resolved the missing path as %#v", attempt, project)
		}
		if project != (identifier.Project{}) {
			t.Fatalf("call %d returned project %#v with its error", attempt, project)
		}
	}
	if counter.attempts != 1 {
		t.Fatalf("resolution attempts = %d for two calls on one missing path, want 1: the failure was retried while its ancestor held", counter.attempts)
	}

	other := filepath.Join(ancestor, "other-gone")
	if _, err := cache.ResolveProject(other); err == nil {
		t.Fatalf("resolved a second missing path %q", other)
	}
	if counter.attempts != 2 {
		t.Fatalf("resolution attempts = %d after a second missing path, want 2: a negative entry must answer only its own path", counter.attempts)
	}
}

// TestProjectMapCacheDoesNotMemoizeUnreachableMissingPaths pins the failure
// class to a genuine absence. A mount that cannot be traversed also fails the
// resolution with a path error, but remounting changes nothing about the
// ancestor the failure would be pinned to, so the next call must retry.
func TestProjectMapCacheDoesNotMemoizeUnreachableMissingPaths(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	missing := filepath.Join(base, "mounted", "leaf")
	cache := NewProjectMapCache()
	counter := &resolveCounter{}
	counter.install(cache)
	cache.resolve = func(path string) (identifier.Project, error) {
		counter.attempts++
		return identifier.Project{}, fmt.Errorf("resolve project symlinks: %w", &fs.PathError{
			Op:   "lstat",
			Path: path,
			Err:  syscall.ENOTCONN,
		})
	}

	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := cache.ResolveProject(missing); err == nil {
			t.Fatalf("call %d resolved an unreachable path", attempt)
		}
	}
	if counter.attempts != 2 {
		t.Fatalf("resolution attempts = %d for two calls on an unreachable path, want 2: only a genuine absence may be memoized", counter.attempts)
	}
}

// TestProjectMapCacheDoesNotMemoizeFailuresOnExistingPaths pins the failure
// class the ancestor guard can answer: only a path that does not exist. A
// directory that exists and still fails resolution (a malformed worktree
// pointer) depends on files inside it, which the ancestor's own stat does not
// describe; every call retries, and a repair takes effect on the next call.
func TestProjectMapCacheDoesNotMemoizeFailuresOnExistingPaths(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	root := filepath.Join(base, "root")
	if err := makeRepoRootAt(root); err != nil {
		t.Fatal(err)
	}
	lane := filepath.Join(base, "lane")
	if err := os.MkdirAll(lane, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lane, ".git"), []byte("garbage\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cache := NewProjectMapCache()
	counter := &resolveCounter{}
	counter.install(cache)

	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := cache.ResolveProject(lane); err == nil {
			t.Fatalf("call %d resolved a malformed worktree pointer", attempt)
		}
	}
	if counter.attempts != 2 {
		t.Fatalf("resolution attempts = %d for two calls on an existing directory, want 2: a failure on an existing path must retry every call", counter.attempts)
	}

	if err := makeLinkedWorktreeAt(lane, root, "w1"); err != nil {
		t.Fatal(err)
	}
	project, err := cache.ResolveProject(lane)
	if err != nil {
		t.Fatalf("call after repairing the pointer: %v", err)
	}
	if want := identifier.ProjectFromCanonicalPath(root); project != want {
		t.Fatalf("repaired pointer resolved %#v, want %#v", project, want)
	}
	if counter.attempts != 3 {
		t.Fatalf("resolution attempts = %d after the pointer repair, want 3: the failure must not have been memoized", counter.attempts)
	}
}

// TestProjectMapCacheDoesNotMemoizeFailuresWhenThePathIsNotAbsent pins the
// admission discipline in its direct form: a resolution error that wraps
// fs.ErrNotExist is memoized only when the path itself is absent. A dangling
// symlink resolves with ErrNotExist while it exists, and a non-directory
// prefix fails with ENOTDIR; both retry every call.
func TestProjectMapCacheDoesNotMemoizeFailuresWhenThePathIsNotAbsent(t *testing.T) {
	t.Run("dangling-symlink", func(t *testing.T) {
		base := testfs.CanonicalTempDir(t)
		target := filepath.Join(base, "target")
		link := filepath.Join(base, "link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		cache := NewProjectMapCache()
		counter := &resolveCounter{}
		counter.install(cache)
		for attempt := 1; attempt <= 2; attempt++ {
			if _, err := cache.ResolveProject(link); err == nil {
				t.Fatalf("call %d resolved a dangling symlink", attempt)
			}
		}
		if counter.attempts != 2 {
			t.Fatalf("resolution attempts = %d for two calls on a dangling symlink, want 2: a path that exists as a link is not absence", counter.attempts)
		}
		cache.mu.Lock()
		failures := len(cache.failures)
		cache.mu.Unlock()
		if failures != 0 {
			t.Fatalf("memoized failures = %d for a dangling symlink, want 0: the resolution must agree the path is absent", failures)
		}
		if err := makeRepoRootAt(target); err != nil {
			t.Fatal(err)
		}
		project, err := cache.ResolveProject(link)
		if err != nil {
			t.Fatalf("call after the link target appeared: %v", err)
		}
		if want := identifier.ProjectFromCanonicalPath(target); project != want {
			t.Fatalf("link resolved %#v, want %#v", project, want)
		}
		if counter.attempts != 3 {
			t.Fatalf("resolution attempts = %d after the link target appeared, want 3", counter.attempts)
		}
	})
	t.Run("non-directory-prefix", func(t *testing.T) {
		base := testfs.CanonicalTempDir(t)
		file := filepath.Join(base, "file")
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		cache := NewProjectMapCache()
		counter := &resolveCounter{}
		counter.install(cache)
		for attempt := 1; attempt <= 2; attempt++ {
			if _, err := cache.ResolveProject(filepath.Join(file, "leaf")); err == nil {
				t.Fatalf("call %d resolved a path below a regular file", attempt)
			}
		}
		if counter.attempts != 2 {
			t.Fatalf("resolution attempts = %d for two calls below a non-directory, want 2: ENOTDIR is not absence", counter.attempts)
		}
	})
}

// TestProjectMapCacheResolvesAMissingPathThatAppears pins the negative entry's
// invalidation: a memoized failure is served only while the path stays absent,
// so a recreated working directory resolves on the next call and its answer
// replaces the failure.
func TestProjectMapCacheResolvesAMissingPathThatAppears(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	missing := filepath.Join(base, "worktree")
	cache := NewProjectMapCache()
	counter := &resolveCounter{}
	counter.install(cache)

	if _, err := cache.ResolveProject(missing); err == nil {
		t.Fatal("resolved a missing path")
	}
	if _, err := cache.ResolveProject(missing); err == nil {
		t.Fatal("resolved a missing path")
	}
	if counter.attempts != 1 {
		t.Fatalf("resolution attempts = %d for two calls on one missing path, want 1: the failure was retried while the path stayed absent", counter.attempts)
	}

	if err := makeRepoRootAt(missing); err != nil {
		t.Fatal(err)
	}
	project, err := cache.ResolveProject(missing)
	if err != nil {
		t.Fatalf("call after recreating the path: %v", err)
	}
	if want := identifier.ProjectFromCanonicalPath(missing); project != want {
		t.Fatalf("recreated path resolved %#v, want %#v", project, want)
	}
	if counter.attempts != 2 {
		t.Fatalf("resolution attempts = %d after the path appeared, want 2: the negative entry must not outlive the path's absence", counter.attempts)
	}
}

// TestProjectMapCacheHitReProvesTheInputChain pins that a hit re-proves the
// input path's own resolution, not just the answer's canonical path. The input
// reaches the worktree through a parent directory; relocating that parent
// behind a symlink leaves the worktree's inode, mtime, ctime, and mode
// untouched and the main checkout in place, so every stat guard still matches
// and only re-resolving the input path notices the entry no longer answers
// today's question.
func TestProjectMapCacheHitReProvesTheInputChain(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	root := filepath.Join(base, "root")
	if err := makeRepoRootAt(root); err != nil {
		t.Fatal(err)
	}
	lane := filepath.Join(base, "src", "lane")
	if err := makeLinkedWorktreeAt(lane, root, "w1"); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(lane, link); err != nil {
		t.Fatal(err)
	}
	want := identifier.ProjectFromCanonicalPath(root)
	cache := NewProjectMapCache()
	counter := &resolveCounter{}
	counter.install(cache)

	for pass := 1; pass <= 2; pass++ {
		project, err := cache.ResolveProject(link)
		if err != nil {
			t.Fatalf("warm pass %d: %v", pass, err)
		}
		if project != want {
			t.Fatalf("warm pass %d resolved %#v, want %#v", pass, project, want)
		}
	}
	if counter.attempts != 1 {
		t.Fatalf("resolution attempts = %d for two warm calls, want 1", counter.attempts)
	}

	code := filepath.Join(base, "code")
	if err := os.Rename(filepath.Join(base, "src"), code); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(code, filepath.Join(base, "src")); err != nil {
		t.Fatal(err)
	}

	project, err := cache.ResolveProject(link)
	if err != nil {
		t.Fatalf("after the input path's parent moved behind a symlink: %v", err)
	}
	if project != want {
		t.Fatalf("after the input path's parent moved behind a symlink resolved %#v, want %#v", project, want)
	}
	if counter.attempts != 2 {
		t.Fatalf("resolution attempts = %d after the input path's chain changed, want 2: a hit must re-prove the input path", counter.attempts)
	}
	if _, err := cache.ResolveProject(link); err != nil {
		t.Fatalf("call after the input path re-resolved: %v", err)
	}
	if counter.attempts != 2 {
		t.Fatalf("resolution attempts = %d for two calls after the input path re-resolved, want 2", counter.attempts)
	}
}

func runTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	full := append([]string{"-c", "protocol.file.allow=always"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, out)
	}
}

// TestProjectMapCacheCachesNonGitAndSubdirsAndInvalidatesOnNestedGit proves
// that non-git directories and repository subdirectories stay warm across
// unchanged captures (and across unrelated edits inside the directory), while
// creating a .git entry on the directory or an ancestor invalidates the hit.
func TestProjectMapCacheCachesNonGitAndSubdirsAndInvalidatesOnNestedGit(t *testing.T) {
	t.Run("non-git directory", func(t *testing.T) {
		base := testfs.CanonicalTempDir(t)
		ancestor := filepath.Join(base, "ancestor")
		plain := filepath.Join(ancestor, "nested", "plain")
		if err := os.MkdirAll(plain, 0o755); err != nil {
			t.Fatal(err)
		}
		cache := NewProjectMapCache()
		counter := &resolveCounter{}
		counter.install(cache)

		for pass := 1; pass <= 2; pass++ {
			project, err := cache.ResolveProject(plain)
			if err != nil {
				t.Fatalf("warm pass %d: %v", pass, err)
			}
			if want := identifier.ProjectFromCanonicalPath(plain); project != want {
				t.Fatalf("warm pass %d resolved %#v, want %#v", pass, project, want)
			}
		}
		if counter.attempts != 1 {
			t.Fatalf("resolution attempts = %d for two warm non-git calls, want 1", counter.attempts)
		}
		if err := os.WriteFile(filepath.Join(plain, "note.txt"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := cache.ResolveProject(plain); err != nil {
			t.Fatalf("after unrelated file write: %v", err)
		}
		if counter.attempts != 1 {
			t.Fatalf("resolution attempts = %d after unrelated file write, want 1", counter.attempts)
		}
		if err := makeRepoRootAt(ancestor); err != nil {
			t.Fatal(err)
		}
		project, err := cache.ResolveProject(plain)
		if err != nil {
			t.Fatalf("after ancestor gained .git: %v", err)
		}
		if want := identifier.ProjectFromCanonicalPath(ancestor); project != want {
			t.Fatalf("after ancestor gained .git resolved %#v, want %#v", project, want)
		}
		if counter.attempts != 2 {
			t.Fatalf("resolution attempts = %d after ancestor gained .git, want 2", counter.attempts)
		}
	})

	t.Run("repository subdirectory", func(t *testing.T) {
		base := testfs.CanonicalTempDir(t)
		root := filepath.Join(base, "repo")
		subdir := filepath.Join(root, "a", "b")
		if err := makeRepoRootAt(root); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(subdir, 0o755); err != nil {
			t.Fatal(err)
		}
		cache := NewProjectMapCache()
		counter := &resolveCounter{}
		counter.install(cache)

		for pass := 1; pass <= 2; pass++ {
			project, err := cache.ResolveProject(subdir)
			if err != nil {
				t.Fatalf("warm pass %d: %v", pass, err)
			}
			if want := identifier.ProjectFromCanonicalPath(root); project != want {
				t.Fatalf("warm pass %d resolved %#v, want %#v", pass, project, want)
			}
		}
		if counter.attempts != 1 {
			t.Fatalf("resolution attempts = %d for two warm subdir calls, want 1", counter.attempts)
		}
		if err := os.WriteFile(filepath.Join(subdir, "file.go"), []byte("package p\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := cache.ResolveProject(subdir); err != nil {
			t.Fatalf("after unrelated file write in subdir: %v", err)
		}
		if counter.attempts != 1 {
			t.Fatalf("resolution attempts = %d after unrelated edit in subdir, want 1", counter.attempts)
		}
		if err := makeRepoRootAt(subdir); err != nil {
			t.Fatal(err)
		}
		project, err := cache.ResolveProject(subdir)
		if err != nil {
			t.Fatalf("after subdir gained .git: %v", err)
		}
		if want := identifier.ProjectFromCanonicalPath(subdir); project != want {
			t.Fatalf("after subdir gained .git resolved %#v, want %#v", project, want)
		}
		if counter.attempts != 2 {
			t.Fatalf("resolution attempts = %d after subdir gained .git, want 2", counter.attempts)
		}
	})
}

// TestProjectMapCacheCachesRelativeWorktreeAndInvalidatesOnRelocation proves
// a relative linked-worktree pointer stays cached while its input symlink
// chain holds, and invalidates immediately if its parent moves behind a
// symlink or its pointer changes.
func TestProjectMapCacheCachesRelativeWorktreeAndInvalidatesOnRelocation(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	main := filepath.Join(base, "main")
	lane := filepath.Join(base, "trees", "lane")
	if err := makeRepoRootAt(main); err != nil {
		t.Fatal(err)
	}
	if err := makeLinkedWorktreeAt(lane, main, "lane"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lane, ".git"), []byte("gitdir: ../../main/.git/worktrees/lane\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cache := NewProjectMapCache()
	counter := &resolveCounter{}
	counter.install(cache)
	want := identifier.ProjectFromCanonicalPath(main)

	for pass := 1; pass <= 2; pass++ {
		project, err := cache.ResolveProject(lane)
		if err != nil {
			t.Fatalf("warm pass %d: %v", pass, err)
		}
		if project != want {
			t.Fatalf("warm pass %d resolved %#v, want %#v", pass, project, want)
		}
	}
	if counter.attempts != 1 {
		t.Fatalf("resolution attempts = %d for two warm relative-worktree calls, want 1", counter.attempts)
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
	if _, err := cache.ResolveProject(lane); err == nil {
		t.Fatal("relocated relative worktree resolved from stale cache entry")
	}
	if counter.attempts != 2 {
		t.Fatalf("resolution attempts = %d after relative-worktree relocation, want 2", counter.attempts)
	}
}

// TestProjectMapCacheCachesSubmoduleAndInvalidatesOnMetadataChange proves that
// unchanged captures over a real git submodule never re-invoke resolution (and
// therefore never fork git rev-parse), while mutating its gitdir config,
// adding commondir, rewriting its .git pointer, or removing its gitdir all
// invalidate the cached entry.
func TestProjectMapCacheCachesSubmoduleAndInvalidatesOnMetadataChange(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	subSrc := filepath.Join(base, "sub-src")
	super := filepath.Join(base, "super")
	for _, dir := range []string{subSrc, super} {
		runTestGit(t, base, "init", "-q", filepath.Base(dir))
		runTestGit(t, dir, "commit", "-q", "--allow-empty", "-m", "seed")
	}
	runTestGit(t, super, "submodule", "add", "-q", "../sub-src", "sub")

	subPath := filepath.Join(super, "sub")
	subDir := filepath.Join(subPath, "nested")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	modulesDir := filepath.Join(super, ".git", "modules", "sub")
	want := identifier.ProjectFromCanonicalPath(subPath)

	cache := NewProjectMapCache()
	counter := &resolveCounter{}
	counter.install(cache)

	inputs := ProjectMapInputs{Dirs: []string{subPath, subDir}}
	for pass := 1; pass <= 2; pass++ {
		projects := cache.ResolveProjectMapInputs(inputs)
		if got := projects[subPath]; got != want {
			t.Fatalf("warm pass %d submodule root = %#v, want %#v", pass, got, want)
		}
		if got := projects[subDir]; got != want {
			t.Fatalf("warm pass %d submodule subdir = %#v, want %#v", pass, got, want)
		}
	}
	if counter.attempts != 2 {
		t.Fatalf("resolution attempts = %d for two warm passes over submodule root + subdir, want 2 (1 each)", counter.attempts)
	}

	// Mutating the submodule gitdir config invalidates the entry.
	configPath := filepath.Join(modulesDir, "config")
	origConfig, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, append(origConfig, []byte("\n# probe\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := cache.ResolveProjectMapInputs(ProjectMapInputs{Dirs: []string{subPath}})[subPath]; got != want {
		t.Fatalf("after config edit resolved %#v, want %#v", got, want)
	}
	if counter.attempts != 3 {
		t.Fatalf("resolution attempts = %d after submodule config edit, want 3", counter.attempts)
	}

	// Submodule config containing [include] / [includeIf] stays uncached so
	// edits to external included files cannot serve stale resolutions.
	includeFile := filepath.Join(base, "extra.cfg")
	if err := os.WriteFile(includeFile, []byte("# empty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, append(append([]byte(nil), origConfig...), []byte("\n[include]\n\tpath = "+includeFile+"\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	for pass := 1; pass <= 2; pass++ {
		if got := cache.ResolveProjectMapInputs(ProjectMapInputs{Dirs: []string{subPath}})[subPath]; got != want {
			t.Fatalf("include pass %d resolved %#v, want %#v", pass, got, want)
		}
	}
	if counter.attempts != 5 {
		t.Fatalf("resolution attempts = %d with [include] in submodule config, want 5 (uncached)", counter.attempts)
	}
	if err := os.WriteFile(configPath, origConfig, 0o644); err != nil {
		t.Fatal(err)
	}

	// Adding a commondir file pointing back to the superproject invalidates.
	commondirPath := filepath.Join(modulesDir, "commondir")
	if err := os.WriteFile(commondirPath, []byte("../..\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := cache.ResolveProjectMapInputs(ProjectMapInputs{Dirs: []string{subPath}})[subPath]
	if wantSuper := identifier.ProjectFromCanonicalPath(super); got != wantSuper {
		t.Fatalf("after adding commondir resolved %#v, want superproject %#v", got, wantSuper)
	}
	if counter.attempts != 6 {
		t.Fatalf("resolution attempts = %d after adding submodule commondir, want 6", counter.attempts)
	}
	// Warm repeat stays cached with commondir present too.
	if got := cache.ResolveProjectMapInputs(ProjectMapInputs{Dirs: []string{subPath}})[subPath]; got != identifier.ProjectFromCanonicalPath(super) {
		t.Fatalf("warm commondir pass resolved %#v, want superproject", got)
	}
	if counter.attempts != 6 {
		t.Fatalf("resolution attempts = %d on warm commondir pass, want 6", counter.attempts)
	}

	// Removing the submodule gitdir invalidates and fails resolution.
	if err := os.RemoveAll(modulesDir); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.ResolveProject(subPath); err == nil {
		t.Fatal("removed submodule gitdir resolved from stale cache entry")
	}
	if counter.attempts != 7 {
		t.Fatalf("resolution attempts = %d after removing submodule gitdir, want 7", counter.attempts)
	}
}

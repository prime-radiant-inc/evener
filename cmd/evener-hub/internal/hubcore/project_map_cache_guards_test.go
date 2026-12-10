package hubcore

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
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

// TestProjectMapCacheDoesNotRetryAMissingPathWhileItsAncestorHolds pins the
// negative-cache contract: a resolution that fails because its working
// directory is missing is retried only when the nearest existing ancestor's
// identity changes. A memoized failure answers only its own path, so another
// missing path under the same ancestor still resolves.
func TestProjectMapCacheDoesNotRetryAMissingPathWhileItsAncestorHolds(t *testing.T) {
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

// TestNearestExistingProjectMapDirRefusesUnstattablePrefixes pins the walk's
// admission rule: a component that cannot be statted is not the same as a
// missing component, and the directory above it cannot guard the failure.
func TestNearestExistingProjectMapDirRefusesUnstattablePrefixes(t *testing.T) {
	base := testfs.CanonicalTempDir(t)
	path := filepath.Join(base, strings.Repeat("x", 300), "leaf")
	if ancestor, info, ok := nearestExistingProjectMapDir(path); ok {
		t.Fatalf("ancestor scan admitted %q as the guard for %q (%v) past a component it could not stat", ancestor, path, info)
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

// TestProjectMapCacheRetriesAMissingPathWhenTheAncestorChanges pins every
// ancestor dimension the negative entry stamps: a change in any one of them
// invalidates the memoized failure and the next call resolves again. The
// mtime and mode devices move ctime too; the ctime device holds mtime and mode
// still, which is the only privilege-free inode mutation that moves just the
// change time.
func TestProjectMapCacheRetriesAMissingPathWhenTheAncestorChanges(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, ancestor string)
	}{
		{
			name: "mtime",
			mutate: func(t *testing.T, ancestor string) {
				t.Helper()
				before, err := os.Stat(ancestor)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(ancestor, before.ModTime(), before.ModTime().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				after, err := os.Stat(ancestor)
				if err != nil {
					t.Fatal(err)
				}
				if after.ModTime().Equal(before.ModTime()) {
					t.Fatal("fixture did not move the ancestor's mtime")
				}
			},
		},
		{
			name: "mode",
			mutate: func(t *testing.T, ancestor string) {
				t.Helper()
				before, err := os.Stat(ancestor)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(ancestor, 0o700); err != nil {
					t.Fatal(err)
				}
				after, err := os.Stat(ancestor)
				if err != nil {
					t.Fatal(err)
				}
				if after.Mode() == before.Mode() {
					t.Fatal("fixture did not move the ancestor's mode")
				}
			},
		},
		{
			name: "ctime",
			mutate: func(t *testing.T, ancestor string) {
				t.Helper()
				// The kernel stamps inode times from a tick-granular clock;
				// separate the mutation from the admission read.
				time.Sleep(20 * time.Millisecond)
				before, err := os.Stat(ancestor)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(ancestor, before.ModTime().Add(time.Hour), before.ModTime()); err != nil {
					t.Fatal(err)
				}
				after, err := os.Stat(ancestor)
				if err != nil {
					t.Fatal(err)
				}
				if !after.ModTime().Equal(before.ModTime()) || after.Mode() != before.Mode() {
					t.Fatal("ctime fixture moved mtime or mode")
				}
				if apptranscript.FileChangeIdentity(after) == "" {
					t.Skip("platform exposes no file change time")
				}
				if apptranscript.FileChangeIdentity(after) == apptranscript.FileChangeIdentity(before) {
					t.Fatal("fixture did not move the ancestor's ctime")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := testfs.CanonicalTempDir(t)
			ancestor := filepath.Join(base, "ancestor")
			if err := os.MkdirAll(ancestor, 0o755); err != nil {
				t.Fatal(err)
			}
			missing := filepath.Join(ancestor, "gone", "leaf")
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
				t.Fatalf("resolution attempts = %d before the mutation, want 1", counter.attempts)
			}

			tc.mutate(t, ancestor)

			if _, err := cache.ResolveProject(missing); err == nil {
				t.Fatal("resolved a missing path")
			}
			if counter.attempts != 2 {
				t.Fatalf("resolution attempts = %d after the ancestor's %s changed, want 2: the negative entry must revalidate every dimension", counter.attempts, tc.name)
			}
			if _, err := cache.ResolveProject(missing); err == nil {
				t.Fatal("resolved a missing path")
			}
			if counter.attempts != 2 {
				t.Fatalf("resolution attempts = %d for two calls after the retry, want 2: the retried failure must be memoized under the new identity", counter.attempts)
			}
		})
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

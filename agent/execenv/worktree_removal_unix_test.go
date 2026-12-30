//go:build linux || darwin

package execenv

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/internal/testfs"
)

// removalRepo is a repository with two linked worktrees, seen through a sandbox
// that write-denies every git pointer file, as the kernel layer does.
type removalRepo struct {
	env                     *LocalExecutionEnvironment
	main, registry          string
	lane, sibling           string
	laneEntry, siblingEntry string
}

func newRemovalRepo(t *testing.T, laneDir string) *removalRepo {
	t.Helper()
	main := testfs.CanonicalTempDir(t)
	if laneDir == "" {
		laneDir = filepath.Join(main, "lanes")
	}
	registry := filepath.Join(main, ".git", "worktrees")
	r := &removalRepo{
		main: main, registry: registry,
		lane: filepath.Join(laneDir, "boxed"), laneEntry: filepath.Join(registry, "boxed"),
		sibling: filepath.Join(laneDir, "sibling"), siblingEntry: filepath.Join(registry, "sibling"),
	}
	r.git(t, "init", "-q")
	writeRemovalFile(t, filepath.Join(main, "dir", "file"), "x")
	r.git(t, "add", ".")
	r.git(t, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "base")
	r.git(t, "worktree", "add", "-q", r.lane)
	r.git(t, "worktree", "add", "-q", r.sibling)

	var protected []string
	for _, dir := range []string{r.laneEntry, r.siblingEntry} {
		for _, leaf := range []string{"config", "config.worktree", "gitdir", "commondir"} {
			protected = append(protected, filepath.Join(dir, leaf))
		}
	}
	r.env = NewLocalExecutionEnvironment(main)
	r.env.Sandbox = &sandbox.ResolvedPolicy{
		Mode:     sandbox.ModeWorkspaceWrite,
		FileTool: sandbox.AccessScope{Read: sandbox.ReadAnywhere, WriteRoots: []string{main, laneDir}},
		Git: sandbox.GitLayout{
			CommonDir:      filepath.Join(main, ".git"),
			ProtectedPaths: append(protected, filepath.Join(r.lane, ".git"), filepath.Join(r.sibling, ".git")),
		},
	}
	t.Cleanup(r.env.Cleanup)
	return r
}

func (r *removalRepo) git(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", r.main}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func writeRemovalFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// assertWhole fails unless the worktree at path still has its files and its
// registry entry.
func assertWhole(t *testing.T, path, entry string) {
	t.Helper()
	for _, file := range []string{
		filepath.Join(path, ".git"), filepath.Join(path, "dir", "file"),
		filepath.Join(entry, "HEAD"), filepath.Join(entry, "gitdir"), filepath.Join(entry, "index"),
	} {
		if _, err := os.Lstat(file); err != nil {
			t.Errorf("%s: %v", file, err)
		}
	}
}

func assertGone(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("%s is still there (lstat err %v)", path, err)
		}
	}
}

func approveRemoval(string) error { return nil }

func chmodForTest(t *testing.T, mode os.FileMode, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatalf("chmod: %v", err)
		}
	}
}

// Go's module cache is read-only, and so is much of what builds leave behind.
// The owner can delete it all the same, and nothing a link leads to changes.
func TestRemoveWorktreeDeletesReadOnlyDirectories(t *testing.T) {
	t.Parallel()
	r := newRemovalRepo(t, "")
	module := filepath.Join(r.lane, "cache", "module")
	writeRemovalFile(t, filepath.Join(module, "file"), "x")
	outside := filepath.Join(r.main, "outside")
	writeRemovalFile(t, filepath.Join(outside, "file"), "x")
	if err := os.Symlink(outside, filepath.Join(module, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	chmodForTest(t, 0o555, outside, module, filepath.Dir(module), r.lane)
	t.Cleanup(func() {
		for _, path := range []string{outside, r.lane, filepath.Dir(module), module} {
			_ = os.Chmod(path, 0o755)
		}
	})

	if err := r.env.RemoveWorktree(r.lane, approveRemoval); err != nil {
		t.Errorf("RemoveWorktree: %v", err)
	}
	assertGone(t, r.lane, r.laneEntry)
	assertWhole(t, r.sibling, r.siblingEntry)
	if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0o555 {
		t.Errorf("the link's target changed: %v (err %v)", info, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "file")); err != nil {
		t.Errorf("the link's target lost its file: %v", err)
	}
}

func TestRemoveWorktreeDeletesTheLaneAndItsEntry(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(t *testing.T, r *removalRepo){
		"as created": func(*testing.T, *removalRepo) {},
		"relative pointers": func(t *testing.T, r *removalRepo) {
			writeRemovalFile(t, filepath.Join(r.lane, ".git"), "gitdir: ../../.git/worktrees/boxed\n")
			writeRemovalFile(t, filepath.Join(r.laneEntry, "gitdir"), "../../../lanes/boxed/.git\n")
		},
		"links inside the lane": func(t *testing.T, r *removalRepo) {
			for _, target := range []string{r.sibling, filepath.Join(r.sibling, "dir", "file")} {
				if err := os.Symlink(target, filepath.Join(r.lane, "dir", "to-"+filepath.Base(target))); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			}
		},
		"the lane already gone": func(t *testing.T, r *removalRepo) {
			if err := os.RemoveAll(r.lane); err != nil {
				t.Fatalf("RemoveAll: %v", err)
			}
		},
		"both already gone": func(t *testing.T, r *removalRepo) {
			r.git(t, "worktree", "remove", r.lane)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRemovalRepo(t, "")
			prepare(t, r)
			if err := r.env.CheckWorktreeRemovable(r.lane); err != nil {
				t.Fatalf("CheckWorktreeRemovable: %v", err)
			}
			if err := r.env.RemoveWorktree(r.lane, approveRemoval); err != nil {
				t.Fatalf("RemoveWorktree: %v", err)
			}
			assertGone(t, r.lane, r.laneEntry)
			assertWhole(t, r.sibling, r.siblingEntry)
		})
	}
}

func TestRemoveWorktreeRefusesWithoutDeleting(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, r *removalRepo)
		confirm func(string) error
		// late is a refusal only the removal itself can make.
		late bool
	}{
		{"locked", func(t *testing.T, r *removalRepo) {
			r.git(t, "worktree", "lock", r.lane)
		}, approveRemoval, true},
		{"not confirmed", func(*testing.T, *removalRepo) {}, func(string) error { return errors.New("dirty") }, true},
		{"the lane points at another entry", func(t *testing.T, r *removalRepo) {
			writeRemovalFile(t, filepath.Join(r.lane, ".git"), "gitdir: "+r.siblingEntry+"\n")
		}, approveRemoval, false},
		{"no entry names the lane", func(t *testing.T, r *removalRepo) {
			writeRemovalFile(t, filepath.Join(r.laneEntry, "gitdir"), filepath.Join(r.main, "elsewhere", ".git")+"\n")
		}, approveRemoval, false},
		{"two entries name the lane", func(t *testing.T, r *removalRepo) {
			writeRemovalFile(t, filepath.Join(r.siblingEntry, "gitdir"), filepath.Join(r.lane, ".git")+"\n")
		}, approveRemoval, false},
		{"the entry is a link", func(t *testing.T, r *removalRepo) {
			if err := os.Rename(r.laneEntry, filepath.Join(r.main, "aside")); err != nil {
				t.Fatalf("rename: %v", err)
			}
			if err := os.Symlink(filepath.Join(r.main, "aside"), r.laneEntry); err != nil {
				t.Fatalf("symlink: %v", err)
			}
		}, approveRemoval, false},
		{"no write authority", func(_ *testing.T, r *removalRepo) {
			r.env.Sandbox.FileTool.WriteRoots = nil
		}, approveRemoval, false},
		{"the lane outside the write roots", func(_ *testing.T, r *removalRepo) {
			r.env.Sandbox.FileTool.WriteRoots = []string{filepath.Join(r.main, ".git")}
		}, approveRemoval, false},
		{"the registry outside the write roots", func(_ *testing.T, r *removalRepo) {
			r.env.Sandbox.FileTool.WriteRoots = []string{filepath.Dir(r.lane)}
		}, approveRemoval, false},
		{"a masked path in the lane", func(_ *testing.T, r *removalRepo) {
			r.env.Sandbox.MaskedPaths = []string{filepath.Join(r.lane, "dir")}
		}, approveRemoval, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRemovalRepo(t, "")
			tc.prepare(t, r)
			if err := r.env.CheckWorktreeRemovable(r.lane); (err == nil) != tc.late {
				t.Errorf("CheckWorktreeRemovable = %v, want a refusal: %v", err, !tc.late)
			}
			if err := r.env.RemoveWorktree(r.lane, tc.confirm); err == nil {
				t.Error("RemoveWorktree reported success")
			}
			assertWhole(t, r.lane, r.laneEntry)
			assertWhole(t, r.sibling, r.siblingEntry)
		})
	}
}

// The directory deleted is the one that was checked, whatever has taken its name
// since.
func TestRemoveWorktreeRefusesALaneSwappedAfterTheCheck(t *testing.T) {
	t.Parallel()
	for name, replace := range map[string]func(r *removalRepo) error{
		"directory": func(r *removalRepo) error { return os.Rename(r.sibling, r.lane) },
		"link":      func(r *removalRepo) error { return os.Symlink(r.sibling, r.lane) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRemovalRepo(t, "")
			aside := r.lane + "-aside"
			err := r.env.RemoveWorktree(r.lane, func(string) error {
				if err := os.Rename(r.lane, aside); err != nil {
					return err
				}
				return replace(r)
			})
			if err == nil {
				t.Error("RemoveWorktree reported success")
			}
			assertWhole(t, aside, r.laneEntry)
			if name == "directory" {
				assertWhole(t, r.lane, r.siblingEntry)
			} else {
				assertWhole(t, r.sibling, r.siblingEntry)
			}
		})
	}
}

// A lane on another file system than the registry cannot be moved into its entry,
// so it is deleted in place. One stopped partway is still a worktree git lists,
// and forcing the removal again finishes it.
func TestRemoveWorktreeAcrossFileSystems(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root opens every directory")
	}
	laneDir, err := os.MkdirTemp("/dev/shm", "evener-removal-*")
	if err != nil {
		t.Skipf("no second file system: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(laneDir) })
	r := newRemovalRepo(t, laneDir)
	if info, err := os.Stat(r.main); err != nil || sameFileSystem(t, laneDir, info) {
		t.Skipf("no second file system (stat err %v)", err)
	}
	// tmpfs lists the newest entry first, so the file goes before the directory
	// nobody can open, and in directory order .git would go before both.
	stuck := filepath.Join(r.lane, "stuck")
	if err := os.Mkdir(stuck, 0); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(stuck, 0o755) })
	lost := filepath.Join(r.lane, "lost")
	writeRemovalFile(t, lost, "x")
	pointer, err := os.ReadFile(filepath.Join(r.lane, ".git"))
	if err != nil {
		t.Fatalf("read .git: %v", err)
	}
	if err := os.Remove(filepath.Join(r.lane, ".git")); err != nil {
		t.Fatalf("remove .git: %v", err)
	}
	writeRemovalFile(t, filepath.Join(r.lane, ".git"), string(pointer))

	if err := r.env.RemoveWorktree(r.lane, approveRemoval); err == nil {
		t.Fatal("RemoveWorktree reported success")
	}
	assertGone(t, lost)
	for _, kept := range []string{filepath.Join(r.lane, ".git"), filepath.Join(r.laneEntry, "gitdir"), filepath.Join(r.laneEntry, "index")} {
		if _, err := os.Lstat(kept); err != nil {
			t.Errorf("the interrupted removal lost %s: %v", kept, err)
		}
	}
	if err := exec.Command("git", "-C", r.lane, "rev-parse", "HEAD").Run(); err != nil {
		t.Errorf("git no longer knows the partial worktree: %v", err)
	}

	chmodForTest(t, 0o755, stuck)
	if err := r.env.RemoveWorktree(r.lane, approveRemoval); err != nil {
		t.Fatalf("RemoveWorktree again: %v", err)
	}
	assertGone(t, r.lane, r.laneEntry)
	assertWhole(t, r.sibling, r.siblingEntry)
}

func sameFileSystem(t *testing.T, path string, other os.FileInfo) bool {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	return info.Sys().(*syscall.Stat_t).Dev == other.Sys().(*syscall.Stat_t).Dev
}

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
)

// newCheckoutLanesRepo is a session whose worktrees live inside the checkout,
// beside a second lane and a hand-made worktree that no removal of another lane
// may touch. Each bystander holds an untracked file, so nothing collects it.
// With sandboxed set it builds on newSandboxedWorktreeRepo, so the test using it
// must be a serial top-level test.
func newCheckoutLanesRepo(t *testing.T, sandboxed bool) (r *wtRepo, bystanders []string) {
	t.Helper()
	if sandboxed {
		r, _ = newSandboxedWorktreeRepo(t)
	} else {
		r = newWorktreeRepo(t)
	}
	r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
	bystanders = []string{
		r.createAndLeave(t, "sibling"),
		r.addUnmanagedWorktreeAt(t, filepath.Join(r.mainRoot, "bystander", "worktrees", "boxed"), "handmade"),
	}
	for _, path := range bystanders {
		if err := os.WriteFile(filepath.Join(path, "kept"), nil, 0o644); err != nil {
			t.Fatalf("write kept: %v", err)
		}
	}
	return r, bystanders
}

// assertWorktreesIntact fails unless every path is a working worktree that still
// holds its untracked file.
func (r *wtRepo) assertWorktreesIntact(t *testing.T, paths []string) {
	t.Helper()
	for _, path := range paths {
		r.porcelainEntry(t, path)
		if status := strings.TrimSpace(wtGit(t, path, "status", "--porcelain")); status != "?? kept" {
			t.Fatalf("status of %s = %q, want only its untracked file", path, status)
		}
	}
}

// assertOnlyRegistered fails unless git's registry holds exactly the worktrees
// at paths, all of them intact.
func (r *wtRepo) assertOnlyRegistered(t *testing.T, paths []string) {
	t.Helper()
	r.assertWorktreesIntact(t, paths)
	entries, err := os.ReadDir(filepath.Join(r.mainRoot, ".git", "worktrees"))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != len(paths) {
		t.Fatalf("registry holds %v, want one entry for each of %v", entries, paths)
	}
}

// REAL bwrap: the sandbox keeps files in every registry entry read-only, so each
// operation that removes a lane has to clear the entry some other way than by
// running git in the sandbox.
func TestSandboxedSessionRemovesLanesInsideTheCheckout(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	ctx := context.Background()
	named := func(t *testing.T, r *wtRepo) (string, string) { return "boxed", r.createAndLeave(t, "boxed") }
	delegate := func(t *testing.T, r *wtRepo) (string, string) {
		id, lane, _ := r.seedStableIsolationLane(t)
		return id, lane
	}
	for _, tc := range []struct {
		name string
		seed func(*testing.T, *wtRepo) (name, path string)
		op   func(t *testing.T, r *wtRepo, name, path string) error
		// branchKept also means the record stays, marked removed.
		branchKept bool
	}{
		{"remove", named, func(_ *testing.T, r *wtRepo, name, _ string) error {
			_, err := r.s.worktreeRemove(ctx, name, false, false, false)
			return err
		}, true},
		{"remove with its branch", named, func(_ *testing.T, r *wtRepo, name, _ string) error {
			_, err := r.s.worktreeRemove(ctx, name, false, false, true)
			return err
		}, false},
		{"remove dirty", named, func(t *testing.T, r *wtRepo, name, path string) error {
			r.writeUntracked(t, path)
			_, err := r.s.worktreeRemove(ctx, name, false, true, true)
			return err
		}, false},
		// What a removal stopped partway leaves on another file system.
		{"remove partly deleted", named, func(t *testing.T, r *wtRepo, name, path string) error {
			tracked := strings.Fields(wtGit(t, path, "ls-files"))
			if err := os.Remove(filepath.Join(path, tracked[0])); err != nil {
				t.Fatalf("remove: %v", err)
			}
			if _, err := r.s.worktreeRemove(ctx, name, false, false, true); err == nil {
				t.Error("remove took a partial lane without force_dirty")
			}
			_, err := r.s.worktreeRemove(ctx, name, false, true, true)
			return err
		}, false},
		{"dispose", delegate, func(_ *testing.T, r *wtRepo, name, _ string) error {
			_, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{})
			return err
		}, false},
		{"dispose keeping the branch", delegate, func(_ *testing.T, r *wtRepo, name, _ string) error {
			_, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{KeepBranch: true})
			return err
		}, true},
		{"dispose keeping the branch of a deleted folder", delegate, func(t *testing.T, r *wtRepo, name, path string) error {
			if err := os.Chmod(filepath.Join(path, "cache", "module"), 0o755); err != nil {
				t.Fatalf("chmod: %v", err)
			}
			deleteLaneFolder(t, path)
			_, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{KeepBranch: true})
			return err
		}, true},
		{"sweep", named, func(_ *testing.T, r *wtRepo, _, _ string) error {
			_, err := r.s.worktreeSweep(ctx, 0)
			return err
		}, false},
		{"close", delegate, func(_ *testing.T, r *wtRepo, _, _ string) error {
			r.s.disposeDelegateLanesAtClose(ctx)
			return nil
		}, false},
		{"rollback", delegate, func(_ *testing.T, r *wtRepo, name, path string) error {
			r.s.rollbackFreshDelegateWorktree(name, name, path, r.s.worktreeStateSnapshot().Project)
			return nil
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, bystanders := newCheckoutLanesRepo(t, true)
			name, path := tc.seed(t, r)
			r.leaveReadOnlyCache(t, path)
			if err := tc.op(t, r, name, path); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("the lane is still at %s (lstat err %v)", path, err)
			}
			r.assertOnlyRegistered(t, bystanders)
			if got := r.branchExists(t, name); got != tc.branchKept {
				t.Fatalf("branch exists = %v, want %v", got, tc.branchKept)
			}
			sc, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), name)
			if tc.branchKept && (err != nil || !sc.WorktreeRemoved) {
				t.Fatalf("record = %+v (err %v), want it marked removed", sc, err)
			}
			if !tc.branchKept && !os.IsNotExist(err) {
				t.Fatalf("record = %+v (err %v), want none", sc, err)
			}
		})
	}
}

// REAL bwrap: a removal that is interrupted while the lane is deleted leaves
// something the same operation, or sweep, can finish.
func TestInterruptedSandboxedRemovalIsFinishedByRetrying(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	ctx := context.Background()
	remove := func(r *wtRepo, name string) error {
		_, err := r.s.worktreeRemove(ctx, name, false, false, true)
		return err
	}
	dispose := func(r *wtRepo, name string) error {
		_, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{})
		return err
	}
	disposeKeeping := func(r *wtRepo, name string) error {
		_, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{KeepBranch: true})
		return err
	}
	sweep := func(r *wtRepo, _ string) error {
		_, err := r.s.worktreeSweep(ctx, 0)
		return err
	}
	for _, tc := range []struct {
		name             string
		delegate, closed bool
		finish           func(*wtRepo, string) error
		// recordKept is for sweep, which leaves a fresh record to a later run, and
		// for keep_branch. The branch stays with the record.
		recordKept bool
	}{
		{"remove", false, false, remove, false},
		{"sweep", false, false, sweep, true},
		{"dispose", true, false, dispose, false},
		// dispose closes the delegate for good before it removes the lane.
		{"dispose again", true, true, dispose, false},
		{"dispose keeping the branch", true, false, disposeKeeping, true},
		{"dispose again keeping the branch", true, true, disposeKeeping, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, bystanders := newCheckoutLanesRepo(t, true)
			var name, path string
			if tc.delegate {
				name, path, _ = r.seedStableIsolationLane(t)
			} else {
				name, path = "boxed", r.createAndLeave(t, "boxed")
			}
			if tc.closed {
				if err := r.s.prepareStableLaneDisposal(name); err != nil {
					t.Fatalf("prepareStableLaneDisposal: %v", err)
				}
				r.unlockLane(t, path)
			}
			moved := filepath.Join(worktreeInternalDir(t, r.mainRoot, path), "evener-removed-lane")
			if err := os.Rename(path, moved); err != nil {
				t.Fatalf("rename: %v", err)
			}
			if err := os.Remove(filepath.Join(moved, ".git")); err != nil {
				t.Fatalf("remove: %v", err)
			}

			if err := tc.finish(r, name); err != nil {
				t.Fatalf("retry: %v", err)
			}
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("the lane is still at %s (lstat err %v)", path, err)
			}
			r.assertOnlyRegistered(t, bystanders)
			if _, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), name); os.IsNotExist(err) == tc.recordKept {
				t.Fatalf("record read err = %v, want kept %v", err, tc.recordKept)
			}
			if got := r.branchExists(t, name); got != tc.recordKept {
				t.Fatalf("branch exists = %v, want %v", got, tc.recordKept)
			}
		})
	}
}

// REAL bwrap: without force, a clean lane is kept for an initialized submodule,
// whose repository may hold the only copy of its commits.
func TestSandboxedRemovalKeepsAnInitializedSubmodule(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	for _, initialized := range []bool{true, false} {
		t.Run(fmt.Sprintf("initialized=%v", initialized), func(t *testing.T) {
			t.Parallel()
			r, bystanders := newCheckoutLanesRepo(t, true)
			lane := r.createAndLeave(t, "boxed")
			submodule := filepath.Join(lane, "vendored", "sub")
			head := strings.TrimSpace(wtGit(t, lane, "rev-parse", "HEAD"))
			if initialized {
				wtGit(t, lane, "clone", "--quiet", lane, submodule)
			} else if err := os.MkdirAll(submodule, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			wtGit(t, lane, "update-index", "--add", "--cacheinfo", "160000,"+head+",vendored/sub")
			wtGit(t, lane, "commit", "-m", "a submodule")
			if status := wtGit(t, lane, "status", "--porcelain"); status != "" {
				t.Fatalf("the lane is not clean: %q", status)
			}

			_, err := r.s.worktreeRemove(context.Background(), "boxed", true, false, false)
			if initialized {
				if err == nil {
					t.Fatal("remove took the submodule without force_dirty")
				}
				r.porcelainEntry(t, lane)
				wtGit(t, submodule, "rev-parse", "HEAD")
				_, err = r.s.worktreeRemove(context.Background(), "boxed", true, true, false)
			}
			if err != nil {
				t.Fatalf("remove: %v", err)
			}
			r.assertOnlyRegistered(t, bystanders)
		})
	}
}

// Git says what is in a lane, so the check reads no ignored directory: one that
// cannot be read is no obstacle.
func TestLossCheckReadsNoIgnoredDirectory(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable directories")
	}
	r := newWorktreeRepo(t)
	lane := r.createAndLeave(t, "cached")
	if err := os.WriteFile(filepath.Join(lane, ".gitignore"), []byte("cache/\n"), 0o644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	wtGit(t, lane, "add", ".gitignore")
	wtGit(t, lane, "commit", "-m", "ignore the cache")
	if err := errors.Join(os.Mkdir(filepath.Join(lane, "cache"), 0o755), os.Mkdir(filepath.Join(lane, "cache", "sealed"), 0)); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	run, _, done, err := r.s.worktreeControlRun(context.Background(), r.mainRoot)
	if err != nil {
		t.Fatalf("worktreeControlRun: %v", err)
	}
	defer done()
	entry := strings.TrimSpace(wtGit(t, lane, "rev-parse", "--absolute-git-dir"))
	if err := worktree.RequireNothingToLose(run, lane, entry); err != nil {
		t.Fatalf("a clean lane is not removable: %v", err)
	}
}

// REAL bwrap for the sandboxed half: a command can swap the lane, or a directory
// above it, for a link to a worktree nobody asked to remove.
func TestRemovalFollowsNoLink(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	ctx := context.Background()
	links := map[string]func(t *testing.T, r *wtRepo, lane, bystander string){
		"lane": func(t *testing.T, _ *wtRepo, lane, bystander string) {
			if err := os.Rename(lane, lane+"-aside"); err != nil {
				t.Fatalf("rename: %v", err)
			}
			if err := os.Symlink(bystander, lane); err != nil {
				t.Fatalf("symlink: %v", err)
			}
		},
		"ancestor": func(t *testing.T, r *wtRepo, _, _ string) {
			if err := os.Rename(filepath.Join(r.mainRoot, ".evener"), filepath.Join(r.mainRoot, "aside")); err != nil {
				t.Fatalf("rename: %v", err)
			}
			if err := os.Symlink("bystander", filepath.Join(r.mainRoot, ".evener")); err != nil {
				t.Fatalf("symlink: %v", err)
			}
		},
	}
	for _, sandboxed := range []bool{true, false} {
		for where, link := range links {
			for _, delegate := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s sandboxed=%v delegate=%v", where, sandboxed, delegate), func(t *testing.T) {
					t.Parallel()
					r, bystanders := newCheckoutLanesRepo(t, sandboxed)
					var name, lane string
					if delegate {
						name, lane, _ = r.seedStableIsolationLane(t)
					} else {
						name, lane = "boxed", r.createAndLeave(t, "boxed")
					}
					// Clean, and where the link leads, so nothing but the
					// link's refusal keeps it.
					bystander := filepath.Join(r.mainRoot, "bystander", "worktrees", name)
					if delegate {
						r.addUnmanagedWorktreeAt(t, bystander, "bystander")
					} else if err := os.Remove(filepath.Join(bystanders[1], "kept")); err != nil {
						t.Fatalf("remove kept: %v", err)
					}
					link(t, r, lane, bystander)
					intact := func(after string) {
						t.Helper()
						r.porcelainEntry(t, bystander)
						if status := wtGit(t, bystander, "status", "--porcelain"); status != "" {
							t.Fatalf("after %s: status of the hand-made worktree = %q", after, status)
						}
					}

					if delegate {
						if _, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{Force: true, ForceDirty: true}); err == nil {
							t.Error("dispose followed the link")
						}
						intact("dispose")
						r.s.disposeDelegateLanesAtClose(ctx)
						intact("close")
						r.s.rollbackFreshDelegateWorktree(name, name, lane, r.s.worktreeStateSnapshot().Project)
						intact("rollback")
						return
					}
					if _, err := r.s.worktreeSweep(ctx, 0); err != nil {
						t.Fatalf("sweep: %v", err)
					}
					intact("sweep")
					if _, err := r.s.worktreeRemove(ctx, name, true, true, true); err == nil {
						t.Error("remove followed the link")
					}
					intact("remove")
				})
			}
		}
	}
}

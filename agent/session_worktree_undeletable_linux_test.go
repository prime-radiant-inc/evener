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

// leaveReadOnlyCache puts what a Go module cache leaves in the worktree at path:
// files nobody can delete before making their directory writable. git ignores it.
func (r *wtRepo) leaveReadOnlyCache(t *testing.T, path string) {
	t.Helper()
	r.ignoreEverywhere(t, "cache/")
	module := filepath.Join(path, "cache", "module")
	if err := os.MkdirAll(module, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(module, "file"), nil, 0o444); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Chmod(module, 0o555); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(module, 0o755) })
}

// REAL git: git drops a worktree from its list even when it cannot delete all of
// its files, and then never finds it again. That is a removed worktree with a
// folder left over, so its branch and record go too.
func TestALaneGitCannotDeleteIsRemovedButItsFolder(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root deletes from read-only directories")
	}
	ctx := context.Background()
	named := func(t *testing.T, r *wtRepo) (string, string) { return "boxed", r.createAndLeave(t, "boxed") }
	delegate := func(t *testing.T, r *wtRepo) (string, string) {
		id, lane, _ := r.seedStableIsolationLane(t)
		return id, lane
	}
	for name, tc := range map[string]struct {
		seed func(*testing.T, *wtRepo) (name, path string)
		op   func(t *testing.T, r *wtRepo, name string)
	}{
		"remove": {named, func(t *testing.T, r *wtRepo, name string) {
			res, err := r.s.worktreeRemove(ctx, name, false, false, true)
			if err != nil || res.Warning == "" {
				t.Errorf("remove = %+v, %v, want a warning about the folder", res, err)
			}
		}},
		"dispose": {delegate, func(t *testing.T, r *wtRepo, name string) {
			for range 2 {
				if _, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{}); err != nil {
					t.Errorf("dispose: %v", err)
				}
			}
		}},
		"sweep": {named, func(t *testing.T, r *wtRepo, _ string) {
			if _, err := r.s.worktreeSweep(ctx, 0); err != nil {
				t.Errorf("prune: %v", err)
			}
		}},
		"close": {delegate, func(_ *testing.T, r *wtRepo, _ string) {
			r.s.disposeDelegateLanesAtClose(ctx)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, bystanders := newCheckoutLanesRepo(t, false)
			name, path := tc.seed(t, r)
			r.leaveReadOnlyCache(t, path)

			tc.op(t, r, name)
			r.assertOnlyRegistered(t, bystanders)
			if _, err := os.Lstat(filepath.Join(path, "cache", "module", "file")); err != nil {
				t.Fatalf("git could delete the folder after all: %v", err)
			}
			if r.branchExists(t, name) {
				t.Error("the branch is still there")
			}
			if _, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), name); !os.IsNotExist(err) {
				t.Errorf("record read err = %v, want none", err)
			}
		})
	}
}

// REAL git and bwrap: prune goes on past a lane it cannot remove, says so, and
// finishes it once it can.
func TestSweepGoesPastALaneItCannotRemove(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	ctx := context.Background()
	for _, sandboxed := range []bool{true, false} {
		for name, obstruct := range map[string]func(t *testing.T, lane string) (unblock func()){
			// Nobody's to delete without force.
			"an initialized submodule": func(t *testing.T, lane string) func() {
				submodule := filepath.Join(lane, "vendored", "sub")
				wtGit(t, lane, "clone", "--quiet", lane, submodule)
				wtGit(t, submodule, "checkout", "--quiet", strings.Fields(wtGit(t, lane, "ls-files", "--stage", "vendored/sub"))[1])
				return func() {
					if err := os.Rename(filepath.Join(submodule, ".git"), filepath.Join(filepath.Dir(lane), "submodule.git")); err != nil {
						t.Fatalf("rename: %v", err)
					}
				}
			},
			"a directory nobody can open": func(t *testing.T, lane string) func() {
				if !sandboxed || os.Geteuid() == 0 {
					t.Skip("only evener's own removal has to finish with everything deleted")
				}
				sealed := filepath.Join(lane, "cache", "sealed")
				if err := errors.Join(os.Mkdir(filepath.Dir(sealed), 0o755), os.Mkdir(sealed, 0)); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				entry := worktreeInternalDir(t, filepath.Dir(filepath.Dir(filepath.Dir(lane))), lane)
				open := func() {
					for _, dir := range []string{sealed, filepath.Join(entry, "evener-removed-lane", "cache", "sealed")} {
						_ = os.Chmod(dir, 0o755)
					}
				}
				t.Cleanup(open)
				return open
			},
		} {
			t.Run(fmt.Sprintf("%s, sandboxed=%v", name, sandboxed), func(t *testing.T) {
				t.Parallel()
				r, bystanders := newCheckoutLanesRepo(t, sandboxed)
				r.ignoreEverywhere(t, "cache/")
				wtGit(t, r.mainRoot, "update-index", "--add", "--cacheinfo", "160000,"+r.head+",vendored/sub")
				wtGit(t, r.mainRoot, "commit", "-m", "a submodule")
				removable := []string{"aaa", "zzz"}
				for _, name := range removable {
					r.createAndLeave(t, name)
				}
				stuck := r.createAndLeave(t, "mmm")
				unblock := obstruct(t, stuck)

				res, err := r.s.worktreeSweep(ctx, 0)
				if err != nil {
					t.Fatalf("prune: %v", err)
				}
				for _, name := range removable {
					if r.branchExists(t, name) {
						t.Errorf("prune left %s: removed %+v, skipped %+v", name, res.Removed, res.Skipped)
					}
				}
				r.assertWorktreesIntact(t, bystanders)
				r.porcelainEntry(t, stuck)
				if !r.branchExists(t, "mmm") {
					t.Error("prune deleted the branch of the lane it could not remove")
				}

				unblock()
				if _, err := r.s.worktreeRemove(ctx, "mmm", false, true, true); err != nil {
					t.Fatalf("remove once it can be: %v", err)
				}
				r.assertOnlyRegistered(t, bystanders)
			})
		}
	}
}

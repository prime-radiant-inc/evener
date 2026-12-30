package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
)

// ignoreEverywhere has every worktree of the repository ignore pattern.
func (r *wtRepo) ignoreEverywhere(t *testing.T, pattern string) {
	t.Helper()
	info := filepath.Join(r.mainRoot, ".git", "info")
	if err := os.MkdirAll(info, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(info, "exclude"), []byte(pattern+"\n"), 0o644); err != nil {
		t.Fatalf("write exclude: %v", err)
	}
}

// REAL git: git deletes an ignored directory with a clean lane, even when it is
// another worktree with work of its own. Nothing that takes a lane may take one
// that holds another worktree, whatever is forced.
func TestALaneHoldingAnotherWorktreeIsKept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	named := func(t *testing.T, r *wtRepo) (string, string) { return "outer", r.createAndLeave(t, "outer") }
	delegate := func(t *testing.T, r *wtRepo) (string, string) {
		id, lane, _ := r.seedStableIsolationLane(t)
		return id, lane
	}
	foreign := func(t *testing.T, r *wtRepo) (string, string) {
		id, lane, _ := r.seedForeignUnlockedLane(t)
		r.ageBeyondGrace(t, id)
		return id, lane
	}
	remove := func(force bool) func(r *wtRepo, name string) error {
		return func(r *wtRepo, name string) error {
			_, err := r.s.worktreeRemove(ctx, name, force, force, force)
			return err
		}
	}
	dispose := func(force bool) func(r *wtRepo, id string) error {
		return func(r *wtRepo, id string) error {
			_, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{Force: force, ForceDirty: force})
			return err
		}
	}
	for _, tc := range []struct {
		name string
		seed func(*testing.T, *wtRepo) (name, path string)
		op   func(r *wtRepo, name string) error
		// refuses is for an operation on this lane alone; a pass over many
		// goes on without it.
		refuses bool
	}{
		{"remove", named, remove(false), true},
		{"remove by force", named, remove(true), true},
		{"dispose", delegate, dispose(false), true},
		{"dispose by force", delegate, dispose(true), true},
		{"sweep", named, func(r *wtRepo, _ string) error {
			_, err := r.s.worktreeSweep(ctx, 0)
			return err
		}, false},
		{"close", delegate, func(r *wtRepo, _ string) error {
			r.s.disposeDelegateLanesAtClose(ctx)
			return nil
		}, false},
		{"sweep", foreign, func(r *wtRepo, _ string) error {
			r.s.runLaneResidueSweep(ctx)
			return nil
		}, false},
		// A delegate whose start failed can be taken back long after its lane was cut.
		{"rollback", delegate, func(r *wtRepo, id string) error {
			project := r.s.worktreeStateSnapshot().project
			root, err := r.s.worktreeRecordsRootForProject(r.s.currentStateDir(), project)
			r.s.rollbackFreshDelegateWorktree(id, id, filepath.Join(root, project.ID, id), project)
			return err
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			r.ignoreEverywhere(t, ".worktrees/")
			name, lane := tc.seed(t, r)
			nested := r.addUnmanagedWorktreeAt(t, filepath.Join(lane, ".worktrees", "inner"), "inner")
			r.writeUntracked(t, nested)

			if err := tc.op(r, name); (err != nil) != tc.refuses {
				t.Errorf("%s = %v, want refused %v", tc.name, err, tc.refuses)
			}
			if _, err := os.Lstat(filepath.Join(nested, "untracked")); err != nil {
				t.Errorf("the nested worktree's uncommitted work: %v", err)
			}
			for _, path := range []string{lane, nested} {
				if r.porcelainEntry(t, path).Prunable {
					t.Errorf("git no longer finds %s", path)
				}
			}
			if _, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), name); err != nil {
				t.Errorf("the lane's record: %v", err)
			}
			if !r.branchExists(t, name) {
				t.Error("the lane's branch is gone")
			}

			// Once the nested worktree is gone the lane is ordinary again. One
			// deleted by hand, which git still lists, holds nothing.
			if err := os.RemoveAll(nested); err != nil {
				t.Fatalf("remove the nested worktree: %v", err)
			}
			if err := tc.op(r, name); err != nil {
				t.Fatalf("%s after the nested worktree went: %v", tc.name, err)
			}
			if _, err := os.Lstat(lane); !os.IsNotExist(err) {
				t.Errorf("the lane is still at %s (lstat err %v)", lane, err)
			}
		})
	}
}

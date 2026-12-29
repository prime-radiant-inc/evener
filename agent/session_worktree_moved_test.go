package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
)

// checkouts are the git checkout arguments that leave a lane on its own branch,
// on none, and on another one.
var checkouts = map[string][]string{
	"own branch":     nil,
	"detached HEAD":  {"--detach"},
	"another branch": {"-b", "another"},
}

// laneMovedWithState is a lane in a state directory that moved, after git
// worktree repair told git where the lane is now.
func laneMovedWithState(t *testing.T, checkout []string) (r *wtRepo, name, lane string) {
	t.Helper()
	o := laneInMovedState(t)
	rel, err := filepath.Rel(filepath.Dir(filepath.Dir(o.lane)), o.lane)
	if err != nil {
		t.Fatalf("Rel: %v", err)
	}
	lane = filepath.Join(filepath.Dir(filepath.Dir(o.r.stateDir)), "worktrees", rel)
	wtGit(t, o.r.mainRoot, "worktree", "repair", lane)
	wtGit(t, lane, append([]string{"checkout"}, checkout...)...)
	o.r.porcelainEntry(t, lane)
	return o.r, o.name, lane
}

// REAL git: a lane that moved along with the directory lanes are created in is
// still its record's.
func TestALaneThatMovedWithItsDirectoryIsStillManaged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, op := range map[string]func(t *testing.T, r *wtRepo, name, lane string){
		"list": func(t *testing.T, r *wtRepo, name, lane string) {
			res, err := r.s.worktreeList(ctx)
			if err != nil || len(res.Entries) != 1 || res.Entries[0].Name != name || res.Entries[0].Path != lane {
				t.Errorf("list = %+v, %v, want %s at %s", res, err, name, lane)
			}
		},
		"remove": func(t *testing.T, r *wtRepo, name, lane string) {
			if _, err := r.s.worktreeRemove(ctx, name, false, false, true); err == nil {
				t.Error("remove took uncommitted work without force_dirty")
			}
			if _, err := r.s.worktreeRemove(ctx, name, false, true, true); err != nil {
				t.Fatalf("remove: %v", err)
			}
			if _, err := os.Lstat(lane); !os.IsNotExist(err) {
				t.Errorf("remove left %s: %v", lane, err)
			}
		},
		"sweep": func(t *testing.T, r *wtRepo, name, lane string) {
			if err := os.Remove(filepath.Join(lane, "untracked")); err != nil {
				t.Fatalf("remove: %v", err)
			}
			if _, err := r.s.worktreeSweep(ctx, 0); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			if _, err := os.Lstat(lane); !os.IsNotExist(err) {
				t.Errorf("sweep left %s: %v", lane, err)
			}
			if r.branchExists(t, name) {
				t.Error("sweep left the branch")
			}
		},
		"switch, then close": func(t *testing.T, r *wtRepo, name, lane string) {
			if _, err := r.s.worktreeSwitchByName(ctx, name); err != nil {
				t.Fatalf("switch: %v", err)
			}
			if _, locked, _ := r.laneLocked(t, lane); !locked {
				t.Error("the lane is not locked while the session is in it")
			}
			r.s.Close()
			if _, locked, reason := r.laneLocked(t, lane); locked {
				t.Errorf("the lane is still locked after close: %s", reason)
			}
		},
		"launch": func(t *testing.T, r *wtRepo, _, lane string) {
			r.launchIn(t, lane)
			if _, locked, _ := r.laneLocked(t, lane); !locked {
				t.Error("the lane is not locked while a session launched in it is open")
			}
		},
	} {
		for checkedOut, checkout := range checkouts {
			t.Run(name+", "+checkedOut, func(t *testing.T) {
				t.Parallel()
				r, name, lane := laneMovedWithState(t, checkout)
				op(t, r, name, lane)
			})
		}
	}
}

// REAL git: a lane somebody moved out of the directory lanes are created in is
// theirs to deal with. Nothing reports it as gone.
func TestALaneMovedElsewhereIsKept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	named := func(t *testing.T, r *wtRepo) (string, string) { return "work", r.createAndLeave(t, "work") }
	delegate := func(t *testing.T, r *wtRepo) (string, string) {
		id, lane, _ := r.seedStableIsolationLane(t)
		wtGit(t, r.mainRoot, "worktree", "unlock", lane)
		return id, lane
	}
	for name, tc := range map[string]struct {
		seed func(*testing.T, *wtRepo) (name, path string)
		op   func(r *wtRepo, name string) error
	}{
		"remove": {named, func(r *wtRepo, name string) error {
			_, err := r.s.worktreeRemove(ctx, name, true, true, true)
			return err
		}},
		"switch": {named, func(r *wtRepo, name string) error {
			_, err := r.s.worktreeSwitchByName(ctx, name)
			return err
		}},
		"dispose": {delegate, func(r *wtRepo, id string) error {
			_, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{Force: true, ForceDirty: true})
			return err
		}},
		"sweep": {named, func(r *wtRepo, _ string) error {
			res, err := r.s.worktreeSweep(ctx, 0)
			if err == nil && len(res.Skipped) == 1 {
				err = errors.New(res.Skipped[0].Reason)
			}
			return err
		}},
	} {
		for checkedOut, checkout := range checkouts {
			t.Run(name+", "+checkedOut, func(t *testing.T) {
				t.Parallel()
				r := newWorktreeRepo(t)
				name, lane := tc.seed(t, r)
				wtGit(t, lane, append([]string{"checkout"}, checkout...)...)
				r.writeUntracked(t, lane)
				r.ageBeyondGrace(t, name)
				elsewhere := filepath.Join(filepath.Dir(r.stateDir), filepath.Base(r.stateDir)+"-elsewhere")
				wtGit(t, r.mainRoot, "worktree", "move", lane, elsewhere)
				t.Cleanup(func() { _ = os.RemoveAll(elsewhere) })

				if err := tc.op(r, name); err == nil {
					t.Error("no error, though the worktree is still on disk")
				}
				r.porcelainEntry(t, elsewhere)
				if _, err := os.Lstat(filepath.Join(elsewhere, "untracked")); err != nil {
					t.Errorf("uncommitted work: %v", err)
				}
				if sc, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), name); err != nil || sc.WorktreeRemoved {
					t.Errorf("record = %+v, %v, want it as it was", sc, err)
				}
				if !r.branchExists(t, name) {
					t.Error("the branch is gone")
				}
			})
		}
	}
}

// REAL git: a worktree somebody added is not a lane that moved because its
// directory has the lane's name. The record of a deleted lane can still go.
func TestAWorktreeNamedLikeADeletedLaneIsNotThatLane(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	lane := r.createAndLeave(t, "work")
	elsewhere, err := filepath.EvalSymlinks(packageFixtureTempDir(t, "worktree-elsewhere-*"))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	elsewhere = filepath.Join(elsewhere, "work")
	wtGit(t, r.mainRoot, "worktree", "add", "-b", "another", elsewhere)
	if err := os.RemoveAll(lane); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	wtGit(t, r.mainRoot, "worktree", "prune")

	if _, err := r.s.worktreeRemove(context.Background(), "work", false, false, true); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if r.branchExists(t, "work") {
		t.Error("the deleted lane's branch is still there")
	}
	r.porcelainEntry(t, elsewhere)
}

// REAL git: a lane's record names the main checkout it was made from. After that
// moved, and git worktree repair told git, the lane itself leads to the new place,
// so its delegate can still run in it and close gives it back.
func TestADelegateLaneIsLockedAfterTheMainCheckoutMoved(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	id, lane, _ := r.seedStableIsolationLane(t)
	r.writeUntracked(t, lane)
	wtGit(t, r.mainRoot, "worktree", "unlock", lane)
	moved := filepath.Join(packageFixtureTempDir(t, "worktree-moved-*"), "checkout")
	mustRename(t, r.mainRoot, moved)
	r.mainRoot = moved
	wtGit(t, moved, "worktree", "repair")
	local := r.s.currentEnv().(*execenv.LocalExecutionEnvironment).WithWorkingDirectory(moved)
	if err := r.s.swapEnvAndRefresh(local, func() {}); err != nil {
		t.Fatalf("swap env: %v", err)
	}

	if err := r.s.reviveRevalidateDelegateLane(local, isolationLane{delegateID: id, path: lane, markerSessionID: r.s.id}); err != nil {
		t.Fatalf("revive: %v", err)
	}
	if entry := r.porcelainEntry(t, lane); entry.LockReason != worktree.FormatDelegateMarker(id, r.s.id) {
		t.Errorf("entry = %+v, want the delegate's lock", entry)
	}
	r.s.disposeDelegateLanesAtClose(context.Background())
	if registered, locked, reason := r.laneLocked(t, lane); !registered || locked {
		t.Errorf("after close registered=%t locked=%t (%s), want the lane kept and unlocked", registered, locked, reason)
	}
}

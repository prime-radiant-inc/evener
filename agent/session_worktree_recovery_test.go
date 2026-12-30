package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
)

// outOfReach is a lane that still exists while nothing is at its path.
type outOfReach struct {
	r          *wtRepo
	name, lane string
	restore    func()
}

// useWorktreeDirOnAnotherDisk gives r an absolute worktree_dir on a stand-in for
// a mounted disk, and returns the functions that unmount it and mount it again.
func (r *wtRepo) useWorktreeDirOnAnotherDisk(t *testing.T) (unmount, mount func()) {
	t.Helper()
	disk, err := filepath.EvalSymlinks(packageFixtureTempDir(t, "worktree-disk-*"))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	dir, away := filepath.Join(disk, "mounted", "worktrees"), filepath.Join(disk, "unmounted")
	r.s.cfg.WorktreeDir = dir
	return func() { mustRename(t, dir, away) }, func() { mustRename(t, away, dir) }
}

func namedRecoveryLane(t *testing.T, r *wtRepo) (string, string) {
	t.Helper()
	return "work", r.createAndLeave(t, "work")
}

func unmountedLane(seed func(*testing.T, *wtRepo) (string, string)) func(*testing.T) outOfReach {
	return func(t *testing.T) outOfReach {
		r := newWorktreeRepo(t)
		unmount, mount := r.useWorktreeDirOnAnotherDisk(t)
		name, lane := seed(t, r)
		r.writeUntracked(t, lane)
		unmount()
		return outOfReach{r, name, lane, mount}
	}
}

// laneInMovedState has a record that names the lane in the state directory's
// former place.
func laneInMovedState(t *testing.T) outOfReach {
	r := newWorktreeRepo(t)
	stateRoot, projectID := r.useStandardStateLayout(t)
	lane := r.createAndLeave(t, "work")
	r.writeUntracked(t, lane)
	movedRoot := filepath.Join(filepath.Dir(stateRoot), "moved", "evener")
	use := func(root string) {
		r.stateDir = filepath.Join(root, "projects", projectID)
		r.s.stateDir, r.s.cfg.StateDir, r.s.delegateController.stateDir = r.stateDir, r.stateDir, r.stateDir
	}
	mustRename(t, stateRoot, movedRoot)
	use(movedRoot)
	return outOfReach{r, "work", lane, func() {
		mustRename(t, movedRoot, stateRoot)
		use(stateRoot)
	}}
}

// REAL git: a lane on a disk that is not mounted, or in a state directory that
// moved, still has its uncommitted work. Taking it for deleted would drop git's
// entry for it, and with that its index and HEAD.
func TestALaneOutOfReachIsNotDeleted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	remove := func(t *testing.T, o outOfReach) {
		if _, err := o.r.s.worktreeRemove(ctx, o.name, true, false, true); err == nil {
			t.Error("remove took the lane without force_dirty")
		}
	}
	prune := func(t *testing.T, o outOfReach) {
		res, err := o.r.s.worktreeSweep(ctx, 0)
		if err != nil {
			t.Fatalf("prune: %v", err)
		}
		if len(res.Removed) != 0 || !slices.ContainsFunc(res.Skipped, func(e WorktreeSweepEntry) bool { return e.Name == o.name }) {
			t.Errorf("prune removed %+v and skipped %+v, want %s skipped", res.Removed, res.Skipped, o.name)
		}
		if res.RegistryPruned || res.RegistrySkipReason == "" {
			t.Errorf("prune ran its registry step (reason %q)", res.RegistrySkipReason)
		}
	}
	dispose := func(keepBranch bool) func(*testing.T, outOfReach) {
		return func(t *testing.T, o outOfReach) {
			if _, err := o.r.s.worktreeDispose(ctx, o.name, worktree.DisposeOptions{Force: true, KeepBranch: keepBranch}); err == nil {
				t.Error("dispose took the lane without force_dirty")
			}
			if o.r.stableDisposalClosurePresent(t, o.name) {
				t.Error("the delegate can no longer be resumed")
			}
		}
	}
	for name, tc := range map[string]struct {
		seed func(*testing.T) outOfReach
		op   func(*testing.T, outOfReach)
	}{
		"remove, unmounted":              {unmountedLane(namedRecoveryLane), remove},
		"remove, moved":                  {laneInMovedState, remove},
		"prune, unmounted":               {unmountedLane(namedRecoveryLane), prune},
		"prune, moved":                   {laneInMovedState, prune},
		"dispose, unmounted":             {unmountedLane(seedDelegateLane), dispose(false)},
		"dispose keep_branch, unmounted": {unmountedLane(seedDelegateLane), dispose(true)},
		"sweep, unmounted": {unmountedLane(seedAgedForeignLane), func(_ *testing.T, o outOfReach) {
			o.r.s.runLaneResidueSweep(ctx)
		}},
		// Someone ran git's own prune while the disk was away.
		"sweep, unregistered": {unmountedLane(seedAgedForeignLane), func(t *testing.T, o outOfReach) {
			entry := filepath.Join(o.r.mainRoot, ".git", "worktrees", o.name)
			aside := filepath.Join(o.r.mainRoot, "aside")
			mustRename(t, entry, aside)
			o.r.s.runLaneResidueSweep(ctx)
			mustRename(t, aside, entry)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := tc.seed(t)
			tc.op(t, o)
			o.restore()

			if status := wtGit(t, o.lane, "status", "--porcelain"); status != "?? untracked\n" {
				t.Errorf("status of the lane = %q, want only its untracked file", status)
			}
			if o.r.porcelainEntry(t, o.lane).Prunable {
				t.Error("git no longer finds the lane")
			}
			if _, err := worktree.ReadSidecar(o.r.metaDir(t, o.r.canonicalMain(t)), o.name); err != nil {
				t.Errorf("the lane's record: %v", err)
			}
			if !o.r.branchExists(t, o.name) {
				t.Error("the lane's branch is gone")
			}
		})
	}
}

// REAL git: force_dirty is consent to lose the uncommitted work of a lane nobody
// can look into, for one that is not coming back.
func TestForceDirtyTakesALaneOutOfReach(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, tc := range map[string]struct {
		seed func(*testing.T, *wtRepo) (string, string)
		op   func(o outOfReach) error
	}{
		"remove": {
			namedRecoveryLane,
			func(o outOfReach) error {
				_, err := o.r.s.worktreeRemove(ctx, o.name, false, true, true)
				return err
			},
		},
		"dispose": {
			seedDelegateLane,
			func(o outOfReach) error {
				_, err := o.r.s.worktreeDispose(ctx, o.name, worktree.DisposeOptions{ForceDirty: true})
				return err
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := unmountedLane(tc.seed)(t)
			if err := tc.op(o); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if o.r.branchExists(t, o.name) {
				t.Error("the branch is still there")
			}
			if _, err := worktree.ReadSidecar(o.r.metaDir(t, o.r.canonicalMain(t)), o.name); !os.IsNotExist(err) {
				t.Errorf("record read err = %v, want none", err)
			}
		})
	}
}

// REAL git: a create would put the missing directory back, on the disk under
// the mount point, and every lane that belongs there would look deleted.
func TestCreateDoesNotReplaceAWorktreeDirThatIsOutOfReach(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newWorktreeRepo(t)
	unmount, mount := r.useWorktreeDirOnAnotherDisk(t)
	r.createAndLeave(t, "work")
	unmount()
	if _, err := r.s.worktreeCreate(ctx, "next", ""); err == nil {
		t.Fatal("create went ahead without the directory of the recorded worktrees")
	}
	if r.branchExists(t, "next") {
		t.Error("the refused create left its branch")
	}
	mount()
	r.createAndLeave(t, "next")
}

// REAL git: git clean in the main checkout deletes a worktree_dir inside it with
// every lane. No disk is missing then, so the lanes are deleted ones.
func TestLanesDeletedWithTheirDirectoryInTheCheckoutCanGo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newWorktreeRepo(t)
	r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
	r.createAndLeave(t, "removed")
	r.createAndLeave(t, "pruned")
	r.ageBeyondGrace(t, "pruned")
	disposed, _, _ := r.seedStableIsolationLane(t)
	wtGit(t, r.mainRoot, "clean", "-ffdx")
	if worktree.DirectoryExists(filepath.Join(r.mainRoot, ".evener")) {
		t.Fatal("git clean left the directory of the worktrees")
	}

	if _, err := r.s.worktreeRemove(ctx, "removed", false, false, true); err != nil {
		t.Errorf("remove: %v", err)
	}
	if _, err := r.s.worktreeDispose(ctx, disposed, worktree.DisposeOptions{}); err != nil {
		t.Errorf("dispose: %v", err)
	}
	// The first run drops git's entry, the next what is left without one.
	for range 2 {
		if res, err := r.s.worktreeSweep(ctx, 0); err != nil || !res.RegistryPruned {
			t.Errorf("prune = %+v, %v, want its registry step done", res, err)
		}
	}
	for _, name := range []string{"removed", "pruned", disposed} {
		if r.branchExists(t, name) {
			t.Errorf("the branch %s is still there", name)
		}
		if _, err := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), name); !os.IsNotExist(err) {
			t.Errorf("record of %s: read err = %v, want none", name, err)
		}
	}
	if list := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain"); len(worktree.ParsePorcelain(list)) != 1 {
		t.Errorf("git still lists\n%s", list)
	}
}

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
	for name, tc := range map[string]struct {
		seed func(*testing.T, *wtRepo) (name, path string)
		op   func(r *wtRepo, name string) error
	}{
		"remove": {namedRecoveryLane, func(r *wtRepo, name string) error {
			_, err := r.s.worktreeRemove(ctx, name, true, true, true)
			return err
		}},
		"switch": {namedRecoveryLane, func(r *wtRepo, name string) error {
			_, err := r.s.worktreeSwitchByName(ctx, name)
			return err
		}},
		"dispose": {seedUnlockedDelegateLane, func(r *wtRepo, id string) error {
			_, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{Force: true, ForceDirty: true})
			return err
		}},
		"sweep": {namedRecoveryLane, func(r *wtRepo, _ string) error {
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

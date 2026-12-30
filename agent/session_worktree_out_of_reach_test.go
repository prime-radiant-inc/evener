package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
)

// outOfReach is a lane that still exists while nothing is at its path.
type outOfReach struct {
	r          *wtRepo
	name, lane string
	restore    func()
}

func mustRename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Rename(from, to); err != nil {
		t.Fatalf("rename: %v", err)
	}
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
	named := func(t *testing.T, r *wtRepo) (string, string) { return "work", r.createAndLeave(t, "work") }
	delegate := func(t *testing.T, r *wtRepo) (string, string) {
		id, lane, _ := r.seedStableIsolationLane(t)
		return id, lane
	}
	foreign := func(t *testing.T, r *wtRepo) (string, string) {
		id, lane, _ := r.seedForeignUnlockedLane(t)
		r.ageBeyondGrace(t, id)
		return id, lane
	}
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
		"remove, unmounted":              {unmountedLane(named), remove},
		"remove, moved":                  {laneInMovedState, remove},
		"prune, unmounted":               {unmountedLane(named), prune},
		"prune, moved":                   {laneInMovedState, prune},
		"dispose, unmounted":             {unmountedLane(delegate), dispose(false)},
		"dispose keep_branch, unmounted": {unmountedLane(delegate), dispose(true)},
		"sweep, unmounted": {unmountedLane(foreign), func(_ *testing.T, o outOfReach) {
			o.r.s.runLaneResidueSweep(ctx)
		}},
		// Someone ran git's own prune while the disk was away.
		"sweep, unregistered": {unmountedLane(foreign), func(t *testing.T, o outOfReach) {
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
			func(t *testing.T, r *wtRepo) (string, string) { return "work", r.createAndLeave(t, "work") },
			func(o outOfReach) error {
				_, err := o.r.s.worktreeRemove(ctx, o.name, false, true, true)
				return err
			},
		},
		"dispose": {
			func(t *testing.T, r *wtRepo) (string, string) {
				id, lane, _ := r.seedStableIsolationLane(t)
				return id, lane
			},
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

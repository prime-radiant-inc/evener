package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
)

// listedLane returns list's managed entry for name.
func (r *wtRepo) listedLane(t *testing.T, name string) (WorktreeListEntry, bool) {
	t.Helper()
	res, err := r.s.worktreeList(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	i := slices.IndexFunc(res.Entries, func(e WorktreeListEntry) bool { return e.Name == name })
	if i < 0 {
		return WorktreeListEntry{}, false
	}
	return res.Entries[i], true
}

// assertLaneManageable drives every operation that has to recognize the lane
// named name, rooted at path, as evener's: list, switch by name and by path,
// resume, and remove.
func (r *wtRepo) assertLaneManageable(t *testing.T, name, path string) {
	t.Helper()
	ctx := context.Background()
	if entry, ok := r.listedLane(t, name); !ok || entry.Path != path {
		t.Fatalf("list entry for %s = %+v (found %v), want path %s", name, entry, ok, path)
	}
	if res, err := r.s.worktreeSwitchByName(ctx, name); err != nil || res.Path != path {
		t.Fatalf("switch by name = %+v, %v, want path %s", res, err, path)
	}
	if !r.porcelainEntry(t, path).Locked {
		t.Fatalf("switch by name left %s unlocked", path)
	}
	if _, err := r.s.worktreeExit(ctx); err != nil {
		t.Fatalf("exit: %v", err)
	}
	if _, err := r.s.worktreeSwitchByPath(ctx, path); err != nil {
		t.Fatalf("switch by path: %v", err)
	}
	if !r.porcelainEntry(t, path).Locked {
		t.Fatalf("switch by path left %s unlocked", path)
	}
	if _, err := r.s.worktreeExit(ctx); err != nil {
		t.Fatalf("exit: %v", err)
	}
	restored := r.restoreWorktreeSession(t, schema.SessionMeta{
		ID: r.s.id, WorktreePath: path, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot,
	}, r.mainRoot)
	if got := restored.currentEnv().WorkingDirectory(); got != path {
		t.Fatalf("resumed in %s, want %s", got, path)
	}
	if _, err := restored.worktreeExit(ctx); err != nil {
		t.Fatalf("exit resumed session: %v", err)
	}
	if _, err := r.s.worktreeRemove(ctx, name, false, false, true); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("remove left %s behind (stat err %v)", path, err)
	}
}

// createAndLeave creates a lane and returns to the main checkout.
func (r *wtRepo) createAndLeave(t *testing.T, name string) string {
	t.Helper()
	res, err := r.s.worktreeCreate(context.Background(), name, "")
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	if _, err := r.s.worktreeExit(context.Background()); err != nil {
		t.Fatalf("exit %s: %v", name, err)
	}
	return res.Path
}

func seedDelegateLane(t *testing.T, r *wtRepo) (string, string) {
	t.Helper()
	id, lane, _ := r.seedStableIsolationLane(t)
	return id, lane
}

func seedUnlockedDelegateLane(t *testing.T, r *wtRepo) (string, string) {
	t.Helper()
	id, lane := seedDelegateLane(t, r)
	r.unlockLane(t, lane)
	return id, lane
}

func seedAgedForeignLane(t *testing.T, r *wtRepo) (string, string) {
	t.Helper()
	id, lane, _ := r.seedForeignUnlockedLane(t)
	r.ageBeyondGrace(t, id)
	return id, lane
}

// useStandardStateLayout moves the fixture session's state dir to the installed
// layout, <home>/evener/projects/<id>, and returns the state root.
func (r *wtRepo) useStandardStateLayout(t *testing.T) (stateRoot, projectID string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(packageFixtureTempDir(t, "worktree-home-*"))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	stateRoot = filepath.Join(home, "evener")
	projectID = resolvedProjectID(t, r.s.currentEnv(), r.mainRoot)
	r.stateDir = filepath.Join(stateRoot, "projects", projectID)
	if err := os.MkdirAll(r.stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}
	r.s.stateDir, r.s.cfg.StateDir, r.s.delegateController.stateDir = r.stateDir, r.stateDir, r.stateDir
	return stateRoot, projectID
}

func (r *wtRepo) addUnmanagedWorktreeAt(t *testing.T, path, branch string) string {
	t.Helper()
	wtGit(t, r.mainRoot, "worktree", "add", "-b", branch, "--", path, r.head)
	return path
}

func (r *wtRepo) writeUntracked(t *testing.T, lane string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(lane, "untracked"), nil, 0o644); err != nil {
		t.Fatalf("write untracked: %v", err)
	}
}

func removeLaneGitFile(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(filepath.Join(path, ".git")); err != nil {
		t.Fatalf("remove .git: %v", err)
	}
}

// launchIn starts another session over the same state directory, rooted at dir.
func (r *wtRepo) launchIn(t *testing.T, dir string) *wtRepo {
	t.Helper()
	cfg := worktreeTestSessionConfig()
	cfg.StateDir = r.stateDir
	s := newSession(t, withDir(dir), withConfig(cfg))
	return &wtRepo{s: s, mainRoot: r.mainRoot, stateDir: r.stateDir, head: r.head}
}

// removeAndAddByHand takes the lane name away, keeping its branch, and puts a
// worktree of that branch back in the same place with git alone.
func (r *wtRepo) removeAndAddByHand(t *testing.T, name, lane string) (dead worktree.Sidecar) {
	t.Helper()
	if _, err := r.s.worktreeRemove(context.Background(), name, false, false, false); err != nil {
		t.Fatalf("remove: %v", err)
	}
	wtGit(t, r.mainRoot, "worktree", "add", lane, name)
	dead, err := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), name)
	if err != nil || !dead.WorktreeRemoved {
		t.Fatalf("record after remove = %+v (err %v), want it marked removed", dead, err)
	}
	return dead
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

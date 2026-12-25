package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// REAL git: a record names the worktree path git actually registered.
func TestCreateRecordsTheWorktreePath(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.s.worktreeCreate(context.Background(), "recorded", "")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	sc, err := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), "recorded")
	if err != nil {
		t.Fatalf("ReadSidecar: %v", err)
	}
	if sc.Path != res.Path {
		t.Fatalf("record path = %q, want %q", sc.Path, res.Path)
	}
}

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

func (r *wtRepo) assertPrunes(t *testing.T, name, path string) {
	t.Helper()
	res, err := r.s.worktreePrune(context.Background(), 0)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if !slices.ContainsFunc(res.Removed, func(e WorktreePruneEntry) bool { return e.Name == name }) {
		t.Fatalf("prune removed %+v, skipped %+v, want %s removed", res.Removed, res.Skipped, name)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("prune left %s behind (stat err %v)", path, err)
	}
}

// REAL git: a lane is evener's because its record names the path git lists,
// wherever that is.
func TestWorktreesAreRecognizedByRecordPath(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	metaDir := r.metaDir(t, r.canonicalMain(t))
	elsewhere, err := filepath.EvalSymlinks(packageFixtureTempDir(t, "worktree-elsewhere-*"))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	move := func(name string) string {
		from := r.createAndLeave(t, name)
		to := filepath.Join(elsewhere, name)
		wtGit(t, r.mainRoot, "worktree", "move", from, to)
		if err := worktree.UpdateSidecar(metaDir, name, func(sc *worktree.Sidecar) { sc.Path = to }); err != nil {
			t.Fatalf("UpdateSidecar: %v", err)
		}
		return to
	}

	r.assertLaneManageable(t, "moved", move("moved"))
	r.assertPrunes(t, "pruned", move("pruned"))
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

func TestDefaultLocationIsUnderTheStateRoot(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	stateRoot, projectID := r.useStandardStateLayout(t)
	want := filepath.Join(stateRoot, "worktrees", projectID)

	path := r.createAndLeave(t, "fresh")
	if path != filepath.Join(want, "fresh") {
		t.Fatalf("created at %s, want under %s", path, want)
	}
	if _, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), "fresh"); err != nil {
		t.Fatalf("record not kept in session state: %v", err)
	}
	r.assertLaneManageable(t, "fresh", path)
	r.assertPrunes(t, "stale", r.createAndLeave(t, "stale"))

	id, lane, _ := r.seedStableIsolationLane(t)
	if lane != filepath.Join(want, id) {
		t.Fatalf("delegate lane at %s, want under %s", lane, want)
	}
	if _, err := r.s.worktreeDispose(context.Background(), id, disposeOptions{}); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	if _, err := os.Stat(lane); !os.IsNotExist(err) {
		t.Fatalf("dispose left %s behind (stat err %v)", lane, err)
	}
	if _, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), id); !os.IsNotExist(err) {
		t.Fatalf("dispose left the record: %v", err)
	}
}

// A record with no path names the worktree beside the records.
func TestRecordWithoutPathIsBesideTheRecords(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.useStandardStateLayout(t)

	path := r.addManagedWorktreeFixture(t, "older")
	r.assertLaneManageable(t, "older", path)
	r.assertPrunes(t, "older-stale", r.addManagedWorktreeFixture(t, "older-stale"))
}

// Transcript search reads a lane whose path records a project as that
// project's, so a deleted lane is not labeled with its own name.
func TestProjectNameOfADeletedLaneUnderAProjectID(t *testing.T) {
	stateRoot := filepath.Join(pinStateHome(t), "evener")
	projectID := identifier.ProjectFromCanonicalPath(filepath.Join(stateRoot, "checkout")).ID
	bucket := filepath.Join(stateRoot, "projects", projectID)
	sibling := schema.SessionMeta{ID: identifier.MustNewSessionID()}
	sibling.EnvInfo.GitOriginURL = "git@github.com:acme/widgets.git"
	if err := schema.SaveSessionMeta(bucket, sibling); err != nil {
		t.Fatalf("save sibling meta: %v", err)
	}
	custom := packageFixtureTempDir(t, "worktree-dir-*")
	linked := filepath.Join(custom, "link")
	if err := os.Symlink(custom, linked); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	for name, tc := range map[string]struct{ setting, dir string }{
		"state root":                          {"", filepath.Join(stateRoot, "worktrees")},
		"absolute worktree_dir":               {custom, custom},
		"worktree_dir through a link":         {linked, custom},
		"worktree_dir in another repo's tree": {filepath.Join(custom, "other", ".worktrees"), filepath.Join(custom, "other", ".worktrees")},
	} {
		var deleted schema.SessionMeta
		deleted.Config.WorktreeDir = tc.setting
		deleted.EnvInfo.WorkingDir = filepath.Join(tc.dir, projectID, "gone", "lane")
		if got := projectName(deleted, bucket); got != "widgets" {
			t.Errorf("%s: projectName = %q, want widgets", name, got)
		}

		// Another project's lane is not this bucket's to name.
		deleted.EnvInfo.WorkingDir = filepath.Join(tc.dir, identifier.ProjectFromCanonicalPath(custom).ID, "gone-lane")
		if got := projectName(deleted, bucket); got != "" {
			t.Errorf("%s: projectName of another project's lane = %q, want none", name, got)
		}
	}
}

// A relative worktree_dir matches no built-in worktree layout; the session's
// saved setting is what says a deleted lane under it belonged to the checkout.
func TestProjectNameOfADeletedLaneUnderTheSessionsWorktreeDir(t *testing.T) {
	t.Parallel()
	checkout := filepath.Join(packageFixtureTempDir(t, "worktree-gone-*"), "widgets")
	var deleted schema.SessionMeta
	deleted.Config.WorktreeDir = "trees/evener"
	deleted.EnvInfo.WorkingDir = filepath.Join(checkout, "trees", "evener", "gone-lane")

	if got := projectName(deleted); got != "widgets" {
		t.Fatalf("projectName = %q, want widgets", got)
	}
}

func TestWorktreeDirAbsolute(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	projectID := resolvedProjectID(t, r.s.currentEnv(), r.mainRoot)
	first, err := filepath.EvalSymlinks(packageFixtureTempDir(t, "worktree-dir-*"))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	r.s.cfg.WorktreeDir = first
	path := r.createAndLeave(t, "custom")
	if want := filepath.Join(first, projectID, "custom"); path != want {
		t.Fatalf("created at %s, want %s", path, want)
	}
	id, lane, _ := r.seedStableIsolationLane(t)
	if want := filepath.Join(first, projectID, id); lane != want {
		t.Fatalf("delegate lane at %s, want %s", lane, want)
	}

	// A changed setting leaves earlier worktrees manageable.
	r.s.cfg.WorktreeDir = filepath.Join(first, "later")
	r.assertLaneManageable(t, "custom", path)
	if _, err := r.s.worktreeDispose(context.Background(), id, disposeOptions{}); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	if _, err := os.Stat(lane); !os.IsNotExist(err) {
		t.Fatalf("dispose left %s behind (stat err %v)", lane, err)
	}
}

// REAL git: the claim is what git status reports on each side.
func TestWorktreeDirRelativeKeepsTheMainCheckoutClean(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
	path := r.createAndLeave(t, "inside")
	if want := filepath.Join(r.canonicalMain(t), ".evener", "worktrees", "inside"); path != want {
		t.Fatalf("created at %s, want %s", path, want)
	}
	if out := wtGit(t, r.mainRoot, "status", "--porcelain", "--untracked-files=all"); out != "" {
		t.Fatalf("main checkout is not clean: %q", out)
	}
	if err := os.WriteFile(filepath.Join(path, "new-file"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if out := wtGit(t, path, "status", "--porcelain"); out == "" {
		t.Fatal("the worktree does not report its own new file")
	}
	if err := os.Remove(filepath.Join(path, "new-file")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	r.assertLaneManageable(t, "inside", path)
}

// A directory that already holds files is the user's: evener hides nothing in it.
func TestWorktreeDirRelativeLeavesAPopulatedDirectoryAlone(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	dir := filepath.Join(r.mainRoot, "docs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "guide"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	r.s.cfg.WorktreeDir = "docs"
	r.createAndLeave(t, "beside-docs")
	if _, err := os.Stat(filepath.Join(dir, ".gitignore")); !os.IsNotExist(err) {
		t.Fatalf("a .gitignore appeared in a populated directory (stat err %v)", err)
	}
}

// REAL git: git clean -x takes the .gitignore and leaves the worktrees, which
// would then show in the main checkout.
func TestWorktreeDirRelativeRestoresItsGitignore(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.s.cfg.WorktreeDir = ".worktrees"
	r.createAndLeave(t, "flat")
	r.createAndLeave(t, "nested/lane")
	wtGit(t, r.mainRoot, "clean", "-fdx")
	if _, err := os.Stat(filepath.Join(r.mainRoot, ".worktrees", ".gitignore")); !os.IsNotExist(err) {
		t.Fatalf("git clean kept the .gitignore (stat err %v)", err)
	}

	r.createAndLeave(t, "next")
	if out := wtGit(t, r.mainRoot, "status", "--porcelain", "--untracked-files=all"); out != "" {
		t.Fatalf("main checkout is not clean: %q", out)
	}
}

// A symlink inside the checkout would send the .gitignore and the lane wherever
// it points.
func TestWorktreeDirRelativeRefusesASymlinkedComponent(t *testing.T) {
	t.Parallel()
	for _, setting := range []string{"linked", filepath.Join("linked", "worktrees")} {
		r := newWorktreeRepo(t)
		elsewhere := packageFixtureTempDir(t, "worktree-symlinked-*")
		if err := os.Symlink(elsewhere, filepath.Join(r.mainRoot, "linked")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		r.s.cfg.WorktreeDir = setting
		if res, err := r.s.worktreeCreate(context.Background(), "through", ""); err == nil {
			t.Errorf("worktree_dir %q: created %s through a symlink", setting, res.Path)
		}
		if held, err := os.ReadDir(elsewhere); err != nil || len(held) != 0 {
			t.Errorf("worktree_dir %q: the symlink's target was written: %v (err %v)", setting, held, err)
		}
	}
}

// The home directory can be the project. A state directory linked from inside it
// is the user's arrangement, and no worktree_dir to refuse.
func TestDefaultLocationMayBeLinkedFromTheCheckout(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	if err := os.Symlink(realTempDirForTest(t), filepath.Join(r.mainRoot, "linked")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	stateDir := filepath.Join(r.canonicalMain(t), "linked", "evener", "projects", "home")
	r.s.stateDir, r.stateDir = stateDir, stateDir
	r.assertLaneManageable(t, "default", canonicalOrClean(r.createAndLeave(t, "default")))
	r.assertLaneManageable(t, "older", canonicalOrClean(r.addManagedWorktreeFixture(t, "older")))
}

// An absolute worktree_dir can name a directory inside the main checkout too,
// spelled as git spells it or through a link to the checkout or into it.
func TestWorktreeDirAbsoluteInsideTheCheckout(t *testing.T) {
	t.Parallel()
	for name, linkTo := range map[string]string{"as git spells it": "", "through the checkout": ".", "through a directory in it": "sub"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			checkout := r.canonicalMain(t)
			if err := os.Mkdir(filepath.Join(checkout, "sub"), 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			dir := checkout
			if linkTo != "" {
				dir = filepath.Join(packageFixtureTempDir(t, "worktree-checkout-link-*"), "link")
				if err := os.Symlink(filepath.Join(checkout, linkTo), dir); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			}
			r.s.cfg.WorktreeDir = filepath.Join(dir, ".evener", "worktrees")
			path := r.createAndLeave(t, "inside")
			if out := wtGit(t, r.mainRoot, "status", "--porcelain", "--untracked-files=all"); out != "" {
				t.Errorf("main checkout is not clean: %q", out)
			}
			r.assertLaneManageable(t, "inside", path)

			elsewhere := packageFixtureTempDir(t, "worktree-symlinked-*")
			if err := os.Symlink(elsewhere, filepath.Join(checkout, linkTo, "linked")); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			r.s.cfg.WorktreeDir = filepath.Join(dir, "linked", "worktrees")
			if res, err := r.s.worktreeCreate(context.Background(), "through", ""); err == nil {
				t.Errorf("created %s through a symlink", res.Path)
			}
			if held, err := os.ReadDir(elsewhere); err != nil || len(held) != 0 {
				t.Errorf("the symlink's target was written: %v (err %v)", held, err)
			}
		})
	}
}

func TestWorktreeDirRefusesPathsOutsideItsRules(t *testing.T) {
	t.Parallel()
	for _, setting := range []string{".", "..", "../beside", "~/worktrees", "a/../.."} {
		r := newWorktreeRepo(t)
		r.s.cfg.WorktreeDir = setting
		if res, err := r.s.worktreeCreate(context.Background(), "refused", ""); err == nil {
			t.Errorf("worktree_dir %q: created %s, want a refusal", setting, res.Path)
		}
		if _, err := os.Stat(filepath.Join(r.mainRoot, ".gitignore")); !os.IsNotExist(err) {
			t.Errorf("worktree_dir %q: wrote a .gitignore into the checkout (stat err %v)", setting, err)
		}
		if _, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), "refused"); !os.IsNotExist(err) {
			t.Errorf("worktree_dir %q: left a record (err %v)", setting, err)
		}
	}
}

// A worktree with no record stays unmanaged when a record elsewhere has its
// name.
func TestStraySharingARecordNameStaysUnmanaged(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	projectID := resolvedProjectID(t, r.s.currentEnv(), r.mainRoot)
	recorded := r.createAndLeave(t, "twin")
	custom, err := filepath.EvalSymlinks(packageFixtureTempDir(t, "worktree-dir-*"))
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	r.s.cfg.WorktreeDir = custom
	stray := r.addUnmanagedWorktreeAt(t, filepath.Join(custom, projectID, "twin"), "twin-stray")

	res, err := r.s.worktreeList(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(res.Entries) != 1 || res.Entries[0].Path != recorded || len(res.Unmanaged) != 1 || res.Unmanaged[0].Path != stray {
		t.Fatalf("managed = %+v, unmanaged = %+v", res.Entries, res.Unmanaged)
	}
	if _, err := r.s.worktreeRemove(context.Background(), "twin", false, false, true); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := os.Stat(stray); err != nil {
		t.Fatalf("remove touched the stray: %v", err)
	}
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

func TestWorktreeDirSurvivesTheConfigSnapshot(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{WorktreeDir: "/srv/worktrees"}
	if got := configFromSnapshot(cfg.toSnapshot()).WorktreeDir; got != cfg.WorktreeDir {
		t.Fatalf("WorktreeDir after snapshot round trip = %q, want %q", got, cfg.WorktreeDir)
	}
}

// git lists a worktree by its resolved path, so a record written through a
// symlinked state dir has to match it even after the directory is gone.
func TestPruneMatchesAVanishedWorktreeThroughASymlinkedStateDir(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	link := filepath.Join(packageFixtureTempDir(t, "worktree-link-*"), "state")
	if err := os.Symlink(r.stateDir, link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	r.s.stateDir, r.s.cfg.StateDir, r.s.delegateController.stateDir = link, link, link
	path := r.createAndLeave(t, "vanished")
	if err := os.RemoveAll(path); err != nil {
		t.Fatalf("remove worktree dir: %v", err)
	}
	// Another setting leaves the record as the only thing that claims the lane.
	r.s.cfg.WorktreeDir = packageFixtureTempDir(t, "worktree-dir-*")
	// git's stale entry is dropped only when every prunable entry is evener's.
	if _, err := r.s.worktreePrune(context.Background(), 0); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if out := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain"); strings.Contains(out, "vanished") {
		t.Fatalf("git still lists the vanished worktree:\n%s", out)
	}
}

// REAL git: a worktree beside the records is deleted together with its record when
// the directory of both goes. What git still lists of it does not keep prune from
// the rest, and commits only its detached HEAD holds stay reachable.
func TestPruneAfterTheRecordsDirectoryWasDeleted(t *testing.T) {
	t.Parallel()
	for name, detached := range map[string]bool{"on its branch": false, "with commits on a detached HEAD": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			r.useStandardStateLayout(t)
			beside := r.addManagedWorktreeFixture(t, "older")
			if detached {
				wtGit(t, beside, "checkout", "-q", "--detach")
				commitInWorktree(t, beside, "only-here.txt", "kept\n", "only here")
			}
			if err := os.RemoveAll(filepath.Dir(beside)); err != nil {
				t.Fatalf("remove the records directory: %v", err)
			}
			vanished := r.createAndLeave(t, "vanished")
			if err := os.RemoveAll(vanished); err != nil {
				t.Fatalf("remove worktree dir: %v", err)
			}

			if _, err := r.s.worktreePrune(context.Background(), 0); err != nil {
				t.Fatalf("prune: %v", err)
			}
			listed := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain")
			for _, path := range []string{beside, vanished} {
				if got := strings.Contains(listed, path); got != detached {
					t.Errorf("git lists %s = %v, want %v:\n%s", path, got, detached, listed)
				}
			}
		})
	}
}

// REAL git: with worktree_dir inside the checkout, the user's own worktrees can
// sit in the same directory. No record names them, so no operation may treat
// them as evener's.
func TestUnrecordedWorktreesInTheCreationDirectoryAreNotManaged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newWorktreeRepo(t)
	r.s.cfg.WorktreeDir = ".worktrees"
	mine := filepath.Join(r.canonicalMain(t), ".worktrees", "mine")
	away := filepath.Join(r.canonicalMain(t), ".worktrees", "away")
	wtGit(t, r.mainRoot, "worktree", "add", "-b", "mine", mine)
	wtGit(t, r.mainRoot, "worktree", "add", "-b", "away", away)
	if err := os.Rename(away, filepath.Join(packageFixtureTempDir(t, "worktree-away-*"), "away")); err != nil {
		t.Fatalf("move away: %v", err)
	}

	res, err := r.s.worktreePrune(ctx, 0)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if res.RegistryPruned {
		t.Fatal("prune swept the registry over a worktree no record names")
	}
	r.porcelainEntry(t, away) // still registered

	if _, err := r.s.worktreeRemove(ctx, "mine", true, true, false); err == nil {
		t.Fatal("remove force deleted a worktree no record names")
	}
	if _, err := os.Stat(mine); err != nil {
		t.Fatalf("remove took the user's worktree: %v", err)
	}

	for _, enter := range []func() (WorktreeSwitchResult, error){
		func() (WorktreeSwitchResult, error) { return r.s.worktreeSwitchByName(ctx, "mine") },
		func() (WorktreeSwitchResult, error) { return r.s.worktreeSwitchByPath(ctx, mine) },
	} {
		if got, err := enter(); err != nil || got.Path != mine {
			t.Fatalf("switch = %+v, %v, want path %s", got, err, mine)
		}
		if r.porcelainEntry(t, mine).Locked {
			t.Fatal("switch locked a worktree no record names")
		}
		if _, err := r.s.worktreeExit(ctx); err != nil {
			t.Fatalf("exit: %v", err)
		}
	}

	launched := r.restoreWorktreeSession(t, schema.SessionMeta{ID: r.s.id, WorktreeRestoreRoot: r.mainRoot}, mine)
	if r.porcelainEntry(t, mine).Locked {
		t.Fatal("starting inside a worktree no record names locked it")
	}
	resumed := r.restoreWorktreeSession(t, schema.SessionMeta{
		ID: launched.id, WorktreePath: mine, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot,
	}, r.mainRoot)
	if got := resumed.currentEnv().WorkingDirectory(); got == mine || r.porcelainEntry(t, mine).Locked {
		t.Fatalf("resume took a worktree no record names (in %s)", got)
	}

	marker := worktree.FormatSessionMarker(r.s.id)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", marker, mine)
	r.s.unlockOwnManagedWorktreeAtClose(ctx)
	if !r.porcelainEntry(t, mine).Locked {
		t.Fatal("close unlocked a worktree no record names")
	}
}

// A lane inside the checkout sits where a command can write, so a record beside
// it says nothing. Without one in the state directory the lane is not this
// session's to unlock or delete, and nothing can be said about it.
func TestDelegateLaneWithoutARecordInTheStateDirIsLeftAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, op := range map[string]func(t *testing.T, r *wtRepo, id, lane string){
		"dispose": func(t *testing.T, r *wtRepo, id, _ string) {
			if res, err := r.s.worktreeDispose(ctx, id, disposeOptions{force: true, forceDirty: true}); err == nil {
				t.Errorf("dispose = %+v, want a refusal", res)
			}
		},
		"unlock": func(t *testing.T, r *wtRepo, id, _ string) {
			if res, err := r.s.worktreeUnlock(ctx, id); err == nil {
				t.Errorf("unlock = %+v, want a refusal", res)
			}
		},
		"close": func(_ *testing.T, r *wtRepo, _, _ string) {
			r.s.disposeDelegateLanesAtClose(ctx)
		},
		"close past its budget": func(_ *testing.T, r *wtRepo, _, _ string) {
			spent, cancel := context.WithDeadline(ctx, time.Unix(1, 0))
			defer cancel()
			r.s.disposeDelegateLanesAtClose(spent)
		},
		"report": func(t *testing.T, r *wtRepo, _, lane string) {
			if report := r.s.delegateWorktreeReport("worktree", lane); report != nil {
				t.Errorf("report = %+v, want none", report)
			}
		},
	} {
		for _, recordBeside := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, record beside the lane=%v", name, recordBeside), func(t *testing.T) {
				t.Parallel()
				r := newWorktreeRepo(t)
				r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
				id, lane, _ := r.seedStableIsolationLane(t)
				metaDir := r.metaDir(t, r.canonicalMain(t))
				record, err := worktree.ReadSidecar(metaDir, id)
				if err != nil {
					t.Fatalf("ReadSidecar: %v", err)
				}
				if err := worktree.DeleteSidecar(metaDir, id); err != nil {
					t.Fatalf("DeleteSidecar: %v", err)
				}
				if recordBeside {
					writeRecordBeside(t, lane, record)
				}

				op(t, r, id, lane)

				if entry := r.porcelainEntry(t, lane); !entry.Locked {
					t.Error("the lane was unlocked")
				}
				if !laneWorktreePresent(lane) || !r.branchExists(t, id) {
					t.Error("the lane or its branch was deleted")
				}
			})
		}
	}
}

// Close gives back only recorded lanes, so a lock taken on one without a record
// would never be released. Its delegate can still run in it.
func TestDelegateLaneWithoutARecordIsNotLocked(t *testing.T) {
	t.Parallel()
	for name, op := range map[string]func(t *testing.T, r *wtRepo, id, lane string){
		"session resume": func(_ *testing.T, r *wtRepo, _, _ string) { r.s.resumeReLockOwnLanes() },
		"delegate revival": func(t *testing.T, r *wtRepo, id, lane string) {
			local := r.s.currentEnv().(*execenv.LocalExecutionEnvironment)
			if err := r.s.reviveRevalidateDelegateLane(local, isolationLane{delegateID: id, path: lane, markerSessionID: r.s.id}); err != nil {
				t.Errorf("revival refused: %v", err)
			}
		},
	} {
		for record, lose := range map[string]func(t *testing.T, path string) error{
			"missing": func(_ *testing.T, path string) error { return os.Remove(path) },
			"corrupt": func(_ *testing.T, path string) error { return os.WriteFile(path, []byte("{"), 0o600) },
			"intact":  func(*testing.T, string) error { return nil },
		} {
			t.Run(name+" "+record, func(t *testing.T) {
				t.Parallel()
				r := newWorktreeRepo(t)
				id, lane, _ := r.seedStableIsolationLane(t)
				wtGit(t, r.mainRoot, "worktree", "unlock", lane)
				if err := lose(t, filepath.Join(r.metaDir(t, r.canonicalMain(t)), worktree.EncodeSidecarName(id)+".json")); err != nil {
					t.Fatalf("lose the record: %v", err)
				}

				op(t, r, id, lane)

				if entry, want := r.porcelainEntry(t, lane), record == "intact"; entry.Locked != want {
					t.Errorf("locked = %v, want %v", entry.Locked, want)
				}
			})
		}
	}
}

// Without a state directory there are no records, whatever the process's working
// directory holds.
func TestNoLaneRecordWithoutAStateDir(t *testing.T) {
	lane := filepath.Join(realTempDirForTest(t), "lane")
	cwd := realTempDirForTest(t)
	writeRecordBeside(t, filepath.Join(cwd, "worktrees", "project", "lane"), worktree.Sidecar{Name: "lane", Path: lane})
	t.Chdir(cwd)
	s := newSession(t, withDir(cwd))
	s.stateDir = ""
	if _, sc, err := s.laneRecord("lane", lane); !os.IsNotExist(err) {
		t.Fatalf("laneRecord = %+v, %v, want no record", sc, err)
	}
}

func writeRecordBeside(t *testing.T, lane string, record worktree.Sidecar) {
	t.Helper()
	metaDir := filepath.Join(filepath.Dir(lane), ".meta")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := worktree.WriteSidecarExcl(metaDir, record.Name, record); err != nil {
		t.Fatalf("WriteSidecarExcl: %v", err)
	}
}

// A record names the repository its lane is in, so one a command wrote could aim a
// repeated dispose at another.
func TestDisposeIgnoresARecordNamingAnotherRepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r, other := newWorktreeRepo(t), newWorktreeRepo(t)
	r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
	wtGit(t, other.mainRoot, "branch", "victim")
	id, lane, _ := r.seedStableIsolationLane(t)
	if _, err := r.s.worktreeDispose(ctx, id, disposeOptions{}); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	writeRecordBeside(t, lane, worktree.Sidecar{
		Name: id, Path: lane, Branch: "victim", BaseSHA: other.head, DelegateID: id, OriginalRoot: other.mainRoot,
	})
	if _, err := r.s.worktreeDispose(ctx, id, disposeOptions{force: true, forceDirty: true}); err != nil {
		t.Fatalf("dispose again: %v", err)
	}
	if !other.branchExists(t, "victim") {
		t.Fatal("dispose deleted a branch of another repository")
	}
}

// A delegate lane recorded without a path is found through the records
// directory it sits in.
func TestDelegateLaneRecordedWithoutAPathIsDisposable(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.useStandardStateLayout(t)
	metaDir := r.metaDir(t, r.canonicalMain(t))
	// The directory beside the records, where create puts worktrees when the
	// state dir is the setting's parent.
	r.s.cfg.WorktreeDir = filepath.Join(r.stateDir, "worktrees")
	id, lane, _ := r.seedStableIsolationLane(t)
	if filepath.Dir(lane) != filepath.Dir(metaDir) {
		t.Fatalf("lane at %s, want it beside the records in %s", lane, metaDir)
	}
	// The state directory may be reached through a link in the checkout.
	linked := filepath.Join(r.canonicalMain(t), "linked")
	if err := os.Symlink(r.stateDir, linked); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	r.s.stateDir, r.s.cfg.StateDir, r.s.delegateController.stateDir = linked, linked, linked
	if err := worktree.UpdateSidecar(metaDir, id, func(sc *worktree.Sidecar) { sc.Path = "" }); err != nil {
		t.Fatalf("UpdateSidecar: %v", err)
	}
	if report := r.s.delegateWorktreeReport("worktree", lane); report == nil {
		t.Error("no report for a recorded lane")
	}
	if _, err := r.s.worktreeDispose(context.Background(), id, disposeOptions{}); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	assertNoDelegateLane(t, r, id, lane)
}

// launchIn starts another session over the same state directory, rooted at dir.
func (r *wtRepo) launchIn(t *testing.T, dir string) *wtRepo {
	t.Helper()
	cfg := worktreeTestSessionConfig()
	cfg.StateDir = r.stateDir
	s := newSession(t, withDir(dir), withConfig(cfg))
	return &wtRepo{s: s, mainRoot: r.mainRoot, stateDir: r.stateDir, head: r.head}
}

// REAL git: a worktree someone nests in a lane is theirs, though it sits inside
// a recorded one. Close releases only recorded worktrees, so one locked or
// taken for managed here would stay locked for good.
func TestWorktreeNestedInALaneIsNotManaged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, occupy := range map[string]func(t *testing.T, r *wtRepo, nested string) *wtRepo{
		"switch by path": func(t *testing.T, r *wtRepo, nested string) *wtRepo {
			if _, err := r.s.worktreeSwitchByPath(ctx, nested); err != nil {
				t.Fatalf("switch: %v", err)
			}
			return r
		},
		"launch": func(t *testing.T, r *wtRepo, nested string) *wtRepo {
			return r.launchIn(t, nested)
		},
		"exit": func(t *testing.T, r *wtRepo, nested string) *wtRepo {
			launched := r.launchIn(t, nested)
			launched.createAndLeave(t, "visited")
			return launched
		},
		"resume": func(t *testing.T, r *wtRepo, nested string) *wtRepo {
			restored := r.restoreWorktreeSession(t, schema.SessionMeta{
				ID: identifier.MustNewSessionID(), WorktreePath: nested, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot,
			}, r.mainRoot)
			return &wtRepo{s: restored, mainRoot: r.mainRoot, stateDir: r.stateDir, head: r.head}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			lane := r.createAndLeave(t, "lane")
			nested := r.addUnmanagedWorktreeAt(t, filepath.Join(lane, ".worktrees", "x"), "x")

			occupant := occupy(t, r, nested)
			if r.porcelainEntry(t, nested).Locked || r.porcelainEntry(t, lane).Locked {
				t.Error("the nested worktree or its lane is locked")
			}
			if meta := occupant.s.Meta(); meta.WorktreeManaged {
				t.Errorf("the session records %s as managed", meta.WorktreePath)
			}
			occupant.s.Close()
			if r.porcelainEntry(t, nested).Locked {
				t.Error("the nested worktree is locked after close")
			}
		})
	}
}

// REAL git: a session anywhere inside a lane occupies that lane, and gives it
// back.
func TestSessionInALaneSubdirectoryOccupiesTheLane(t *testing.T) {
	t.Parallel()
	for name, occupy := range map[string]func(t *testing.T, launched *wtRepo){
		"launch": func(*testing.T, *wtRepo) {},
		"exit":   func(t *testing.T, launched *wtRepo) { launched.createAndLeave(t, "visited") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			lane := r.createAndLeave(t, "lane")
			sub := filepath.Join(lane, "sub", "dir")
			if err := os.MkdirAll(sub, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}

			launched := r.launchIn(t, sub)
			occupy(t, launched)
			if entry := r.porcelainEntry(t, lane); entry.LockReason != worktree.FormatSessionMarker(launched.s.id) {
				t.Errorf("lane entry = %+v, want the session's marker", entry)
			}
			if meta := launched.s.Meta(); !meta.WorktreeManaged || meta.WorktreePath != lane {
				t.Errorf("the session records %q managed=%v, want %s", meta.WorktreePath, meta.WorktreeManaged, lane)
			}
			if got := launched.s.currentEnv().WorkingDirectory(); got != sub {
				t.Errorf("the session is in %s, want %s", got, sub)
			}
			launched.s.Close()
			if r.porcelainEntry(t, lane).Locked {
				t.Error("the lane is locked after close")
			}
		})
	}
}

// REAL git: a session that comes back to a lane, by resume or thread/clear, comes
// back to the directory it was in. One that no longer leads into the lane, as
// when a link to somewhere else took its place, sends it to the lane.
func TestSessionReturnsToItsDirectoryInTheLane(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(t *testing.T, r *wtRepo, sub string)
		want   func(lane, sub string) string
	}{
		"same directory": {
			func(*testing.T, *wtRepo, string) {},
			func(_, sub string) string { return sub },
		},
		"deleted": {
			func(t *testing.T, _ *wtRepo, sub string) {
				if err := os.Remove(sub); err != nil {
					t.Fatalf("remove: %v", err)
				}
			},
			func(lane, _ string) string { return lane },
		},
		"a link out of the lane": {
			func(t *testing.T, r *wtRepo, sub string) {
				if err := errors.Join(os.Remove(sub), os.Symlink(r.mainRoot, sub)); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			},
			func(lane, _ string) string { return lane },
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			lane := r.createAndLeave(t, "lane")
			sub := filepath.Join(lane, "sub")
			if err := os.Mkdir(sub, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			launched := r.launchIn(t, sub)
			tc.change(t, r, sub)
			want := tc.want(lane, sub)

			if got := launched.s.WorktreeLane(); got.Path != lane || got.Dir != want {
				t.Errorf("the session's lane = %+v, want %s in %s", got, want, lane)
			}
			meta := launched.s.Meta()
			launched.s.Close()

			restored := r.restoreWorktreeSession(t, meta, r.mainRoot)
			if got := restored.currentEnv().WorkingDirectory(); got != want {
				t.Errorf("the resumed session is in %s, want %s", got, want)
			}
			if entry := r.porcelainEntry(t, lane); entry.LockReason != worktree.FormatSessionMarker(restored.id) {
				t.Errorf("lane entry = %+v, want the session's marker", entry)
			}
		})
	}
}

// REAL git: git lists a lane inside the checkout by its registry entry, so one
// that lost its .git file is still the lane, and prunable unless locked.
func TestLaunchInALaneWithoutItsGitFileLocksIt(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
	lane := r.createAndLeave(t, "lane")
	if err := os.Remove(filepath.Join(lane, ".git")); err != nil {
		t.Fatalf("remove .git: %v", err)
	}

	launched := r.launchIn(t, lane)

	if entry := r.porcelainEntry(t, lane); entry.LockReason != worktree.FormatSessionMarker(launched.s.id) {
		t.Errorf("lane entry = %+v, want the session's marker", entry)
	}
}

// REAL git: a session launched in a lane's subdirectory has nowhere to go back
// to, so it cannot remove the lane under itself any more than one at its root.
func TestRemoveRefusesTheLaneTheSessionWasLaunchedIn(t *testing.T) {
	t.Parallel()
	for _, sub := range []string{"", filepath.Join("sub", "dir")} {
		r := newWorktreeRepo(t)
		lane := r.createAndLeave(t, "lane")
		dir := filepath.Join(lane, sub)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		launched := r.launchIn(t, dir)
		if _, err := launched.s.worktreeRemove(context.Background(), "lane", true, true, true); err == nil {
			t.Errorf("launched in %q: remove took the lane", sub)
		}
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("launched in %q: the working directory is gone: %v", sub, err)
		}
	}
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

// REAL git: the record a removed lane leaves for its branch says nothing about
// a worktree added there since.
func TestRemovedLanesRecordDoesNotClaimItsName(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newWorktreeRepo(t)
	lane := r.createAndLeave(t, "x")
	dead := r.removeAndAddByHand(t, "x", lane)

	if res, err := r.s.worktreeSwitchByName(ctx, "x"); err != nil || res.Path != lane {
		t.Fatalf("switch by name = %+v, %v, want path %s", res, err, lane)
	}
	if r.porcelainEntry(t, lane).Locked || r.s.Meta().WorktreeManaged {
		t.Error("switch by name took the worktree for evener's")
	}
	if _, err := r.s.worktreeExit(ctx); err != nil {
		t.Fatalf("exit: %v", err)
	}
	if _, err := r.s.worktreeRemove(ctx, "x", true, true, true); err == nil {
		t.Error("remove took a worktree no record names")
	}
	if sc, err := worktree.ReadSidecar(r.metaDir(t, r.canonicalMain(t)), "x"); err != nil || sc != dead {
		t.Errorf("record = %+v (err %v), want it left for the branch", sc, err)
	}

	if _, err := r.s.worktreeAdopt(ctx, lane); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	r.assertLaneManageable(t, "x", lane)
}

// REAL git: a removed delegate lane's record keeps the branch it left disposable,
// and says nothing about a worktree added in its place since.
func TestRemovedDelegateLanesRecordDoesNotClaimItsPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, op := range map[string]func(t *testing.T, r *wtRepo, id string){
		"dispose": func(t *testing.T, r *wtRepo, id string) {
			if res, err := r.s.worktreeDispose(ctx, id, disposeOptions{force: true, forceDirty: true}); err == nil {
				t.Errorf("dispose = %+v, want a refusal", res)
			}
		},
		"close":  func(_ *testing.T, r *wtRepo, _ string) { r.s.disposeDelegateLanesAtClose(ctx) },
		"resume": func(_ *testing.T, r *wtRepo, _ string) { r.s.resumeReLockOwnLanes() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			id, lane, _ := r.seedStableIsolationLane(t)
			wtGit(t, r.mainRoot, "worktree", "unlock", lane)
			r.launchIn(t, r.mainRoot).removeAndAddByHand(t, id, lane)

			op(t, r, id)

			if r.porcelainEntry(t, lane).Locked {
				t.Error("the worktree was locked")
			}
			if !laneWorktreePresent(lane) || !r.branchExists(t, id) {
				t.Error("the worktree or its branch was deleted")
			}
		})
	}
	t.Run("nothing in its place", func(t *testing.T) {
		t.Parallel()
		r := newWorktreeRepo(t)
		id, lane, _ := r.seedStableIsolationLane(t)
		wtGit(t, r.mainRoot, "worktree", "unlock", lane)
		if _, err := r.launchIn(t, r.mainRoot).s.worktreeRemove(ctx, id, false, false, false); err != nil {
			t.Fatalf("remove: %v", err)
		}
		if _, err := r.s.worktreeDispose(ctx, id, disposeOptions{}); err != nil {
			t.Fatalf("dispose: %v", err)
		}
		assertNoDelegateLane(t, r, id, lane)
	})
}

// A delegate lane's record can keep a branch named otherwise. Taking the name
// over would leave that branch with no record.
func TestAdoptKeepsARecordOfAnotherBranch(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	metaDir := r.metaDir(t, r.canonicalMain(t))
	lane := r.createAndLeave(t, "x")
	r.removeAndAddByHand(t, "x", lane)
	wtGit(t, r.mainRoot, "branch", "kept")
	if err := worktree.UpdateSidecar(metaDir, "x", func(sc *worktree.Sidecar) { sc.Branch = "kept" }); err != nil {
		t.Fatalf("UpdateSidecar: %v", err)
	}
	if res, err := r.s.worktreeAdopt(context.Background(), lane); err == nil {
		t.Errorf("adopt = %+v, want a refusal", res)
	}
	if sc, err := worktree.ReadSidecar(metaDir, "x"); err != nil || sc.Branch != "kept" || !sc.WorktreeRemoved {
		t.Errorf("record = %+v (err %v), want it unchanged", sc, err)
	}
}

// REAL git: prune judges a removed lane's record and deletes it some git calls
// later, by when an adopt may have replaced it.
func TestPruneKeepsARecordAdoptedWhileItWasJudged(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	metaDir := r.metaDir(t, r.canonicalMain(t))
	lane := r.createAndLeave(t, "x")
	r.removeAndAddByHand(t, "x", lane)
	// Work since the removal is what makes prune drop the record.
	wtGit(t, lane, "commit", "--allow-empty", "-m", "work")
	ageSidecar(t, metaDir, "x", worktree.ReconcileGrace+time.Minute)

	adopter := r.launchIn(t, r.mainRoot)
	var once sync.Once
	r.s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		run := adopter.s.newWorktreeGitRunner(ctx, env)
		return func(args ...string) (string, error) {
			if slices.Equal(args, []string{"rev-parse", "--verify", "refs/heads/x"}) {
				once.Do(func() {
					if _, err := adopter.s.worktreeAdopt(context.Background(), lane); err != nil {
						t.Errorf("adopt: %v", err)
					}
				})
			}
			return run(args...)
		}
	}
	if _, err := r.s.worktreePrune(context.Background(), 0); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if sc, err := worktree.ReadSidecar(metaDir, "x"); err != nil || sc.WorktreeRemoved || sc.CreatorSession != adopter.s.id {
		t.Errorf("record = %+v (err %v), want the adopter's", sc, err)
	}
}

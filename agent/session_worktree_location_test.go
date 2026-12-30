package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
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

func (r *wtRepo) assertSweeps(t *testing.T, name, path string) {
	t.Helper()
	res, err := r.s.worktreeSweep(context.Background(), 0)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if !slices.ContainsFunc(res.Removed, func(e WorktreeSweepEntry) bool { return e.Name == name }) {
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
	r.assertSweeps(t, "pruned", move("pruned"))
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
	r.assertSweeps(t, "stale", r.createAndLeave(t, "stale"))

	id, lane, _ := r.seedStableIsolationLane(t)
	if lane != filepath.Join(want, id) {
		t.Fatalf("delegate lane at %s, want under %s", lane, want)
	}
	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{}); err != nil {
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
	r.assertSweeps(t, "older-stale", r.addManagedWorktreeFixture(t, "older-stale"))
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
	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{}); err != nil {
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
	r.assertLaneManageable(t, "default", worktree.CanonicalOrClean(r.createAndLeave(t, "default")))
	r.assertLaneManageable(t, "older", worktree.CanonicalOrClean(r.addManagedWorktreeFixture(t, "older")))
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

func TestWorktreeDirSurvivesTheConfigSnapshot(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{WorktreeDir: "/srv/worktrees"}
	if got := configFromSnapshot(cfg.toSnapshot()).WorktreeDir; got != cfg.WorktreeDir {
		t.Fatalf("WorktreeDir after snapshot round trip = %q, want %q", got, cfg.WorktreeDir)
	}
}

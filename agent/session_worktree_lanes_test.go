package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// REAL git: a worktree someone nests in a lane is theirs, though it sits inside
// a recorded one. Close releases only recorded worktrees, so one locked or
// taken for managed here would stay locked for good.
func TestWorktreeNestedInALaneIsNotManaged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, occupy := range map[string]func(t *testing.T, r *wtRepo, nested string) *wtRepo{
		"switch by path": func(t *testing.T, r *wtRepo, nested string) *wtRepo {
			if _, err := r.s.worktreeRuntime().SwitchByPath(ctx, nested); err != nil {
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

// REAL git: git deletes an ignored directory with a clean lane, even when it is
// another worktree with work of its own. Nothing that takes a lane may take one
// that holds another worktree, whatever is forced.
func TestALaneHoldingAnotherWorktreeIsKept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	named := func(t *testing.T, r *wtRepo) (string, string) { return "outer", r.createAndLeave(t, "outer") }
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
		{"dispose", seedDelegateLane, dispose(false), true},
		{"dispose by force", seedDelegateLane, dispose(true), true},
		{"sweep", named, func(r *wtRepo, _ string) error {
			_, err := r.s.worktreeRuntime().Sweep(ctx, 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease)
			return err
		}, false},
		{"close", seedDelegateLane, func(r *wtRepo, _ string) error {
			r.s.disposeDelegateLanesAtClose(ctx)
			return nil
		}, false},
		{"sweep", seedAgedForeignLane, func(r *wtRepo, _ string) error {
			r.s.worktreeRuntime().RunLaneResidueSweep(ctx, r.s.residueSweepPolicy(), r.s.worktree.Seams.BeforeStrandedMarkerRelease)
			return nil
		}, false},
		// A delegate whose start failed can be taken back long after its lane was cut.
		{"rollback", seedDelegateLane, func(r *wtRepo, id string) error {
			project := r.s.worktreeRuntime().ResolveState(false).Project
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
	removeLaneGitFile(t, lane)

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

func newRepoWithRootedLane(t *testing.T) (*wtRepo, string) {
	t.Helper()
	r := newWorktreeRepo(t)
	made, err := r.create(t, map[string]any{"name": "rooted"})
	if err != nil {
		t.Fatalf("create rooted lane: %v", err)
	}
	return r, made["path"].(string)
}

// TestWorktreeSweep_KeepsTheLaneTheSessionIsRootedInEvenWithoutARecordedPath: a
// session launched directly inside a managed lane is rooted there without
// create/switch having recorded the lane as current. The lane's own marker is
// then occupancy, not residue, so prune must neither release it nor remove the
// lane under the session.
func TestWorktreeSweep_KeepsTheLaneTheSessionIsRootedInEvenWithoutARecordedPath(t *testing.T) {
	t.Parallel()
	r, rootedPath := newRepoWithRootedLane(t)
	r.s.mu.Lock()
	r.s.worktree.SetCurrent("", r.s.worktree.CurrentManaged())
	r.s.mu.Unlock()

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if e := findSweepEntry(t, sweepEntries(t, out, "removed"), "rooted"); e != nil {
		t.Fatalf("prune removed the lane the session is rooted in: %+v", e)
	}
	if _, statErr := os.Stat(rootedPath); statErr != nil {
		t.Fatalf("the occupied lane is gone: %v", statErr)
	}
	_, locked, reason := r.laneLocked(t, rootedPath)
	if want := worktree.FormatSessionMarker(r.s.id); !locked || reason != want {
		t.Errorf("lane lock = locked=%v reason=%q, want the session's marker kept (%q)", locked, reason, want)
	}
}

// TestWorktreeSweep_KeepsTheLaneTheSessionIsRootedInsideOf: a session resumed in
// a subdirectory of a lane, with no lane path recorded as current, still works in
// that lane; its own marker is occupancy and prune must not remove the lane.
func TestWorktreeSweep_KeepsTheLaneTheSessionIsRootedInsideOf(t *testing.T) {
	t.Parallel()
	r, rootedPath := newRepoWithRootedLane(t)
	sub := filepath.Join(rootedPath, "src")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	r.s.mu.Lock()
	r.s.worktree.SetCurrent("", r.s.worktree.CurrentManaged())
	r.s.env = r.s.env.(*execenv.LocalExecutionEnvironment).WithWorkingDirectory(sub)
	r.s.mu.Unlock()

	out, err := r.sweepOp(t)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if e := findSweepEntry(t, sweepEntries(t, out, "removed"), "rooted"); e != nil {
		t.Fatalf("prune removed the lane the session works inside: %+v", e)
	}
	if _, statErr := os.Stat(rootedPath); statErr != nil {
		t.Fatalf("the occupied lane is gone: %v", statErr)
	}
	_, locked, reason := r.laneLocked(t, rootedPath)
	if want := worktree.FormatSessionMarker(r.s.id); !locked || reason != want {
		t.Errorf("lane lock = locked=%v reason=%q, want the session's marker kept (%q)", locked, reason, want)
	}
}

func newLockedAdoptedLane(t *testing.T) (*wtRepo, string) {
	t.Helper()
	r := newWorktreeRepo(t)
	lane := filepath.Join(t.TempDir(), "adopted-lane")
	wtGit(t, r.mainRoot, "worktree", "add", "-q", lane, "-b", "adopted-lane")
	if err := r.s.enterWorktree(lane, true); err != nil {
		t.Fatalf("enter the lane: %v", err)
	}
	oldMarker := worktree.FormatSessionMarker(r.s.ID())
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", oldMarker, lane)
	return r, oldMarker
}

// TestTransferWorktreeLaneTo_movesTheMarker pins the half of thread/clear's
// lane preservation the daemon cannot show through its sandboxed git view: the
// predecessor's occupancy marker is rewritten to the replacement while the
// predecessor is still live, and the undo puts it back (#2957).
func TestTransferWorktreeLaneTo_movesTheMarker(t *testing.T) {
	r, oldMarker := newLockedAdoptedLane(t)

	newID, err := identifier.NewSessionID()
	if err != nil {
		t.Fatalf("new session id: %v", err)
	}
	undo, err := r.s.TransferWorktreeLaneTo(newID)
	if err != nil {
		t.Fatalf("TransferWorktreeLaneTo: %v", err)
	}
	if undo == nil {
		t.Fatal("TransferWorktreeLaneTo returned no undo for an owned managed lane")
	}
	out := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain")
	if !strings.Contains(out, "locked evener:"+newID) {
		t.Fatalf("lane is not locked for the replacement:\n%s", out)
	}

	undo()
	out = wtGit(t, r.mainRoot, "worktree", "list", "--porcelain")
	if !strings.Contains(out, "locked "+oldMarker) {
		t.Fatalf("undo did not restore the predecessor's marker:\n%s", out)
	}
}

// TestTransferWorktreeLaneTo_keepsTheLockDuringRewrite pins the no-unlock half
// of the transfer: a competing git worktree lock must keep failing while the
// predecessor's marker is rewritten for the replacement. The old unlock/relock
// implementation opened a window where that acquisition could succeed.
func TestTransferWorktreeLaneTo_keepsTheLockDuringRewrite(t *testing.T) {
	r, oldMarker := newLockedAdoptedLane(t)

	installWorktreeSeams(t, r.s, worktreeTestSeams{
		beforeLaneLockRewrite: func(lanePath string) {
			cmd := exec.Command("git", "-C", r.mainRoot, "worktree", "lock", "--reason", "competitor", lanePath)
			if _, err := cmd.CombinedOutput(); err == nil {
				t.Error("a competing acquisition succeeded while the lane lock was being rewritten")
			}
			// A failed competitor must leave the lane's occupancy marker
			// unchanged; the diagnostic text is git's, not this test's contract.
			if listing := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain"); !strings.Contains(listing, "locked "+oldMarker) {
				t.Errorf("competing acquisition changed the lane's occupancy marker:\n%s", listing)
			}
		},
	})

	newID, err := identifier.NewSessionID()
	if err != nil {
		t.Fatalf("new session id: %v", err)
	}
	if _, err := r.s.TransferWorktreeLaneTo(newID); err != nil {
		t.Fatalf("TransferWorktreeLaneTo: %v", err)
	}
	out := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain")
	if !strings.Contains(out, "locked evener:"+newID) {
		t.Fatalf("lane is not locked for the replacement:\n%s", out)
	}
}

// nameAnotherRepository has the .git file of the lane at path name a worktree of
// another repository, on another commit.
func nameAnotherRepository(t *testing.T, path string) {
	t.Helper()
	other := newWorktreeRepo(t)
	elsewhere := other.createAndLeave(t, "elsewhere")
	commitInWorktree(t, elsewhere, "elsewhere.txt", "elsewhere\n", "work of another repository")
	pointer, err := os.ReadFile(filepath.Join(elsewhere, ".git"))
	if err != nil {
		t.Fatalf("read .git: %v", err)
	}
	if err := os.WriteFile(filepath.Join(path, ".git"), pointer, 0o644); err != nil {
		t.Fatalf("write .git: %v", err)
	}
}

// REAL git: what git knows about a lane is in the main checkout's registry. The
// lane's own .git file is among the files a session works on, so evener reads the
// lane's state from the registry, whatever that file names.
func TestLaneStateComesFromTheRegistry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, rewrite := range map[string]func(*testing.T, string){
		"another repository": nameAnotherRepository,
		"no .git":            removeLaneGitFile,
	} {
		for _, dirty := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, dirty=%t", name, dirty), func(t *testing.T) {
				t.Parallel()
				r := newWorktreeRepo(t)
				r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
				_, path, _ := r.seedStableIsolationLane(t)
				tip := commitInWorktree(t, path, "a.txt", "a\n", "advance the lane")
				if dirty {
					r.writeUntracked(t, path)
				}
				rewrite(t, path)

				res, err := r.s.worktreeRuntime().List(ctx, 0, 0)
				if err != nil {
					t.Fatalf("list: %v", err)
				}
				if len(res.Entries) != 1 {
					t.Fatalf("list = %+v, want the lane alone", res)
				}
				if e := res.Entries[0]; e.Dirty != dirty || e.DirtyUnknown || e.AheadCommits != 1 {
					t.Errorf("list entry = %+v, want dirty=%t and 1 commit ahead", e, dirty)
				}
				report := r.s.delegateWorktreeReport("worktree", path)
				if report == nil || report.Dirty != dirty || report.HeadSHA != tip || report.Ahead != 1 {
					t.Errorf("delegate report = %+v, want dirty=%t at %s", report, dirty, tip)
				}
			})
		}
	}
}

// REAL git: git does not remove a worktree whose .git file does not name it. Such
// a lane is kept with its delegate resumable, and close still releases its lock.
func TestALaneThatNamesAnotherRepositoryIsKept(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, tc := range map[string]struct {
		op     func(r *wtRepo, id string) error
		locked bool
	}{
		"close": {func(r *wtRepo, _ string) error {
			r.s.disposeDelegateLanesAtClose(ctx)
			return errors.New("close reports nothing")
		}, false},
		"dispose": {func(r *wtRepo, id string) error {
			_, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{Force: true, ForceDirty: true})
			return err
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			id, path, _ := r.seedStableIsolationLane(t)
			nameAnotherRepository(t, path)

			if err := tc.op(r, id); err == nil {
				t.Error("the lane was reported as removed")
			}
			if registered, locked, reason := r.laneLocked(t, path); !registered || locked != tc.locked {
				t.Errorf("registered=%t, lock %t (%s), want registered and locked=%t", registered, locked, reason, tc.locked)
			}
			state, err := r.s.delegateController.stableWorktreeSnapshotForOwner(r.s, id)
			if err != nil || !state.resumable {
				t.Errorf("delegate state = %+v, %v, want it resumable", state, err)
			}
		})
	}
}

// REAL git: git calls the registry entry of a lane without its .git file stale,
// and that entry holds what the lane has staged. Prune keeps it while the lane is
// on disk, so git worktree repair brings the lane back whole.
func TestSweepKeepsTheRegistrationOfALaneWithoutItsGitFile(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.createAndLeave(t, "work")
	if err := os.WriteFile(filepath.Join(path, "staged.txt"), []byte("staged\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	wtGit(t, path, "add", "staged.txt")
	removeLaneGitFile(t, path)

	res, err := r.s.worktreeRuntime().Sweep(context.Background(), 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if res.RegistryPruned || res.RegistrySkipReason == "" {
		t.Errorf("prune = %+v, want the registry step skipped with a reason", res)
	}
	if registered, _, _ := r.laneLocked(t, path); !registered {
		t.Fatal("the lane is no longer registered")
	}
	wtGit(t, r.mainRoot, "worktree", "repair")
	if staged := strings.TrimSpace(wtGit(t, path, "diff", "--cached", "--name-only")); staged != "staged.txt" {
		t.Errorf("staged after the repair = %q, want staged.txt", staged)
	}
}

// moveBehindALink moves the directory at path away and leaves a link to its new
// place, as when it goes to another disk.
func moveBehindALink(t *testing.T, path string) {
	t.Helper()
	moved := filepath.Join(filepath.Dir(path), "moved", filepath.Base(path))
	mustRename(t, path, moved)
	if err := os.Symlink(moved, path); err != nil {
		t.Fatalf("symlink: %v", err)
	}
}

// REAL git: git's registry has a lane by the path it was added at. A link that
// takes the place of a directory on that path changes nothing for git, nor for
// the operations on the lane or from inside it.
func TestALaneWhoseStateDirectoryMovedBehindALinkWorks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, op := range map[string]func(t *testing.T, r *wtRepo) error{
		"remove": func(_ *testing.T, r *wtRepo) error {
			_, err := r.s.worktreeRemove(ctx, "work", false, false, true)
			return err
		},
		"create from inside": func(t *testing.T, r *wtRepo) error {
			if _, err := r.s.worktreeRuntime().SwitchByName(ctx, "work"); err != nil {
				t.Fatalf("switch: %v", err)
			}
			_, err := r.s.worktreeRuntime().Create(ctx, "next", "")
			return err
		},
		"isolated delegate after a resume": func(t *testing.T, r *wtRepo) error {
			if _, err := r.s.worktreeRuntime().SwitchByName(ctx, "work"); err != nil {
				t.Fatalf("switch: %v", err)
			}
			meta := r.s.Meta()
			r.s.Close()
			resumed := r.restoreWorktreeSession(t, meta, meta.HomeDir())
			_, _, _, _, _, err := resumed.createDelegateWorktree(ctx, "dlg_01LINKEDSTATE000000000001", "")
			return err
		},
	} {
		for _, withPath := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, record with a path=%t", name, withPath), func(t *testing.T) {
				t.Parallel()
				r := newWorktreeRepo(t)
				stateRoot, _ := r.useStandardStateLayout(t)
				if withPath {
					r.createAndLeave(t, "work")
				} else {
					r.addManagedWorktreeFixture(t, "work")
				}
				moveBehindALink(t, stateRoot)

				if err := op(t, r); err != nil {
					t.Error(err)
				}
			})
		}
	}
}

// REAL git: a link in the place of another worktree leads to the lane as well,
// and does not make that worktree's registry entry the lane's. When git spells
// the lane through a link too, neither entry is certain.
func TestALaneAnotherWorktreeLinksToHasItsOwnState(t *testing.T) {
	t.Parallel()
	for _, moved := range []bool{false, true} {
		t.Run(fmt.Sprintf("state directory moved=%t", moved), func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			stateRoot, _ := r.useStandardStateLayout(t)
			// git numbers the entry of the second worktree of a name.
			r.createAndLeave(t, "first/lane")
			lane := r.createAndLeave(t, "second/lane")
			replaced := r.createAndLeave(t, "a-replaced")
			commitInWorktree(t, replaced, "work.txt", "work\n", "work of the other worktree")
			if err := errors.Join(os.RemoveAll(replaced), os.Symlink(lane, replaced)); err != nil {
				t.Fatalf("replace: %v", err)
			}
			if moved {
				moveBehindALink(t, stateRoot)
			}

			inside := r.launchIn(t, worktree.CanonicalOrClean(lane))
			res, err := inside.s.worktreeRuntime().Create(context.Background(), "next", "")
			if err != nil && !moved {
				t.Fatalf("create: %v", err)
			}
			if err == nil && res.BaseSHA != r.head {
				t.Errorf("the new worktree starts at %s, want the lane's %s", res.BaseSHA, r.head)
			}
		})
	}
}

// REAL git: git goes on working in a worktree that was moved with mv, though its
// registry has it at the old path. A create there has nothing to read the base
// from, and says that instead of blaming the base.
func TestCreateFromAWorktreeGitDoesNotKnowSaysSo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newWorktreeRepo(t)
	sibling := r.addSiblingWorktree(t, "mine", "mine")
	moved := filepath.Join(packageFixtureTempDir(t, "worktree-moved-*"), "mine")
	mustRename(t, sibling, moved)
	inside := r.launchIn(t, moved)

	if _, err := inside.s.worktreeRuntime().Create(ctx, "next", ""); !errors.Is(err, worktree.ErrNotInWorktree) {
		t.Errorf("create: %v, want %v", err, worktree.ErrNotInWorktree)
	}
	wtGit(t, moved, "worktree", "repair")
	if _, err := inside.s.worktreeRuntime().Create(ctx, "next", ""); err != nil {
		t.Errorf("create after the repair: %v", err)
	}
}

// git lists a worktree by its resolved path, so a record written through a
// symlinked state dir has to match it even after the directory is gone.
func TestSweepMatchesAVanishedWorktreeThroughASymlinkedStateDir(t *testing.T) {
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
	if _, err := r.s.worktreeRuntime().Sweep(context.Background(), 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease); err != nil {
		t.Fatalf("prune: %v", err)
	}
	if out := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain"); strings.Contains(out, "vanished") {
		t.Fatalf("git still lists the vanished worktree:\n%s", out)
	}
}

// REAL git: a worktree beside the records is deleted together with its record when
// the directory of both goes. What git still lists of it does not keep prune from
// the rest, and commits only its detached HEAD holds stay reachable.
func TestSweepAfterTheRecordsDirectoryWasDeleted(t *testing.T) {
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

			if _, err := r.s.worktreeRuntime().Sweep(context.Background(), 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease); err != nil {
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

// REAL git: a record names the worktree path git actually registered.
func TestCreateRecordsTheWorktreePath(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.s.worktreeRuntime().Create(context.Background(), "recorded", "")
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
	res, err := r.s.worktreeRuntime().Sweep(context.Background(), 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease)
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
		if res, err := r.s.worktreeRuntime().Create(context.Background(), "through", ""); err == nil {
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
			if res, err := r.s.worktreeRuntime().Create(context.Background(), "through", ""); err == nil {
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
		if res, err := r.s.worktreeRuntime().Create(context.Background(), "refused", ""); err == nil {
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

// The real-git counterpart of the scripted child-lane restore: a session with
// a persisted managed lane and its own session marker resumes into it with the
// lane's work intact.
func TestRestoreIdle_PersistedLaneSessionResumesWithWork(t *testing.T) {
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "child-native-lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	lane := res["path"].(string)
	childID := r.s.delegateController.newDelegateID()
	// A child's own lane carries the child's session marker, not a delegate
	// marker.
	wtGit(t, r.mainRoot, "worktree", "unlock", lane)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", worktree.FormatSessionMarker(childID), lane)
	kept := filepath.Join(lane, "keep-me.txt")
	if err := os.WriteFile(kept, []byte("persisted child work\n"), 0o644); err != nil {
		t.Fatalf("write lane work: %v", err)
	}
	base := r.s.Meta()
	saveColdRestorableChild(t, r.stateDir, base, childID, r.s.id, "child native lane", lane, 1)
	descriptor := delegatestore.Descriptor{
		ChildSessionID:    childID,
		TranscriptRef:     bucketref.RefFor("", childID),
		OwnerSessionID:    r.s.id,
		VisibleSessionID:  r.s.id,
		Task:              "child native lane",
		AgentType:         "default",
		ResolvedProfileID: "openai",
		ResolvedModel:     "gpt-5.2",
		ToolNameCeiling:   []string{"communicate", "write_file"},
		WorkingDir:        r.mainRoot,
		LocalEnvPolicy:    localEnvPolicyName(r.s.currentEnv()),
		Config:            base.Config.Clone(),
		Resumable:         true,
	}

	sub, restored, err := (delegateRuntime{owner: r.s}).restoreIdle(delegateStartCommit{
		lease:      delegateLease{delegateID: childID, generation: 1},
		ctx:        context.Background(),
		descriptor: descriptor,
	})
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	if !restored || sub == nil || sub.sess == nil {
		t.Fatalf("restoreIdle = sub=%v restored=%t, want a restored child", sub, restored)
	}
	t.Cleanup(sub.sess.discardRestoredCandidate)
	if got := sub.sess.currentEnv().WorkingDirectory(); got != lane {
		t.Fatalf("restored child cwd = %q, want %s", got, lane)
	}
	if got, err := os.ReadFile(kept); err != nil || string(got) != "persisted child work\n" {
		t.Fatalf("restored child work = %q err=%v", got, err)
	}
	if _, locked, reason := r.laneLocked(t, lane); !locked || reason != worktree.FormatSessionMarker(childID) {
		t.Fatalf("restored child lock = locked=%t reason=%q, want its session marker", locked, reason)
	}
}

func TestRestoreDelegateEnvironmentFor_WorktreePathGetsOwnedClone(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	res, err := sr.wt().create(t, map[string]any{"name": "child-lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	lane := res["path"].(string)
	parent := newSession(t, withDir(sr.mainRoot))
	meta := sr.wt().s.Meta()
	if meta.WorktreePath != lane {
		t.Fatalf("child meta path = %q, want %s", meta.WorktreePath, lane)
	}
	meta.ParentSessionID = "01PARENTSESSION00000000010"
	descriptor := delegatestore.Descriptor{
		ChildSessionID: meta.ID,
		WorkingDir:     sr.mainRoot,
		LocalEnvPolicy: localEnvPolicyName(parent.currentEnv()),
	}

	env, wantDir, ownsFresh, err := parent.restoreDelegateEnvironmentFor(descriptor, meta, nil)
	if err != nil {
		t.Fatalf("restoreDelegateEnvironmentFor: %v", err)
	}
	if wantDir != sr.mainRoot {
		t.Fatalf("restore directory = %q, want %s", wantDir, sr.mainRoot)
	}
	if env == parent.currentEnv() {
		t.Fatal("a child with a persisted worktree reused the parent's environment")
	}
	if env.WorkingDirectory() != sr.mainRoot {
		t.Fatalf("child env cwd = %q, want %q", env.WorkingDirectory(), sr.mainRoot)
	}
	if !ownsFresh {
		t.Fatal("a child with a persisted worktree did not get an owned environment")
	}
	t.Cleanup(func() { endEnvironmentScratch(env) })
}

// Removing the blanket child refusal must not let a child enter a lane its
// parent owns: the delegate marker classifies Foreign, so restore lands at the
// child's own restore root and the parent's lane keeps its lock.
func TestResumeWorktreeReentry_ChildInParentOwnedLaneLandsAtRestoreRoot(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	res, err := sr.wt().create(t, map[string]any{"name": "parent-lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	lane := res["path"].(string)
	parentID := "01PARENTSESSION00000000012"
	parentMarker := worktree.FormatDelegateMarker("dlg_01PARENTOWNEDLANE0000000", parentID)
	sr.setLaneLock(t, lane, parentMarker)
	meta := schema.SessionMeta{
		ID:                  "01CHILDINPARENTOWNEDLANE01",
		ParentSessionID:     parentID,
		IsSubagent:          true,
		WorktreePath:        lane,
		WorktreeManaged:     true,
		WorktreeRestoreRoot: sr.mainRoot,
	}
	cfg := sr.restoreConfig()
	cfg.spawn.parentSessionID = parentID

	sess, err := sr.restoreSessionOn(execenv.NewLocalExecutionEnvironment(sr.mainRoot), meta, cfg)
	if err != nil {
		t.Fatalf("restore child: %v", err)
	}
	t.Cleanup(sess.Close)
	if got := sess.currentEnv().WorkingDirectory(); got != sr.mainRoot {
		t.Fatalf("restored child cwd = %q, want its restore root %s", got, sr.mainRoot)
	}
	if got := sess.Meta().WorktreePath; got != "" {
		t.Fatalf("restored child recorded occupancy of the parent's lane %q, want none", got)
	}
	if !anyContainsAll(warningMessages(sess), parentMarker) {
		t.Fatalf("restored child warnings do not name the parent's lock marker %q", parentMarker)
	}
	if _, locked, reason := sr.laneLocked(t, lane); !locked || reason != parentMarker {
		t.Fatalf("parent lane lock = locked=%t reason=%q, want %q", locked, reason, parentMarker)
	}
}

func TestChildCreatedLaneCreatePauseRestorePreservesWork(t *testing.T) {
	cfg := worktreeTestSessionConfig()
	cfg.spawn.parentSessionID = "01PARENTSESSION00000000011"
	cfg.spawn.depth = 1
	cfg.spawn.delegationAllowance = 1
	sr := newScriptedLaneRepoWithConfig(t, cfg)
	r := sr.wt()
	res, err := r.create(t, map[string]any{"name": "child-lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	lane := res["path"].(string)
	kept := filepath.Join(lane, "keep-me.txt")
	if err := os.WriteFile(kept, []byte("work preserved\n"), 0o644); err != nil {
		t.Fatalf("write lane work: %v", err)
	}
	meta := r.s.Meta()
	if !meta.IsSubagent || meta.WorktreePath != lane {
		t.Fatalf("child meta = subagent=%t path=%q, want subagent at %s", meta.IsSubagent, meta.WorktreePath, lane)
	}
	// The completed create tool round autosaves the lane fields; persist them
	// through that same path before the pause.
	if err := r.s.saveMeta(); err != nil {
		t.Fatalf("autosave child meta: %v", err)
	}
	registered := r.s.reg.RegisteredNames()
	toolCeiling := make([]string, 0, len(registered))
	for name := range registered {
		toolCeiling = append(toolCeiling, name)
	}
	if err := r.s.releaseChildRuntimeForRetirement(context.Background()); err != nil {
		t.Fatalf("pause child runtime: %v", err)
	}

	// delegate_send reads back the durable meta the create autosave wrote, then
	// restores from the child's persisted transcript.
	saved, err := schema.LoadSessionMeta(sr.stateDir, meta.ID)
	if err != nil {
		t.Fatalf("load saved child meta: %v", err)
	}
	if saved.WorktreePath != lane || !saved.WorktreeManaged {
		t.Fatalf("saved child meta = path %q managed=%t, want %s managed", saved.WorktreePath, saved.WorktreeManaged, lane)
	}
	parentCfg := worktreeTestSessionConfig()
	parentCfg.StateDir = sr.stateDir
	parentCfg.testOnly.worktreeGitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
		return sr.git.run
	}
	parent := newSession(t, withDir(sr.mainRoot), withConfig(parentCfg))
	descriptor := delegatestore.Descriptor{
		ChildSessionID:    meta.ID,
		TranscriptRef:     bucketref.RefFor("", meta.ID),
		OwnerSessionID:    parent.id,
		ResolvedProfileID: "openai",
		ResolvedModel:     "gpt-5.2",
		WorkingDir:        sr.mainRoot,
		LocalEnvPolicy:    localEnvPolicyName(parent.currentEnv()),
		ToolNameCeiling:   toolCeiling,
		Config:            meta.Config.Clone(),
		Resumable:         true,
	}
	sub, restored, err := (delegateRuntime{owner: parent}).restoreIdle(delegateStartCommit{
		lease:      delegateLease{delegateID: meta.ID, generation: 1},
		ctx:        context.Background(),
		descriptor: descriptor,
	})
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	if !restored || sub == nil || sub.sess == nil {
		t.Fatalf("restoreIdle = sub=%v restored=%t, want a restored child", sub, restored)
	}
	t.Cleanup(sub.sess.discardRestoredCandidate)
	if got := sub.sess.currentEnv().WorkingDirectory(); got != lane {
		t.Fatalf("restored child cwd = %q, want %s (meta path %q, warnings %v)", got, lane, sub.sess.Meta().WorktreePath, warningMessages(sub.sess))
	}
	if got, err := os.ReadFile(kept); err != nil || string(got) != "work preserved\n" {
		t.Fatalf("preserved lane work = %q err=%v", got, err)
	}
	if _, locked, reason := sr.laneLocked(t, lane); !locked || reason != worktree.FormatSessionMarker(meta.ID) {
		t.Fatalf("restored child lock = locked=%t reason=%q, want its session marker", locked, reason)
	}
}

// listedLane returns list's managed entry for name.
func (r *wtRepo) listedLane(t *testing.T, name string) (WorktreeListEntry, bool) {
	t.Helper()
	res, err := r.s.worktreeRuntime().List(context.Background())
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
	if res, err := r.s.worktreeRuntime().SwitchByName(ctx, name); err != nil || res.Path != path {
		t.Fatalf("switch by name = %+v, %v, want path %s", res, err, path)
	}
	if !r.porcelainEntry(t, path).Locked {
		t.Fatalf("switch by name left %s unlocked", path)
	}
	if _, err := r.s.worktreeRuntime().ExitOp(ctx, r.s.recordLandedWorktree); err != nil {
		t.Fatalf("exit: %v", err)
	}
	if _, err := r.s.worktreeRuntime().SwitchByPath(ctx, path); err != nil {
		t.Fatalf("switch by path: %v", err)
	}
	if !r.porcelainEntry(t, path).Locked {
		t.Fatalf("switch by path left %s unlocked", path)
	}
	if _, err := r.s.worktreeRuntime().ExitOp(ctx, r.s.recordLandedWorktree); err != nil {
		t.Fatalf("exit: %v", err)
	}
	restored := r.restoreWorktreeSession(t, schema.SessionMeta{
		ID: r.s.id, WorktreePath: path, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot,
	}, r.mainRoot)
	if got := restored.currentEnv().WorkingDirectory(); got != path {
		t.Fatalf("resumed in %s, want %s", got, path)
	}
	if _, err := restored.worktreeRuntime().ExitOp(ctx, restored.recordLandedWorktree); err != nil {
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
	res, err := r.s.worktreeRuntime().Create(context.Background(), name, "")
	if err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	if _, err := r.s.worktreeRuntime().ExitOp(context.Background(), r.s.recordLandedWorktree); err != nil {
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

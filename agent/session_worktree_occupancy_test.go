package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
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
			_, err := r.s.worktreeSweep(ctx, 0)
			return err
		}, false},
		{"close", seedDelegateLane, func(r *wtRepo, _ string) error {
			r.s.disposeDelegateLanesAtClose(ctx)
			return nil
		}, false},
		{"sweep", seedAgedForeignLane, func(r *wtRepo, _ string) error {
			r.s.runLaneResidueSweep(ctx)
			return nil
		}, false},
		// A delegate whose start failed can be taken back long after its lane was cut.
		{"rollback", seedDelegateLane, func(r *wtRepo, id string) error {
			project := r.s.worktreeStateSnapshot().Project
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

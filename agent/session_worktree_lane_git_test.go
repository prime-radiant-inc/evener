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

				res, err := r.s.worktreeList(ctx, 0, 0)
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

	res, err := r.s.worktreeSweep(context.Background(), 0)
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
			if _, err := r.s.worktreeSwitchByName(ctx, "work"); err != nil {
				t.Fatalf("switch: %v", err)
			}
			_, err := r.s.worktreeCreate(ctx, "next", "")
			return err
		},
		"isolated delegate after a resume": func(t *testing.T, r *wtRepo) error {
			if _, err := r.s.worktreeSwitchByName(ctx, "work"); err != nil {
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
			res, err := inside.s.worktreeCreate(context.Background(), "next", "")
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

	if _, err := inside.s.worktreeCreate(ctx, "next", ""); !errors.Is(err, worktree.ErrNotInWorktree) {
		t.Errorf("create: %v, want %v", err, worktree.ErrNotInWorktree)
	}
	wtGit(t, moved, "worktree", "repair")
	if _, err := inside.s.worktreeCreate(ctx, "next", ""); err != nil {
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
	if _, err := r.s.worktreeSweep(context.Background(), 0); err != nil {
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

			if _, err := r.s.worktreeSweep(context.Background(), 0); err != nil {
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

package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
)

// A lane inside the checkout sits where a command can write, so a record beside
// it says nothing. Without one in the state directory the lane is not this
// session's to unlock or delete, and nothing can be said about it.
func TestDelegateLaneWithoutARecordInTheStateDirIsLeftAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, op := range map[string]func(t *testing.T, r *wtRepo, id, lane string){
		"dispose": func(t *testing.T, r *wtRepo, id, _ string) {
			if res, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{Force: true, ForceDirty: true}); err == nil {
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
				if !worktree.CheckoutPresent(lane) || !r.branchExists(t, id) {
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
				id, lane := seedUnlockedDelegateLane(t, r)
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
	if _, sc, err := worktree.LaneRecord(s.currentStateDir(), "lane", lane); !os.IsNotExist(err) {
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
	if _, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{}); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	writeRecordBeside(t, lane, worktree.Sidecar{
		Name: id, Path: lane, Branch: "victim", BaseSHA: other.head, DelegateID: id, OriginalRoot: other.mainRoot,
	})
	if _, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{Force: true, ForceDirty: true}); err != nil {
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
	if _, err := r.s.worktreeDispose(context.Background(), id, worktree.DisposeOptions{}); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	assertNoDelegateLane(t, r, id, lane)
}

// REAL git: a removed delegate lane's record keeps the branch it left disposable,
// and says nothing about a worktree added in its place since.
func TestRemovedDelegateLanesRecordDoesNotClaimItsPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, op := range map[string]func(t *testing.T, r *wtRepo, id string){
		"dispose": func(t *testing.T, r *wtRepo, id string) {
			if res, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{Force: true, ForceDirty: true}); err == nil {
				t.Errorf("dispose = %+v, want a refusal", res)
			}
		},
		"close":  func(_ *testing.T, r *wtRepo, _ string) { r.s.disposeDelegateLanesAtClose(ctx) },
		"resume": func(_ *testing.T, r *wtRepo, _ string) { r.s.resumeReLockOwnLanes() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			id, lane := seedUnlockedDelegateLane(t, r)
			r.launchIn(t, r.mainRoot).removeAndAddByHand(t, id, lane)

			op(t, r, id)

			if r.porcelainEntry(t, lane).Locked {
				t.Error("the worktree was locked")
			}
			if !worktree.CheckoutPresent(lane) || !r.branchExists(t, id) {
				t.Error("the worktree or its branch was deleted")
			}
		})
	}
	t.Run("nothing in its place", func(t *testing.T) {
		t.Parallel()
		r := newWorktreeRepo(t)
		id, lane := seedUnlockedDelegateLane(t, r)
		if _, err := r.launchIn(t, r.mainRoot).s.worktreeRemove(ctx, id, false, false, false); err != nil {
			t.Fatalf("remove: %v", err)
		}
		if _, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{}); err != nil {
			t.Fatalf("dispose: %v", err)
		}
		assertNoDelegateLane(t, r, id, lane)
	})
}

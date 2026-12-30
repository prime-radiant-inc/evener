package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
)

// armCloseDuringSwap begins the session's close between the next environment
// swap's scratch move and its install, so the swap is refused and its caller
// has to undo the git changes it already made. before, when non-nil, runs in
// that window first (a test cancels the request context there, as the close's
// own cancel does). The returned channel closes when that close has finished,
// which every caller waits for before asserting.
//
// The window ends once the close has set `closing` and passed its dispose and
// sweep joins — not once the close has finished. Close waits for an admitted
// swap before it cleans the environment (swapEnvAndRefresh), so a hook holding
// the swap until the close returned would hold it for the whole close budget
// and then trip that join's give-up warning.
func armCloseDuringSwap(r *wtRepo, before func()) <-chan struct{} {
	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	r.s.cfg.testOnly.closeAfterDisposeSweepJoin = func() { close(closeBegun) }
	r.s.cfg.testOnly.swapEnvAfterAdopt = func(context.Context) {
		if before != nil {
			before()
		}
		go func() {
			defer close(closeDone)
			r.s.Close()
		}()
		<-closeBegun
	}
	return closeDone
}

// contextBoundScriptedGit makes r's scripted git honor the context each runner
// is built with, the way the real runner does: a runner bound to a cancelled
// request context fails every command.
func contextBoundScriptedGit(sr *scriptedLaneRepo) {
	sr.s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, _ execenv.ExecutionEnvironment) worktree.GitRunner {
		return func(args ...string) (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			return sr.git.run(args...)
		}
	}
}

// createLaneExpectations resolves where a create of name puts its lane and its
// sidecar, so a refusal test can assert both are gone.
func createLaneExpectations(t *testing.T, r *wtRepo, name string) (path, sidecar string) {
	t.Helper()
	st := r.s.worktreeStateSnapshot()
	if err := st.resolutionError("create"); err != nil {
		t.Fatalf("worktree state: %v", err)
	}
	projectDir := filepath.Join(st.recordsRoot, st.project.ID)
	return filepath.Join(projectDir, filepath.FromSlash(name)), filepath.Join(worktree.MetaDir(projectDir), worktree.EncodeSidecarName(name)+".json")
}

// assertLaneRolledBack checks that nothing of a create of name remains: no
// registry entry, no branch, no sidecar, no recorded occupancy.
func assertLaneRolledBack(t *testing.T, sr *scriptedLaneRepo, r *wtRepo, name, path, sidecar string) {
	t.Helper()
	if sr.lanePresent(path) {
		_, locked, reason := sr.laneLocked(t, path)
		t.Errorf("lane %s is still registered (locked=%v %q), want it removed", path, locked, reason)
	}
	if sr.branchExists(t, name) {
		t.Errorf("branch %q was left behind", name)
	}
	if _, statErr := os.Stat(sidecar); statErr == nil {
		t.Errorf("sidecar %s was left behind", sidecar)
	}
	if got := r.s.Meta().WorktreePath; got != "" {
		t.Errorf("occupancy %q was recorded, want none", got)
	}
}

// A create refused mid-swap has already added and locked the new lane and
// written its sidecar; it has to take all of that back, or the session leaves
// an orphaned, permanently locked worktree behind. A nested name puts the lane
// under a subdirectory while its sidecar stays in the project's own metadata
// dir, so the rollback must use the dir the create wrote to, not one derived
// from the lane path.
func TestWorktreeCreate_RefusedMidSwapLeavesNoLaneBehind(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"lane", "sub/lane"} {
		t.Run(name, func(t *testing.T) {
			sr := newScriptedLaneRepo(t)
			r := sr.wt()
			path, sidecar := createLaneExpectations(t, r, name)
			closeDone := armCloseDuringSwap(r, nil)

			_, err := r.create(t, map[string]any{"name": name})
			<-closeDone

			if err == nil {
				t.Fatal("create succeeded while the session closed under its swap, want a refusal")
			}
			assertLaneRolledBack(t, sr, r, name, path, sidecar)
		})
	}
}

// The close that refuses the swap also cancels the request context the op's
// git runner is bound to, so a rollback through that runner fails silently.
// The rollback has to run on an independent, bounded control context.
func TestWorktreeCreate_RefusedMidSwapRollsBackOnACancelledRequestContext(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	contextBoundScriptedGit(sr)
	path, sidecar := createLaneExpectations(t, r, "lane")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	closeDone := armCloseDuringSwap(r, cancel)

	_, err := r.s.worktreeCreate(ctx, "lane", "")
	<-closeDone

	if err == nil {
		t.Fatal("create succeeded while the session closed under its swap, want a refusal")
	}
	assertLaneRolledBack(t, sr, r, "lane", path, sidecar)
}

// Any failure after the create core succeeded leaves the same lane, branch,
// and sidecar behind as the refusal does, so every one of them rolls back.
func TestWorktreeCreate_FailureAfterTheCoreRollsBack(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	path, sidecar := createLaneExpectations(t, r, "lane")
	boom := errors.New("injected enter failure")
	installWorktreeSeams(t, r.s, worktreeTestSeams{enterWorktree: func(string, bool) error { return boom }})

	_, err := r.s.worktreeCreate(context.Background(), "lane", "")

	if !errors.Is(err, boom) {
		t.Fatalf("create error = %v, want the injected %v", err, boom)
	}
	assertLaneRolledBack(t, sr, r, "lane", path, sidecar)
}

// The refused create's rollback runs AFTER the swap has left the close fence,
// on a control runner of its own. Its git forks on the same process table the
// session's close reaps, so the close has to wait for the rollback too, not
// just for the swap: walk past it and the environment is torn down mid-rollback,
// leaving behind the very lane the rollback was removing.
func TestWorktreeCreate_CloseWaitsForTheRefusedCreateRollback(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	path, sidecar := createLaneExpectations(t, r, "lane")

	cleanupObserved := make(chan struct{})
	var cleanupDuringRollback, holding atomic.Bool
	r.s.cfg.testOnly.envCleanupObserved = func(execenv.ExecutionEnvironment) { close(cleanupObserved) }
	closeAwaiting := observeCloseAwaitingEnvWork(r.s)
	rollbackHeld := make(chan struct{})

	// Hold the rollback at its first command — the lane unlock — and watch for
	// the close reaching environment cleanup while it is held. The wait happens
	// BEFORE the scripted double is entered, so it never blocks the close's own
	// git behind it.
	base := r.s.cfg.testOnly.worktreeGitRunner
	r.s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		inner := base(ctx, env)
		return func(args ...string) (string, error) {
			if len(args) == 3 && args[0] == "worktree" && args[1] == "unlock" && args[2] == path &&
				holding.CompareAndSwap(false, true) {
				close(rollbackHeld)
				if closeWalkedPastHeldWork(t, closeAwaiting, cleanupObserved) {
					cleanupDuringRollback.Store(true)
				}
			}
			return inner(args...)
		}
	}

	closeDone := armCloseDuringSwap(r, nil)
	// The swap is refused as soon as the close begins, and the rollback only
	// starts after it. Hold the close short of its environment-work join until
	// the rollback's git is held, so the join it then arrives at can only be
	// blocked by an admission that covers the rollback.
	armedCloseBegun := r.s.cfg.testOnly.closeAfterDisposeSweepJoin
	r.s.cfg.testOnly.closeAfterDisposeSweepJoin = func() {
		armedCloseBegun()
		awaitCloseFenceSignal(t, rollbackHeld, "the refused create holding its rollback")
	}

	_, err := r.create(t, map[string]any{"name": "lane"})
	<-closeDone

	if err == nil {
		t.Fatal("create succeeded while the session closed under its swap, want a refusal")
	}
	if !holding.Load() {
		t.Fatal("the rollback never ran its lane unlock; the test observed nothing")
	}
	if cleanupDuringRollback.Load() {
		t.Error("the close cleaned the session's environment while the refused create's rollback was still running")
	}
	assertLaneRolledBack(t, sr, r, "lane", path, sidecar)
}

// A create's admission spans the whole operation, so it is named for the
// operation; once the rollback starts, the name has to follow. Without that
// rename a close whose budget expires mid-rollback names the create rather
// than the cleanup that is actually running on the environment it is about to
// reap — pointing whoever reads the warning at the wrong thing.
func TestWorktreeCreate_FenceWarningNamesTheRollbackOnceItHasStarted(t *testing.T) {
	budget := shortenCloseCascadeBudget(t, 200*time.Millisecond)
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	path, _ := createLaneExpectations(t, r, "lane")
	warnings := collectWarningsUntilClosed(r.s)

	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	rollbackStarted := make(chan struct{})
	var holding atomic.Bool

	// The rollback's lane unlock runs after the admission has been relabelled.
	// Signal from there, then hold past the whole budget so the fence gives up
	// while the rollback is the thing in flight.
	base := r.s.cfg.testOnly.worktreeGitRunner
	r.s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		inner := base(ctx, env)
		return func(args ...string) (string, error) {
			if len(args) == 3 && args[0] == "worktree" && args[1] == "unlock" && args[2] == path &&
				holding.CompareAndSwap(false, true) {
				close(rollbackStarted)
				time.Sleep(2 * budget)
			}
			return inner(args...)
		}
	}
	// Not armCloseDuringSwap: the close is held at its dispose/sweep join until
	// the rollback is under way, so it cannot reach the fence before the rename
	// it is meant to observe.
	r.s.cfg.testOnly.closeAfterDisposeSweepJoin = func() {
		close(closeBegun)
		<-rollbackStarted
	}
	r.s.cfg.testOnly.swapEnvAfterAdopt = func(context.Context) {
		go func() {
			defer close(closeDone)
			r.s.Close()
		}()
		<-closeBegun
	}

	_, err := r.create(t, map[string]any{"name": "lane"})
	<-closeDone

	if err == nil {
		t.Fatal("create succeeded while the session closed under its swap, want a refusal")
	}
	if !holding.Load() {
		t.Fatal("the rollback never ran its lane unlock; the test observed nothing")
	}
	found := fenceWarnings(<-warnings)
	if len(found) != 1 {
		t.Fatalf("fence warnings = %q, want exactly one naming the rollback the close walked past", found)
	}
	if want := "create rollback for " + path; !strings.Contains(found[0], want) {
		t.Errorf("fence warning %q does not say %q: the admission kept its operation label through the rollback", found[0], want)
	}
}

// REAL git: a create whose `git worktree add` fails takes back only what that add
// registered. A worktree that was at the path already stays, with its lock, its
// branch and its uncommitted work.
func TestFailedCreateKeepsAWorktreeItDidNotAdd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	inCheckout := filepath.Join(".evener", "worktrees")
	occupy := func(t *testing.T, r *wtRepo) string {
		res, err := r.s.worktreeCreate(ctx, "same", "")
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		r.writeUntracked(t, res.Path)
		return res.Path
	}
	for name, setUp := range map[string]func(t *testing.T, r *wtRepo) (lane func() string, owner *wtRepo){
		// Sessions with separate state directories do not see each other's records.
		"another session's, added in the meantime": func(t *testing.T, r *wtRepo) (func() string, *wtRepo) {
			other := r.launchIn(t, r.mainRoot)
			other.stateDir = packageFixtureTempDir(t, "worktree-other-state-*")
			other.s.stateDir, other.s.cfg.StateDir, other.s.cfg.WorktreeDir = other.stateDir, other.stateDir, inCheckout
			var lane string
			r.s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
				git := worktree.NewGitRunner(ctx, env)
				return func(args ...string) (string, error) {
					if lane == "" && len(args) > 1 && args[0] == "worktree" && args[1] == "add" {
						lane = occupy(t, other)
					}
					return git(args...)
				}
			}
			return func() string { return lane }, other
		},
		"its own, that lost its record": func(t *testing.T, r *wtRepo) (func() string, *wtRepo) {
			lane := occupy(t, r)
			wtGit(t, lane, "branch", "-m", "renamed")
			if err := worktree.DeleteSidecar(r.metaDir(t, r.mainRoot), "same"); err != nil {
				t.Fatalf("delete the record: %v", err)
			}
			return func() string { return lane }, r
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			r.s.cfg.WorktreeDir = inCheckout
			lane, owner := setUp(t, r)

			if res, err := r.s.worktreeCreate(ctx, "same", ""); err == nil {
				t.Fatalf("created %s over a worktree", res.Path)
			}

			if entry := r.porcelainEntry(t, lane()); entry.LockReason != worktree.FormatSessionMarker(owner.s.id) {
				t.Errorf("entry = %+v, want it locked by its owner", entry)
			}
			if out := wtGit(t, lane(), "status", "--porcelain"); out == "" {
				t.Error("the uncommitted work is gone")
			}
			if _, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), "same"); !os.IsNotExist(err) {
				t.Errorf("the failed create left a record (err %v)", err)
			}
		})
	}
}

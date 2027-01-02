package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/internal/testwait"
)

// sandboxedLaneClosePassBudget outlasts the test binary's own timeout, which is
// the one bound on a cleanup in these tests.
const sandboxedLaneClosePassBudget = time.Hour

// newSandboxedWorktreeRepo is a workspace-write session under real bwrap. The
// state root sits under outside, in /var/tmp: beyond the main checkout and the
// private /tmp the sandbox mounts, so the sandbox cannot write its lanes.
//
// A test that uses this fixture, directly or through newCheckoutLanesRepo with
// sandboxed set, runs as a serial top-level test (no t.Parallel), because the
// fixture changes the process-wide close pass budget. That budget reaches every
// subtest of the test running at the same time, sandboxed or not; none of them
// expects a cleanup to be cut off by it.
func newSandboxedWorktreeRepo(t *testing.T) (r *wtRepo, outside string) {
	t.Helper()
	// A lane cleanup must finish inside the close pass's wall-clock budget,
	// and under real bwrap each of its git commands is a sandboxed process
	// whose cost follows the host's load: about a fifth of a second on a
	// quiet host and several times that on a busy one, enough for a cleanup
	// to outrun the budget and report residue it was never meant to leave.
	// These tests prove what a cleanup does, not how fast the host is, so the
	// budget cannot end one here. The budget itself is tested where it is the
	// subject (session_worktree_close_test.go).
	t.Cleanup(SetLaneClosePassBudget(sandboxedLaneClosePassBudget))
	outside, err := os.MkdirTemp("/var/tmp", "evener-worktree-sandbox-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	// Registered before the session's own cleanup, so it runs after that: a
	// session saves its state when it closes.
	t.Cleanup(func() {
		if err := os.RemoveAll(outside); err != nil {
			t.Errorf("remove the state root: %v", err)
		}
	})
	if outside, err = filepath.EvalSymlinks(outside); err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	r = newWorktreeRepo(t)
	stateDir := filepath.Join(outside, "evener", "projects", "sandboxed")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	r.s.stateDir, r.s.cfg.StateDir, r.s.delegateController.stateDir, r.stateDir = stateDir, stateDir, stateDir, stateDir

	r.setEnv(r.sandboxed(t, sandbox.ModeWorkspaceWrite, r.mainRoot))
	return r, outside
}

// sandboxed returns an environment at dir under real bwrap in mode.
func (r *wtRepo) sandboxed(t *testing.T, mode sandbox.Mode, dir string) *execenv.LocalExecutionEnvironment {
	t.Helper()
	facts := sharedHostProber{}.Probe()
	facts.Home = t.TempDir()
	facts.SessionStateDir = r.stateDir
	facts.EvenerStateRoots = []string{filepath.Dir(filepath.Dir(r.stateDir))}
	network := true
	policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode, Network: &network}, facts, dir)
	if err != nil {
		sandboxtest.SkipWithoutBwrap(t, "host cannot enforce %s: %v", mode, err)
	}
	env := execenv.NewLocalExecutionEnvironment(dir)
	if err := env.EnableSandbox(&policy); err != nil {
		sandboxtest.SkipWithoutBwrap(t, "host cannot provision the sandbox: %v", err)
	}
	t.Cleanup(func() { _ = env.DisposeSessionScratch() })
	return env
}

func (r *wtRepo) setEnv(env *execenv.LocalExecutionEnvironment) {
	r.s.mu.Lock()
	r.s.env = env
	r.s.mu.Unlock()
}

// REAL bwrap: the claim is what the kernel lets the lifecycle's git write.
func TestSandboxedSessionCreatesWorktreesOutsideTheCheckout(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	r, outside := newSandboxedWorktreeRepo(t)

	// Evener's git runs no hooks, but a checkout filter the repository
	// configures still runs under the create's grant. This one reaches for
	// another lane and for the directory the lanes share.
	sibling := r.createAndLeave(t, "sibling")
	intrusions := []string{filepath.Join(sibling, "intruder"), filepath.Join(filepath.Dir(sibling), "intruder")}
	wtGit(t, r.mainRoot, "config", "filter.probe.smudge", "touch ran-filter; touch '"+intrusions[0]+"' '"+intrusions[1]+"'; cat")
	if err := os.MkdirAll(filepath.Join(r.mainRoot, ".git", "info"), 0o755); err != nil {
		t.Fatalf("mkdir info: %v", err)
	}
	if err := os.WriteFile(filepath.Join(r.mainRoot, ".git", "info", "attributes"), []byte("* filter=probe\n"), 0o644); err != nil {
		t.Fatalf("write attributes: %v", err)
	}

	path := r.createAndLeave(t, "boxed")
	if _, err := os.Stat(filepath.Join(path, "ran-filter")); err != nil {
		t.Fatalf("the filter did not run in the new lane: %v", err)
	}
	for _, intrusion := range intrusions {
		if _, err := os.Stat(intrusion); !os.IsNotExist(err) {
			t.Fatalf("the filter wrote %s outside the new lane (stat err %v)", intrusion, err)
		}
	}

	// A symlink where the lane would go is refused, not granted.
	elsewhere := filepath.Join(outside, "elsewhere")
	if err := os.Mkdir(elsewhere, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(filepath.Dir(sibling), "linked")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if res, err := r.s.worktreeCreate(context.Background(), "linked", ""); err == nil {
		t.Fatalf("created %s through a symlink", res.Path)
	}
	if held, err := os.ReadDir(elsewhere); err != nil || len(held) != 0 {
		t.Fatalf("the symlink's target was written: %v (err %v)", held, err)
	}
	// So is one above the lane: the grant follows no link below the configured
	// directory.
	redirected := filepath.Join(outside, "redirected")
	if err := os.Mkdir(redirected, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(redirected, resolvedProjectID(t, r.s.currentEnv(), r.mainRoot))); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	r.s.cfg.WorktreeDir = redirected
	if res, err := r.s.worktreeCreate(context.Background(), "redirected", ""); err == nil {
		t.Fatalf("created %s through a symlink", res.Path)
	}
	if held, err := os.ReadDir(elsewhere); err != nil || len(held) != 0 {
		t.Fatalf("the symlink's target was written: %v (err %v)", held, err)
	}
	r.s.cfg.WorktreeDir = filepath.Join(outside, "custom")
	custom := r.createAndLeave(t, "custom")
	r.s.cfg.WorktreeDir = ""
	_, delegateLane, _ := r.seedStableIsolationLane(t)
	for _, lane := range []string{path, custom, delegateLane} {
		if _, err := os.Stat(filepath.Join(lane, ".git")); err != nil {
			t.Fatalf("lane is not on the host: %v", err)
		}
	}

	// A failed add leaves no empty lane behind.
	wtGit(t, r.mainRoot, "config", "filter.probe.smudge", "false")
	wtGit(t, r.mainRoot, "config", "filter.probe.required", "true")
	if res, err := r.s.worktreeCreate(context.Background(), "doomed", ""); err == nil {
		t.Fatalf("created %s despite a failing checkout filter", res.Path)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(sibling), "doomed")); !os.IsNotExist(err) {
		t.Fatalf("the failed create left its directory (stat err %v)", err)
	}
	wtGit(t, r.mainRoot, "config", "--remove-section", "filter.probe")

	if _, err := r.s.worktreeSwitchByName(context.Background(), "boxed"); err != nil {
		t.Fatalf("switch: %v", err)
	}
	res, err := r.s.currentEnv().ExecCommand(context.Background(), "git commit --allow-empty -m in-lane", 30000, "", nil)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("commit in the lane: exit %d err %v: %s", res.ExitCode, err, res.Stderr)
	}
}

// REAL bwrap: git worktree remove deletes the registry files it can before it
// reports the lane it cannot, so no operation may hand it a lane outside both
// the main checkout and Evener's trusted managed worktree directories (for
// example, a lane left under a previous custom worktree_dir).
func TestSandboxedSessionKeepsLanesItCannotWrite(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	ctx := context.Background()
	r, outside := newSandboxedWorktreeRepo(t)
	r.s.cfg.WorktreeDir = filepath.Join(outside, "old-worktrees")
	path := r.createAndLeave(t, "boxed")
	id, lane, _ := r.seedStableIsolationLane(t)
	r.s.cfg.WorktreeDir = ""

	intact := func(after, lanePath string) {
		t.Helper()
		r.porcelainEntry(t, lanePath)
		wtGit(t, lanePath, "status", "--porcelain")
		if t.Failed() {
			t.Fatalf("after %s: %s is no longer a working worktree", after, lanePath)
		}
	}
	resumable := func(after string) {
		t.Helper()
		intact(after, lane)
		state, err := r.s.delegateController.stableWorktreeSnapshotForOwner(r.s, id)
		if err != nil || !state.resumable {
			t.Fatalf("after %s: delegate resumable = %v (err %v), want true", after, state.resumable, err)
		}
	}

	if _, err := r.s.worktreeRemove(ctx, "boxed", false, false, true); err == nil {
		t.Fatal("removed a lane the sandbox cannot write")
	}
	intact("remove", path)
	if _, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{}); err == nil {
		t.Fatal("disposed a lane the sandbox cannot write")
	}
	resumable("dispose")

	if _, err := r.s.worktreeSweep(ctx, 0); err != nil {
		t.Fatalf("prune: %v", err)
	}
	intact("sweep", path)
	resumable("sweep")

	r.s.disposeDelegateLanesAtClose(ctx)
	resumable("close")
}

// REAL bwrap: a create that fails after git added the lane takes it back, though
// nothing else a sandboxed session does may remove a lane outside its checkout.
func TestSandboxedSessionRollsBackAFailedCreate(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	for _, delegate := range []bool{true, false} {
		t.Run(fmt.Sprintf("delegate=%v", delegate), func(t *testing.T) {
			t.Parallel()
			r, _ := newSandboxedWorktreeRepo(t)
			sibling := r.createAndLeave(t, "sibling")
			if err := os.WriteFile(filepath.Join(sibling, "kept"), nil, 0o644); err != nil {
				t.Fatalf("write kept: %v", err)
			}
			var name, lane string
			if delegate {
				name, lane, _ = r.seedStableIsolationLane(t)
				r.s.rollbackFreshDelegateWorktree(name, name, lane, r.s.worktreeStateSnapshot().Project)
			} else {
				name, lane = "nested/boxed", filepath.Join(filepath.Dir(sibling), "nested", "boxed")
				boom := errors.New("injected enter failure")
				installWorktreeSeams(t, r.s, worktreeTestSeams{enterWorktree: func(string, bool) error { return boom }})
				if _, err := r.s.worktreeCreate(context.Background(), name, ""); !errors.Is(err, boom) {
					t.Fatalf("create error = %v, want the injected one", err)
				}
			}
			assertNoDelegateLane(t, r, name, lane)
			r.assertOnlyRegistered(t, []string{sibling})
		})
	}
}

// REAL bwrap: stopping a create kills git before it can undo what it did, so
// evener looks for a worktree and takes it back. Otherwise the lane would be
// locked, with no record to remove or prune it by.
func TestSandboxedSessionTakesBackACancelledCreate(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	for _, inCheckout := range []bool{false, true} {
		t.Run(fmt.Sprintf("in checkout=%v", inCheckout), func(t *testing.T) {
			t.Parallel()
			r, _ := newSandboxedWorktreeRepo(t)
			if inCheckout {
				r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
			}
			sibling := r.createAndLeave(t, "sibling")
			if err := os.WriteFile(filepath.Join(sibling, "kept"), nil, 0o644); err != nil {
				t.Fatalf("write kept: %v", err)
			}
			started := filepath.Join(r.mainRoot, "started")
			if err := os.WriteFile(filepath.Join(r.mainRoot, ".gitattributes"), []byte("README filter=slow\n"), 0o644); err != nil {
				t.Fatalf("write .gitattributes: %v", err)
			}
			wtGit(t, r.mainRoot, "add", ".gitattributes")
			wtGit(t, r.mainRoot, "commit", "-m", "a slow checkout")
			wtGit(t, r.mainRoot, "config", "filter.slow.smudge", "touch "+started+"; sleep 60; cat")

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			created := make(chan error, 1)
			go func() {
				_, err := r.s.worktreeCreate(ctx, "boxed", "")
				created <- err
			}()
			testwait.Until(t, "the checkout to reach the slow filter", func() bool {
				_, err := os.Lstat(started)
				return err == nil
			})
			cancel()
			if err := <-created; err == nil {
				t.Fatal("the cancelled create succeeded")
			}

			assertNoDelegateLane(t, r, "boxed", filepath.Join(filepath.Dir(sibling), "boxed"))
			r.assertOnlyRegistered(t, []string{sibling})
			wtGit(t, r.mainRoot, "config", "--remove-section", "filter.slow")
			r.createAndLeave(t, "boxed")
		})
	}
}

//go:build linux

package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
)

// Under bubblewrap a session's commands see the worktree registry read-only,
// while evener's own worktree operations edit it through the control policy.

// shellIn reports whether script exited 0 in env.
func shellIn(t *testing.T, env execenv.ExecutionEnvironment, script string) bool {
	t.Helper()
	res, err := env.ExecCommand(context.Background(), script, 30_000, "", nil)
	t.Logf("%q: exit %d %v\n%s%s", script, res.ExitCode, err, res.Stdout, res.Stderr)
	return err == nil && res.ExitCode == 0
}

func (r *wtRepo) requireLock(t *testing.T, path string, want bool) {
	t.Helper()
	if registered, locked, reason := r.laneLocked(t, path); !registered || locked != want {
		t.Errorf("registered %v, locked %v (%q); want locked %v", registered, locked, reason, want)
	}
}

const commitInLane = "echo change > lane-file && git add lane-file && git commit -qm change"

func TestSandboxedSessionManagesWorktrees(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	r, _ := newSandboxedWorktreeRepo(t)
	main := r.s.currentEnv()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	lane := res["path"].(string)
	r.requireLock(t, lane, true)
	if !shellIn(t, r.s.currentEnv(), commitInLane) {
		t.Error("a command could not commit in the worktree the session created")
	}
	if shellIn(t, main, "git -C '"+lane+"' commit -q --allow-empty -m other") {
		t.Error("a command in the main checkout committed in another worktree")
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	r.requireLock(t, lane, false)
	if _, err := r.switchOp(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("switch: %v", err)
	}
	r.requireLock(t, lane, true)
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit after switch: %v", err)
	}
	stray := r.addUnmanagedWorktreeAt(t, filepath.Join(filepath.Dir(lane), "stray"), "stray")
	if _, err := r.adoptOp(t, map[string]any{"path": stray}); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	out, err := r.listOp(t)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if entries, ok := out["entries"].([]map[string]any); !ok || len(entries) != 2 {
		t.Errorf("list = %v, want both worktrees", out)
	}
}

// Every step works in both writable modes, from the main checkout and from a
// linked worktree, and a removed worktree leaves nothing in git's registry.
func TestSandboxedWorktreeLifecycle(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	ctx := context.Background()
	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted} {
		for _, linked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s linked=%v", mode, linked), func(t *testing.T) {
				t.Parallel()
				r, beyond := newSandboxedWorktreeRepo(t)
				base := r.addUnmanagedWorktreeAt(t, filepath.Join(beyond, "base"), "base")
				env := r.sandboxed(t, mode, r.mainRoot)
				creator := env
				if linked {
					env = r.sandboxed(t, mode, base)
					// Restricted git at the main checkout cannot read the linked
					// worktree a new one would start from.
					if mode != sandbox.ModeRestricted {
						creator = env
					}
				}
				create := func(name string) string {
					t.Helper()
					r.setEnv(creator)
					defer r.setEnv(env)
					return r.createAndLeave(t, name)
				}
				// The session switches to the lane, commits there and leaves.
				commit := func(name string) {
					t.Helper()
					if _, err := r.s.worktreeSwitchByName(ctx, name); err != nil {
						t.Fatalf("switch to %s: %v", name, err)
					}
					if !shellIn(t, r.s.currentEnv(), commitInLane) {
						t.Errorf("a command could not commit in %s", name)
					}
					if _, err := r.s.worktreeExit(ctx); err != nil {
						t.Fatalf("exit %s: %v", name, err)
					}
				}

				outside := create("outside")
				commit("outside")
				r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
				for _, keepBranch := range []bool{false, true} {
					name := fmt.Sprintf("removed-%v", keepBranch)
					create(name)
					commit(name)
					if _, err := r.s.worktreeRemove(ctx, name, true, false, !keepBranch); err != nil {
						t.Errorf("remove, keeping the branch %v: %v", keepBranch, err)
					}
					r.setEnv(creator)
					id, lane, _ := r.seedStableIsolationLane(t)
					r.setEnv(env)
					child := env.WithWorkingDirectory(lane)
					if !shellIn(t, child, commitInLane) {
						t.Error("the delegate could not commit in its worktree")
					}
					_ = child.DisposeSessionScratch()
					if _, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{Force: !keepBranch, KeepBranch: keepBranch}); err != nil {
						t.Errorf("dispose, keeping the branch %v: %v", keepBranch, err)
					}
					for _, branch := range []string{name, id} {
						if got := r.branchExists(t, branch); got != keepBranch {
							t.Errorf("branch %s exists = %v, want %v", branch, got, keepBranch)
						}
					}
				}

				kept := []string{base, outside}
				for _, path := range kept {
					if err := os.WriteFile(filepath.Join(path, "kept"), nil, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				r.assertOnlyRegistered(t, kept)
			})
		}
	}
}

func TestSandboxedDelegateCommitsInItsWorktreeAndTheParentMerges(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	r, _ := newSandboxedWorktreeRepo(t)
	id, lane, _ := r.seedStableIsolationLane(t)
	r.requireLock(t, lane, true)
	parent := r.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	child := parent.WithWorkingDirectory(lane)
	t.Cleanup(func() { _ = child.DisposeSessionScratch() })
	if !shellIn(t, child, commitInLane) {
		t.Fatal("the delegate could not commit in its worktree")
	}
	if !shellIn(t, parent, "git merge -q "+id+" && test -f lane-file") {
		t.Error("the parent could not merge the delegate's branch")
	}
	if _, err := r.unlockThroughTool(t, id); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	r.requireLock(t, lane, false)
}

func TestSandboxedSessionReleasesAndRetakesDelegateWorktrees(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	for name, release := range map[string]func(r *wtRepo, id, lane string){
		"close": func(r *wtRepo, _, _ string) { r.s.disposeDelegateLanesAtClose(context.Background()) },
		"close out of time": func(r *wtRepo, id, lane string) {
			local := r.s.currentEnv().(*execenv.LocalExecutionEnvironment)
			r.s.touchUnlockLaneTail(local, isolationLane{delegateID: id, path: lane})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _ := newSandboxedWorktreeRepo(t)
			id, lane, _ := r.seedStableIsolationLane(t)
			commitStableLaneChange(t, lane) // a changed lane is kept, and unlocked
			r.requireLock(t, lane, true)
			release(r, id, lane)
			r.requireLock(t, lane, false)
			r.s.resumeReLockOwnLanes()
			r.requireLock(t, lane, true)
		})
	}
}

func TestSandboxedSessionRetakesItsWorktreeWhenItStartsAgain(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	r, _ := newSandboxedWorktreeRepo(t)
	lane := r.addManagedWorktreeFixture(t, "lane")
	r.requireLock(t, lane, false)
	if err := r.s.resumeWorktreeReentry(schema.SessionMeta{
		ID: r.s.id, WorktreePath: lane, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot,
	}); err != nil {
		t.Fatalf("re-entry: %v", err)
	}
	r.requireLock(t, lane, true)

	r = newWorktreeRepo(t)
	lane = r.addManagedWorktreeFixture(t, "lane")
	r.setEnv(r.sandboxed(t, sandbox.ModeWorkspaceWrite, lane))
	r.s.applyInitInsideWorktreeLock()
	r.requireLock(t, lane, true)
}

// Git deletes a worktree's checkout before its registry entry, so a removal
// tried in a sandboxed command leaves the entry, which evener's prune clears from
// a sandboxed session or any other.
func TestSweepClearsWhatASandboxedWorktreeRemovalLeft(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	for _, sandboxed := range []bool{true, false} {
		t.Run(fmt.Sprintf("sandboxed=%v", sandboxed), func(t *testing.T) {
			t.Parallel()
			r, _ := newSandboxedWorktreeRepo(t)
			r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
			lane := r.createAndLeave(t, "lane")
			if shellIn(t, r.s.currentEnv(), "git worktree remove '"+lane+"'") {
				t.Fatal("a sandboxed command removed a registry entry")
			}
			if registered, _, _ := r.laneLocked(t, lane); !registered || r.lanePresent(lane) {
				t.Fatalf("registered %v, present %v; want the checkout gone and the entry left", registered, r.lanePresent(lane))
			}
			if !sandboxed {
				r.setEnv(execenv.NewLocalExecutionEnvironment(r.mainRoot))
			}
			if _, err := r.sweepOp(t); err != nil {
				t.Fatalf("prune: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(r.mainRoot, ".git", "worktrees", "lane")); !os.IsNotExist(err) {
				t.Errorf("prune left the registry entry: %v", err)
			}
		})
	}
}

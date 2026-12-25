package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
)

// An exit that cannot inspect or release the lane it leaves keeps the session in
// that lane with its lock, and succeeds once the fault clears.
func TestWorktreeExit_FailureKeepsSessionInLane(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		inject func(f *worktreeFaults, path string)
		clear  func(f *worktreeFaults, path string)
	}{
		{
			name:   "lock listing fails",
			inject: func(f *worktreeFaults, _ string) { f.listErr = errors.New("scripted exit list failure") },
			clear:  func(f *worktreeFaults, _ string) { f.listErr = nil },
		},
		{
			name:   "own lock cannot be released",
			inject: func(f *worktreeFaults, path string) { f.unlockErr[path] = errors.New("scripted exit unlock failure") },
			clear:  func(f *worktreeFaults, path string) { delete(f.unlockErr, path) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, faults := newWorktreeFaultSession(t)
			const name = "exit-failure"
			path := scriptedCreate(t, h, name)
			tc.inject(faults, path)

			if _, err := h.exec(map[string]any{"operation": "exit"}); err == nil {
				t.Fatal("exit succeeded")
			}
			h.requireCurrent(t, path, true)
			h.requireOwnLock(t, path)
			if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
				t.Fatalf("failed exit lost the sidecar: %v", err)
			}

			tc.clear(faults, path)
			h.exitToRoot(t)
			h.requireUnlocked(t, path)
		})
	}
}

// When the restore target cannot be relocked, neither exit nor remove loses the
// lane being left: its registry entry, branch and sidecar all stay, and the
// restore target is not left holding a lock it never took.
func TestWorktreeRestore_RelockFailureKeepsLeftLane(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"exit", "remove"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			h, faults := newWorktreeFaultSession(t)
			const alphaName, betaName = "restore-alpha", "restore-beta"
			alpha := scriptedCreate(t, h, alphaName)
			beta := scriptedCreate(t, h, betaName)
			if _, err := h.exec(map[string]any{"operation": "switch", "name": alphaName}); err != nil {
				t.Fatalf("switch to restore target: %v", err)
			}
			// The session's saved restore location is itself a managed lane.
			restoreEnv := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)
			h.s.mu.Lock()
			h.s.worktreeRestoreEnv = restoreEnv
			h.s.mu.Unlock()
			if _, err := h.exec(map[string]any{"operation": "switch", "name": betaName}); err != nil {
				t.Fatalf("switch away from restore target: %v", err)
			}
			faults.lockErr[alpha] = errors.New("scripted restore lock failure")

			args := map[string]any{"operation": op, "name": betaName, "delete_branch": true}
			if _, err := h.exec(args); err == nil {
				t.Fatalf("%s accepted a restore relock failure", op)
			}
			if h.git.entry(beta) == nil {
				t.Fatal("restore relock failure removed the lane being left")
			}
			if _, ok := h.git.branches[betaName]; !ok {
				t.Fatal("restore relock failure deleted the branch of the lane being left")
			}
			for _, name := range []string{alphaName, betaName} {
				sc, err := worktree.ReadSidecar(h.metaDir(), name)
				if err != nil {
					t.Fatalf("restore relock failure lost sidecar %q: %v", name, err)
				}
				if sc.WorktreeRemoved {
					t.Fatalf("restore relock failure marked sidecar %q removed", name)
				}
			}
			h.requireUnlocked(t, alpha)
		})
	}
}

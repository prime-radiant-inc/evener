package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
)

func (h *scriptedWorktreeSession) createExitedLane(t *testing.T, name string) string {
	t.Helper()
	path := scriptedCreate(t, h, name)
	h.exitToRoot(t)
	return path
}

// A lane still carrying this session's own marker (crash residue) is entered
// without a second lock command, and entering the lane already occupied changes
// nothing.
func TestWorktreeSwitch_AdoptsOwnMarkerWithoutRelocking(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	const name = "adopt"
	path := h.createExitedLane(t, name)
	h.setLock(path, worktree.FormatSessionMarker(h.s.id))
	callsBefore := len(h.git.calls)

	out, err := h.exec(map[string]any{"operation": "switch", "name": name})
	if err != nil || out["status"] != "switched" {
		t.Fatalf("switch adopting own lock = (%#v, %v)", out, err)
	}
	h.requireCurrent(t, path, true)
	h.requireOwnLock(t, path)
	for _, call := range h.git.calls[callsBefore:] {
		if scriptedArgs(call[:min(len(call), 2)], "worktree", "lock") {
			t.Fatalf("adopting an own marker ran %v", call)
		}
	}

	if out, err = h.exec(map[string]any{"operation": "switch", "name": name}); err != nil || out["status"] != "unchanged" {
		t.Fatalf("switch current no-op = (%#v, %v)", out, err)
	}
	h.requireCurrent(t, path, true)
	h.requireOwnLock(t, path)
}

// A switch that is refused leaves the session where it was and the target
// unlocked: nothing is entered and no lock is left behind.
func TestWorktreeSwitch_RefusalKeepsPriorState(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(h *scriptedWorktreeSession, f *worktreeFaults, path string)
	}{
		{"target lock command fails", func(_ *scriptedWorktreeSession, f *worktreeFaults, path string) {
			f.lockErr[path] = errors.New("scripted lock failure")
		}},
		{"target has no git pointer", func(h *scriptedWorktreeSession, _ *worktreeFaults, path string) {
			if err := os.Remove(filepath.Join(path, ".git")); err != nil {
				h.t.Fatalf("remove .git pointer: %v", err)
			}
		}},
		{"worktree listing fails", func(_ *scriptedWorktreeSession, f *worktreeFaults, _ string) {
			f.listErr = errors.New("scripted porcelain failure")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, faults := newWorktreeFaultSession(t)
			const name = "refused"
			path := h.createExitedLane(t, name)
			tc.setup(h, faults, path)

			if _, err := h.exec(map[string]any{"operation": "switch", "name": name}); err == nil {
				t.Fatal("refused switch succeeded")
			}
			h.requireAtRoot(t)
			h.requireUnlocked(t, path)
			if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
				t.Fatalf("refused switch lost the sidecar: %v", err)
			}
		})
	}
}

// Switching to the lane the session occupies is refused when that lane no
// longer carries the session's own lock.
func TestWorktreeSwitch_CurrentLaneWithoutOwnLockIsRefused(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		reason string
	}{
		{"unlocked", ""},
		{"foreign lock", "evener:foreign-current"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, _ := newWorktreeFaultSession(t)
			path := scriptedCreate(t, h, "current")
			h.setLock(path, tc.reason)

			if _, err := h.exec(map[string]any{"operation": "switch", "name": "current"}); err == nil {
				t.Fatal("switch to a current lane without the session's lock succeeded")
			}
			h.requireCurrent(t, path, true)
			h.requireForeignLock(t, path, tc.reason)
		})
	}
}

// A switch whose departure unlock fails stays in the lane it was in with that
// lane's lock, and hands back the lock it took on the target.
func TestWorktreeSwitch_FailedDepartureUnlockGivesTargetLockBack(t *testing.T) {
	t.Parallel()
	t.Run("managed target", func(t *testing.T) {
		t.Parallel()
		h, faults := newWorktreeFaultSession(t)
		alpha := scriptedCreate(t, h, "switch-alpha")
		beta := scriptedCreate(t, h, "switch-beta")
		faults.unlockErr[beta] = errors.New("scripted switch-away unlock failure")

		if _, err := h.exec(map[string]any{"operation": "switch", "name": "switch-alpha"}); err == nil {
			t.Fatal("switch accepted a failed old-lane unlock")
		}
		h.requireCurrent(t, beta, true)
		h.requireOwnLock(t, beta)
		h.requireUnlocked(t, alpha)
	})

	t.Run("external target", func(t *testing.T) {
		t.Parallel()
		h, faults := newWorktreeFaultSession(t)
		path := scriptedCreate(t, h, "switch-external")
		external := h.addExternal("external")
		faults.unlockErr[path] = errors.New("scripted external switch unlock failure")

		if _, err := h.exec(map[string]any{"operation": "switch", "path": external}); err == nil {
			t.Fatal("external switch accepted a failed old-lane unlock")
		}
		h.requireCurrent(t, path, true)
		h.requireOwnLock(t, path)
		h.requireUnlocked(t, external)
	})
}

// A switch to an unmanaged path whose enter fails leaves the session where it
// was, and the unmanaged lane is never locked.
func TestWorktreeSwitch_FailedEnterOfExternalPathKeepsPriorState(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	external := h.addExternal("enter-failure")
	installWorktreeSeams(t, h.s, worktreeTestSeams{enterWorktree: func(string, bool) error {
		return errors.New("scripted enter failure")
	}})

	if _, err := h.s.worktreeSwitchByPath(context.Background(), external); err == nil {
		t.Fatal("switch accepted a failed enter")
	}
	h.requireAtRoot(t)
	h.requireUnlocked(t, external)
}

// Switching by name outside a git repository is refused before any git command
// runs.
func TestWorktreeSwitch_OutsideRepositoryIsRefusedBeforeGit(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	if err := os.RemoveAll(filepath.Join(h.root, ".git")); err != nil {
		t.Fatalf("remove .git: %v", err)
	}

	if _, err := h.s.worktreeSwitchByName(context.Background(), "lane"); err == nil {
		t.Fatal("switch by name outside a repository succeeded")
	}
	if len(h.git.calls) != 0 {
		t.Fatalf("refused switch ran git: %v", h.git.calls)
	}
}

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

package agent

import (
	"context"
	"errors"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
)

// unrootableSandbox gives the session's environment an enforced sandbox policy
// that retained no resolve inputs, so re-rooting it anywhere fails closed.
func unrootableSandbox(h *scriptedWorktreeSession) *execenv.LocalExecutionEnvironment {
	local := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	local.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeWorkspaceWrite}
	return local
}

// When the control environment cannot be confined, whether because its sandbox
// cannot be re-rooted or because its control policy cannot be applied, every
// lifecycle operation is refused before any git command runs and nothing about
// the session changes.
func TestWorktreeControlEnv_UnconfinableControlRefusesEveryOperation(t *testing.T) {
	t.Parallel()
	causes := []struct {
		name         string
		breakControl func(h *scriptedWorktreeSession)
	}{
		{"sandbox cannot be re-rooted", func(h *scriptedWorktreeSession) { unrootableSandbox(h) }},
		{"control policy cannot be applied", func(h *scriptedWorktreeSession) {
			installWorktreeSeams(h.t, h.s, worktreeTestSeams{useControlPolicy: func(*execenv.LocalExecutionEnvironment, string) error {
				return errors.New("scripted control policy failure")
			}})
		}},
	}
	ctx := context.Background()
	operations := []struct {
		name string
		run  func(h *scriptedWorktreeSession) error
	}{
		{"control environment", func(h *scriptedWorktreeSession) error { _, err := h.s.worktreeControlEnv(h.root); return err }},
		{"create", func(h *scriptedWorktreeSession) error {
			active := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)
			_, err := h.s.worktreeCreateCore(ctx, active, "refused-create", "refused-create", "", worktree.EvCreate, "marker", "create", nil)
			return err
		}},
		{"switch by name", func(h *scriptedWorktreeSession) error { _, err := h.s.worktreeSwitchByName(ctx, "lane"); return err }},
		{"switch by path", func(h *scriptedWorktreeSession) error { _, err := h.s.worktreeSwitchByPath(ctx, h.root); return err }},
		{"remove", func(h *scriptedWorktreeSession) error {
			_, err := h.s.worktreeRemove(ctx, "lane", false, false, false)
			return err
		}},
		{"list", func(h *scriptedWorktreeSession) error { _, err := h.s.worktreeList(ctx); return err }},
		{"sweep", func(h *scriptedWorktreeSession) error { _, err := h.s.worktreeSweep(ctx, 0); return err }},
		{"exit", func(h *scriptedWorktreeSession) error {
			active := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)
			lane := h.managedPath("lane")
			h.s.mu.Lock()
			h.s.worktree.Reset(h.s.worktree.CurrentPath(), h.s.worktree.CurrentManaged(), active)
			h.s.worktree.SetCurrent(lane, h.s.worktree.CurrentManaged())
			h.s.mu.Unlock()
			_, err := h.s.worktreeExit(ctx)
			return err
		}},
	}
	for _, cause := range causes {
		for _, op := range operations {
			t.Run(cause.name+"/"+op.name, func(t *testing.T) {
				t.Parallel()
				h, _ := newWorktreeFaultSession(t)
				cause.breakControl(h)

				if err := op.run(h); err == nil {
					t.Fatal("operation ran with an unconfinable control environment")
				}
				if len(h.git.calls) != 0 {
					t.Fatalf("refused operation ran git: %v", h.git.calls)
				}
			})
		}
	}
}

// A control environment that cannot be confined also keeps a failed delegate
// create from running its rollback unscoped: the lane is left for an operator.
func TestWorktreeCreateDelegateLane_RollbackSkippedWhenControlCannotBeConfined(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	path, _, _, _, project, err := h.s.createDelegateWorktree(context.Background(), "delegate", "delegate")
	if err != nil {
		t.Fatalf("createDelegateWorktree: %v", err)
	}
	unrootableSandbox(h)
	callsBefore := len(h.git.calls)

	h.s.rollbackFreshDelegateWorktree("delegate", "delegate", path, project)

	if len(h.git.calls) != callsBefore {
		t.Fatalf("unconfined rollback ran git: %v", h.git.calls[callsBefore:])
	}
	if h.git.entry(path) == nil {
		t.Fatal("unconfined rollback removed the lane")
	}
}

// An enter that fails closed on its sandbox keeps the session at its root and
// the sidecar intact; the target is never left locked by another owner.
func TestWorktreeSwitch_UnrootableSandboxRefusesEnter(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	const name = "sandbox-switch"
	path := scriptedCreate(t, h, name)
	h.exitToRoot(t)
	st := h.s.worktreeStateSnapshot()
	porcelain := worktree.ParsePorcelain(h.git.porcelain())
	unrootableSandbox(h)

	if _, err := h.s.worktreeEnterManagedWithPorcelain(st, faults.run, path, porcelain); err == nil {
		t.Fatal("managed switch accepted an unrootable sandbox")
	}
	h.requireAtRoot(t)
	if entry := h.git.entry(path); entry == nil || (entry.lockReason != "" && entry.lockReason != worktree.FormatSessionMarker(h.s.id)) {
		t.Fatalf("refused enter left the lane in state %#v, want unlocked or the session's own marker", entry)
	}
	if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
		t.Fatalf("refused enter lost the sidecar: %v", err)
	}
}

// enterWorktree refuses an unrootable sandbox and leaves the session at its root.
func TestWorktreeEnter_UnrootableSandboxIsRefused(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	unrootableSandbox(h)

	if err := h.s.enterWorktree(h.managedPath("sandbox-target"), true); err == nil {
		t.Fatal("enterWorktree accepted an unrootable sandbox")
	}
	h.requireAtRoot(t)
}

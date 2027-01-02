//go:build unix

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/agent/events"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/testwait"
)

type retirementRunDriver struct {
	*acpDelegateDriver
	finish chan struct{}
}

func (d *retirementRunDriver) CheckAdmission(context.Context, string) (acpdelegate.LaunchCheck, error) {
	return acpdelegate.LaunchCheck{State: acpdelegate.LaunchReady}, nil
}

func (d *retirementRunDriver) ChildLive(string) bool { return true }

func (d *retirementRunDriver) Spawn(ctx context.Context, child acpdelegate.Child) (acpdelegate.Ending, error) {
	return d.Send(ctx, child)
}

func (d *retirementRunDriver) Send(ctx context.Context, _ acpdelegate.Child) (acpdelegate.Ending, error) {
	select {
	case <-ctx.Done():
		return acpdelegate.Ending{}, ctx.Err()
	case <-d.finish:
		return acpdelegate.Ending{Status: acpdelegate.OutcomeCompleted}, nil
	}
}

func TestACPDelegateRetirementKeepsChildAdmissionOpen(t *testing.T) {
	retirement, err := agent.NewRetirementController(0, agent.RealRetirementClock())
	if err != nil {
		t.Fatal(err)
	}
	w := &acpWorker{}
	w.retirement.Store(retirement)
	d := &retirementRunDriver{newACPDelegateDriver(t.TempDir(), t.TempDir()).bindWorker(w), make(chan struct{})}
	c, err := acpdelegate.New(acpdelegate.Options{
		StateDir: d.stateDir, WorkingDir: d.workingDir, OwnerSessionID: "s-gate", Allowlist: []string{"fixture"}, Driver: d,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	w.delegates.Store(c)
	if err := retirement.AttachExternalRoot(nil, func() []agent.RetirementBlocker {
		if !w.delegateRetirementBlocked(false) {
			return nil
		}
		release, err := retirement.BeginMutation("child", "admission")
		if err != nil {
			t.Errorf("child admission fenced during active run: %v", err)
		} else {
			release()
		}
		return []agent.RetirementBlocker{{Category: "delegate"}}
	}); err != nil {
		t.Fatal(err)
	}
	run, err := c.Start(t.Context(), acpdelegate.StartRequest{Harness: "fixture", Name: "child", Brief: "start", RequestID: "initial"})
	for generation := 1; generation <= 2; generation++ {
		if generation == 2 {
			run, err = c.Send(t.Context(), acpdelegate.SendRequest{ChildID: run.ChildID, AfterRun: run.Run, Brief: "continue", RequestID: "followup"})
		}
		if err != nil {
			t.Fatal(err)
		}
		if claim, _, err := retirement.TryManualClaim(t.Context()); err != nil || claim != nil {
			t.Fatalf("manual claim during run: %v, %v", claim, err)
		}
		d.finish <- struct{}{}
		if _, ok := c.Read(t.Context(), run.Run); !ok {
			t.Fatal("missing run")
		}
		testwait.Until(t, "settled generation to release its lease", func() bool {
			return len(retirement.Snapshot().Blockers) == 0
		})
	}
	if claim, _, err := retirement.TryManualClaim(t.Context()); err != nil || claim == nil {
		t.Fatalf("manual claim after settlement: %v, %v", claim, err)
	}
	_, err = c.Start(t.Context(), acpdelegate.StartRequest{Harness: "fixture", Name: "late", Brief: "start", RequestID: "late"})
	if !errors.Is(err, agent.ErrRetirementUnavailable) || len(c.Children()) != 1 {
		t.Fatalf("start after claim: children=%v err=%v", c.Children(), err)
	}
}

func TestACPDelegateRetirementNeedsRecoverableChild(t *testing.T) {
	peer, _, cwd := observationWorker(t)
	d := newACPDelegateDriver(peer.stateDir, cwd)
	w := &acpWorker{driver: d}
	d.children["dlg_peer"] = &acpDelegateChild{session: peer.child, store: peer.store}
	if err := peer.store.SetVendorID(peer.child.ID()); err != nil {
		t.Fatal(err)
	}
	if !w.delegateRetirementBlocked(false) || w.delegateRetirementBlocked(true) {
		t.Fatal("only archive may release a non-resumable resident")
	}
	if err := peer.store.SetSupportsResume(true); err != nil {
		t.Fatal(err)
	}
	if w.delegateRetirementBlocked(false) {
		t.Fatal("idle resumable child blocks retirement")
	}
}

func TestACPDelegateRetirementWaitsForFullHostJob(t *testing.T) {
	stateDir, cwd, id := t.TempDir(), t.TempDir(), identifier.MustNewSessionID()
	opts := acpFullHostOptions{
		ctx: t.Context(), profile: acpprofile.Profile{ID: "claude", Agent: "claude"},
		cwd: cwd, stateDir: stateDir, sessionID: id, tasks: taskpkg.NewTaskStore(stateDir, id),
		isChild: true, treeRootID: identifier.MustNewSessionID(),
	}
	host, err := openACPFullHost(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	d := newACPDelegateDriver(stateDir, cwd)
	d.children["dlg_host"] = &acpDelegateChild{fullHost: host}
	w := &acpWorker{driver: d}
	if w.delegateRetirementBlocked(true) {
		t.Fatal("idle full host blocks archive retirement")
	}
	res, err := host.session.InvokeExternalTool(t.Context(), "job", "shell", []byte(`{"command":"mkfifo gate && cat gate","mode":"background","timeout_ms":30000}`))
	if err != nil || res.IsError {
		t.Fatalf("background shell: %+v, %v", res, err)
	}
	if !w.delegateRetirementBlocked(true) {
		t.Fatal("archive would interrupt a child job")
	}
	completed := make(chan struct{}, 1)
	host.session.SetNotifyFunc(func() { completed <- struct{}{} })
	testwait.Until(t, "release child shell", func() bool {
		gate, err := os.OpenFile(filepath.Join(cwd, "gate"), os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENXIO) {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		return gate.Close() == nil
	})
	testwait.Receive(t, "pending terminal notice", completed)
	if w.delegateRetirementBlocked(true) {
		t.Fatal("replayable child completion kept worker resident")
	}
	host.session.SetNotifyFunc(nil)
	for _, step := range []struct{ call, args string }{
		{"add", `{"add":[{"description":"child task","prompt":"finish"}]}`},
		{"start", `{"update":[{"id":1,"status":"in_progress"}]}`},
		{"finish", `{"update":[{"id":1,"status":"done"}]}`},
	} {
		result, err := host.session.InvokeExternalTool(t.Context(), step.call, "task_list", []byte(step.args))
		if err != nil || result.IsError {
			t.Fatalf("task_list %s: %+v, %v", step.call, result, err)
		}
		if w.delegateRetirementBlocked(true) {
			t.Errorf("replayable task update kept worker resident: %s", step.call)
		}
	}
	host.Close()
	opts.resumed = true
	resumed, err := openACPFullHost(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	var notes []agent.ExternalNotification
	if err := resumed.session.DrainExternalNotificationsBatch(func(batch []agent.ExternalNotification) error {
		notes = batch
		return nil
	}); err != nil || len(notes) != 3 || notes[0].JobID == "" || notes[1].Kind != events.SteeringKindCurrentTask || notes[2].Kind != events.SteeringKindTasksDone {
		t.Fatalf("restored notices: %v, %v", notes, err)
	}
}

func TestACPDelegateRetirementFencesMCPAdmission(t *testing.T) {
	retirement, err := agent.NewRetirementController(0, agent.RealRetirementClock())
	if err != nil {
		t.Fatal(err)
	}
	if err := retirement.AttachExternalRoot(nil, func() []agent.RetirementBlocker { return nil }); err != nil {
		t.Fatal(err)
	}
	controller := newDelegationGateController(t)
	svc := newDelegationGateService(func() string { return "turn" }, func() bool { return true }, controller)
	svc.retirement = retirement
	claim, _, err := retirement.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("claim = %v, err = %v", claim, err)
	}
	code, _ := callDelegationAdmissionGate(t, svc, "delegate_start", map[string]any{
		"harness": "fixture", "name": "child", "brief": "test", "request_id": "req-retire",
	})
	if code != -32010 || len(controller.Children()) != 0 {
		t.Fatalf("MCP start during retirement: code=%d children=%v", code, controller.Children())
	}
}

//go:build unix

package main

import (
	"testing"

	"primeradiant.com/evener/agent"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpprofile"
)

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
	host, err := openACPFullHost(acpFullHostOptions{
		ctx: t.Context(), profile: acpprofile.Profile{ID: "claude", Agent: "claude"},
		cwd: cwd, stateDir: stateDir, sessionID: id, tasks: taskpkg.NewTaskStore(stateDir, id),
	})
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

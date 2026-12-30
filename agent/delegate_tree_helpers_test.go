package agent

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

func newDelegateControllerTestHarness(t testing.TB, turnLimit, driveLimit int) (*delegateTreeController, string) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "delegate-events.jsonl")
	store, err := delegatestore.Open(path)
	if err != nil {
		t.Fatalf("delegatestore.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	c, err := openDelegateTreeController(delegateTreeControllerConfig{
		store:         store,
		rootSessionID: "root-session",
		stateDir:      root,
		worktreeRoot:  filepath.Join(root, "worktrees"),
		turnLimit:     turnLimit,
		driveLimit:    driveLimit,
		now:           func() time.Time { return time.Unix(100, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("openDelegateTreeController: %v", err)
	}
	return c, path
}

func seedDelegateControllerIdle(t *testing.T, c *delegateTreeController, id, parentID string) {
	t.Helper()
	created := delegateControllerCreatedEvent(id, parentID)
	created.Created.Descriptor.OwnerSessionID = c.rootSessionID
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.appendLocked(created)
	if err != nil {
		t.Fatalf("seed delegate %s: %v", id, err)
	}
}

func delegateControllerCreatedEvent(id, parentID string) delegatestore.Event {
	return delegatestore.Event{
		Kind:       delegatestore.EventDelegateCreated,
		DelegateID: id,
		Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID:   "child-" + id,
			TranscriptRef:    "local:child-" + id,
			ParentDelegateID: parentID,
			OwnerSessionID:   "root-session",
			Task:             "test task",
			AgentType:        "general",
			ToolNameCeiling:  []string{"communicate"},
			Resumable:        true,
		}},
	}
}

func delegateControllerReportedPacket(message string) delegatestore.TerminalPacket {
	valid := false
	return delegatestore.TerminalPacket{
		Kind:                   delegatestore.PacketReported,
		Message:                json.RawMessage(`"` + message + `"`),
		StructuredResult:       json.RawMessage(`null`),
		StructuredResultValid:  &valid,
		StructuredResultReason: "schema mismatch",
		Warnings:               []string{"warning"},
		Metadata:               json.RawMessage(`{"source":"test"}`),
	}
}

func startHarnessDelegateGeneration(t *testing.T, c *delegateTreeController, actor delegateActor, id string, runtime *Session) delegateLease {
	t.Helper()
	reservation, err := c.ReserveStart(actor, id)
	if err != nil {
		t.Fatalf("reserve %s start: %v", id, err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("commit %s start: %v", id, err)
	}
	if err := c.AttachRuntime(started.lease, runtime); err != nil {
		t.Fatalf("attach %s runtime: %v", id, err)
	}
	if _, err := c.AdmitStartInput(started.lease, func() error { return nil }); err != nil {
		t.Fatalf("admit %s input: %v", id, err)
	}
	return started.lease
}

func finishDelegateReclaimRuntime(t testing.TB, c *delegateTreeController, lease delegateLease, finish delegateFinish, acknowledged, closed bool) {
	t.Helper()
	id := lease.delegateID
	plans, err := c.FinishGeneration(lease, finish)
	if err != nil {
		t.Fatalf("FinishGeneration(%s): %v", id, err)
	}
	for _, plan := range plans.deliveries {
		token, admitted, err := c.BeginDelivery(plan)
		if err != nil || !admitted {
			t.Fatalf("BeginDelivery(%s): admitted=%v err=%v", id, admitted, err)
		}
		if _, err := c.CompleteDelivery(token, false); err != nil {
			t.Fatalf("release delivery claim for %s: %v", id, err)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if acknowledged {
		aggregate := c.durable[id]
		if aggregate == nil || len(aggregate.PendingDeliveries) != 1 {
			t.Fatalf("seed %s pending deliveries = %#v, want one", id, aggregate)
		}
		if _, err := c.appendLocked(delegatestore.Event{
			Kind:       delegatestore.EventDelegateDeliveryAcknowledged,
			DelegateID: id,
			DeliveryAcknowledged: &delegatestore.DeliveryAcknowledged{
				DeliveryID: aggregate.PendingDeliveries[0].DeliveryID,
			},
		}); err != nil {
			t.Fatalf("acknowledge %s: %v", id, err)
		}
	}
	if closed {
		if _, err := c.appendLocked(delegatestore.Event{
			Kind:               delegatestore.EventDelegateResumabilityClosed,
			DelegateID:         id,
			ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "test_closed"},
		}); err != nil {
			t.Fatalf("close resumability %s: %v", id, err)
		}
	}
}

func reclamationDelegateIDs(claim *delegateRuntimeReclamationClaim) []string {
	ids := make([]string, 0, len(claim.entries))
	for _, entry := range claim.entries {
		ids = append(ids, entry.delegateID)
	}
	return ids
}

func reclamationRootIDs(claim *delegateRuntimeReclamationClaim) []string {
	ids := make([]string, 0, len(claim.roots))
	for _, root := range claim.roots {
		ids = append(ids, root.delegateID)
	}
	return ids
}

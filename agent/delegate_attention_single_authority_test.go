package agent

import (
	"testing"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// TestResolvingAttentionUpdatesQueueAndProjectionAtomically pins the Slice 1
// invariant that removes the Round-5/Round-6 split-state Catch-22: the durable
// queue row and the NeedsAttention projection move in the same Apply, so no
// later clear pass can observe a resolved row whose wake eligibility still
// stands, or a cleared flag whose row still owes a wake.
func TestResolvingAttentionUpdatesQueueAndProjectionAtomically(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_atomic", "")
	c.seedAttentionRowForTest("dlg_atomic", "att_atomic", true)

	c.mu.Lock()
	before := c.durable["dlg_atomic"]
	if len(before.PendingAttention) != 1 || !before.NeedsAttention {
		c.mu.Unlock()
		t.Fatalf("seeded state = rows %v needs %v, want one owed row raising attention", before.PendingAttention, before.NeedsAttention)
	}
	c.mu.Unlock()

	// The resolution is one journaled event, applied by the store's single
	// Apply boundary. Nothing between the two reads can run a separate clear.
	if err := c.appendAttentionResolvedLocked("dlg_atomic", map[string]struct{}{"att_atomic": {}}, false); err != nil {
		t.Fatalf("resolve attention: %v", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	after := c.durable["dlg_atomic"]
	if len(after.PendingAttention) != 0 {
		t.Fatalf("resolved row still queued: %v", after.PendingAttention)
	}
	if after.NeedsAttention {
		t.Fatal("resolved row still raises NeedsAttention: a separate clear pass would be needed")
	}
	if len(c.delegateAttentionWakeIDsLocked("dlg_atomic")) != 0 {
		t.Fatal("resolved row still reports a wake: the Catch-22 window is reachable")
	}
	// Replaying the same journal must reach the same single-authority state.
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("load journal: %v", err)
	}
	state, err := delegatestore.Fold(events)
	if err != nil {
		t.Fatalf("fold journal: %v", err)
	}
	replayed := state["dlg_atomic"]
	if replayed == nil {
		t.Fatal("replayed state lost the delegate")
	}
	if len(replayed.PendingAttention) != 0 || replayed.NeedsAttention {
		t.Fatalf("replayed state = rows %v needs %v, want resolved in one fold", replayed.PendingAttention, replayed.NeedsAttention)
	}
}

// TestDeliveryAckClearsParkedOwnerRetryState pins the ack half of the queue's
// retry bookkeeping: a newly delivered report is new evidence, so the owner's
// parked flag and counted cold-restore failures must not outlive it. Without
// the reset, a cold receiver acknowledged after an earlier park would keep
// skipping its own fresh row.
func TestDeliveryAckClearsParkedOwnerRetryState(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_owner", "")
	seedDelegateControllerIdle(t, c, "dlg_target", "dlg_owner")
	seedDelegateControllerDelivery(t, c, "dlg_target")

	c.mu.Lock()
	aggregate := c.durable["dlg_target"]
	if aggregate == nil || len(aggregate.PendingDeliveries) == 0 {
		c.mu.Unlock()
		t.Fatal("fixture seeded no pending delivery for dlg_target")
	}
	deliveryID := aggregate.PendingDeliveries[0].DeliveryID
	c.nextToken++
	token := delegateDeliveryToken{processID: c.nextToken, deliveryID: deliveryID}
	c.deliveries[token.processID] = &delegateDeliveryAdmission{
		token:      token,
		delegateID: "dlg_target",
		ownerID:    "dlg_owner",
		claim:      delegateDeliveryClaimToken{processID: token.processID, deliveryID: deliveryID},
	}
	state := c.attentionStateLocked("dlg_owner")
	state.parked = true
	state.restoreFailures = 3
	c.mu.Unlock()

	if _, err := c.CompleteDelivery(token, true); err != nil {
		t.Fatalf("CompleteDelivery: %v", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	state = c.attention["dlg_owner"]
	if state == nil {
		t.Fatal("delivery ack dropped the owner's attention bookkeeping instead of resetting it")
	}
	if state.parked || state.restoreFailures != 0 {
		t.Fatalf("owner attention state after ack = parked:%t failures:%d, want false/0", state.parked, state.restoreFailures)
	}
	owner := c.durable["dlg_owner"]
	if owner == nil || !owner.NeedsAttention || len(owner.PendingAttention) != 1 || !owner.PendingAttention[0].Committed {
		t.Fatalf("owner projection after ack = %+v, want one committed row raising attention", owner)
	}
	if owner.PendingAttention[0].AttentionID != delegateAttentionID(token.deliveryID) {
		t.Fatalf("queued attention id = %q, want the acknowledged delivery's", owner.PendingAttention[0].AttentionID)
	}
	if got := c.durable["dlg_target"]; got == nil || len(got.PendingDeliveries) != 0 {
		t.Fatalf("target pending deliveries after ack = %+v, want none", got)
	}
	if got := c.durable["dlg_owner"]; got == nil || got.Phase != delegatestore.PhaseIdle {
		t.Fatalf("owner phase after ack = %+v, want idle", got)
	}
}

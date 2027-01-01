package agent

import (
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

// TestResolvingAttentionUpdatesQueueAndProjectionAtomically pins the Slice 1
// invariant that removes the Round-5/Round-6 split-state Catch-22: the durable
// queue row and the NeedsAttention projection move in the same Apply, so no
// later clear pass can observe a resolved row whose wake eligibility still
// stands, or a cleared flag whose row still owes a wake.
func TestResolvingAttentionUpdatesQueueAndProjectionAtomically(t *testing.T) {
	t.Parallel()
	c, _ := newControllerWithIdleDelegate(t, "dlg_atomic")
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
	c, _ := newControllerWithIdleDelegate(t, "dlg_owner")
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

// reconcileDelegateAttentionFromTranscriptsPreserving is the bootstrap boundary that
// rebuilds owed attention from transcripts. A delegate that no longer owes
// attention must leave the drive's line entirely: its per-delegate attention
// state — wake IDs, restore failures, park and drive turn — goes with it, so a
// reconcile cannot strand a turn, a park or a failure count for a delegate that
// owes nothing.
func TestReconcileDelegateAttentionDropsStateForDelegatesThatOweNothing(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	c.mu.Lock()
	c.attention = map[string]*delegateAttentionState{
		"dlg_stale": {driveTurn: 7, parked: true, restoreFailures: 3},
	}
	c.mu.Unlock()
	if err := c.reconcileDelegateAttentionFromTranscriptsPreserving(nil); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if state := c.attention["dlg_stale"]; state != nil {
		t.Fatalf("a delegate that owes no attention kept attention state: rows=%v failures=%d parked=%v turn=%d",
			c.durable["dlg_stale"].PendingAttention, state.restoreFailures, state.parked, state.driveTurn)
	}
}

// A delegate that still owes attention keeps its other per-delegate state
// across the reconcile rebuild: the drive's turn survives, so a repeated
// reconcile does not reset every delegate to equal priority.
func TestReconcileDelegateAttentionPreservesStateForDelegatesThatStillOwe(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_owed")
	const attentionID = "delegate:still-owed"
	turn := schema.NewTurn(schema.TurnSteering, llm.User("still owed"))
	turn.AttentionID = attentionID
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_owed"}, turn)
	c.mu.Lock()
	c.attentionStateLocked("dlg_owed").driveTurn = 7
	c.mu.Unlock()
	if err := c.reconcileDelegateAttentionFromTranscriptsPreserving(nil); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.attention["dlg_owed"]
	if state == nil {
		t.Fatalf("reconcile dropped a delegate that still owes attention")
	}
	if state.driveTurn != 7 {
		t.Fatalf("reconcile reset the drive turn of a still-owed delegate: got %d, want 7", state.driveTurn)
	}
	if got := c.delegateAttentionWakeIDsLocked("dlg_owed"); len(got) == 0 {
		t.Fatalf("reconcile did not rebuild the owed attention id: %v", got)
	} else if _, owed := got[attentionID]; !owed {
		t.Fatalf("reconcile did not rebuild the owed attention id: %v", got)
	}
}

// The bootstrap rebuilds a pre-queue journal from the transcript, and a child
// delegate's transcript keeps a presented report's message after the journal
// resolved it. Backfilling that id would present a settled report a second time
// on every restart, so only an id the journal never resolved is a pre-upgrade
// row.
func TestReconcileDelegateAttentionBackfillsOnlyUnjournaledRows(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_owed")
	const (
		presentedID = "delegate:presented"
		legacyID    = "delegate:legacy-pending"
	)
	var turns []schema.Turn
	for _, attentionID := range []string{presentedID, legacyID} {
		turn := schema.NewTurn(schema.TurnSteering, llm.User(attentionID))
		turn.AttentionID = attentionID
		turns = append(turns, turn)
	}
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_owed"}, turns...)
	// The journal knows the presented row and that it settled; the legacy row was
	// never journaled at all (a pre-queue journal).
	c.mu.Lock()
	if _, err := c.appendLocked(
		attentionQueuedEvent("dlg_owed", presentedID, true),
		attentionResolvedEvent("dlg_owed", presentedID),
	); err != nil {
		c.mu.Unlock()
		t.Fatalf("seed journal: %v", err)
	}
	c.mu.Unlock()

	if err := c.reconcileDelegateAttentionFromTranscriptsPreserving(nil); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable["dlg_owed"]
	if _, ok := aggregate.ResolvedAttention[presentedID]; !ok {
		t.Fatalf("resolved set = %v, want the presented id to stay resolved", aggregate.ResolvedAttention)
	}
	got := make(map[string]struct{}, len(aggregate.PendingAttention))
	for _, row := range aggregate.PendingAttention {
		got[row.AttentionID] = struct{}{}
	}
	if _, requeued := got[presentedID]; requeued {
		t.Fatalf("bootstrap requeued a journal-resolved row: %v", aggregate.PendingAttention)
	}
	if _, ok := got[legacyID]; !ok {
		t.Fatalf("bootstrap dropped a genuinely unjournaled legacy row: %v", aggregate.PendingAttention)
	}
	if !aggregate.NeedsAttention {
		t.Fatal("the backfilled legacy row raised no NeedsAttention")
	}
}

// Closing a delegate tree collects evidence once per reconcile step, and a
// settled child's transcript does not change between steps, so it is decoded
// once. A transcript that does change is read again, and a receiver whose
// transcript does not exist owes nothing.
func TestReconcileEvidenceDecodesAnUnchangedChildTranscriptOnce(t *testing.T) {
	stateDir := t.TempDir()
	const childID = "child-evidence"
	path := transcriptPath(stateDir, childID)
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: childID, CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	owe := func(id string) {
		t.Helper()
		turn := schema.NewTurn(schema.TurnSteering, llm.User("owed "+id))
		turn.AttentionID = id
		if _, err := writer.Record(turn, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
			t.Fatal(err)
		}
	}
	owe("attention_1")

	compute, reads := attentionReader, 0
	attentionReader = func(history transcript.History, path, sessionID string) (attentionfold.Fold, int64, error) {
		reads++
		return compute(history, path, sessionID)
	}
	t.Cleanup(func() { attentionReader = compute })
	collect := func() map[string][]string {
		t.Helper()
		evidence, err := collectDelegateReconcileEvidence(stateDir, delegateReconcileRequirements{attentionTranscripts: map[string]string{
			"dlg_child":   bucketref.RefFor("", childID),
			"dlg_missing": bucketref.RefFor("", "child-missing"),
		}})
		if err != nil {
			t.Fatal(err)
		}
		return evidence.attention
	}

	for range 3 {
		if got := collect(); !slices.Equal(got["dlg_child"], []string{"attention_1"}) || len(got["dlg_missing"]) != 0 {
			t.Fatalf("attention evidence = %v", got)
		}
	}
	if reads != 1 {
		t.Errorf("three passes over an unchanged transcript decoded it %d times, want 1", reads)
	}
	owe("attention_2")
	if got := collect(); !slices.Equal(got["dlg_child"], []string{"attention_1", "attention_2"}) {
		t.Errorf("attention evidence after an append = %v", got)
	}
}

// TestCovArmDelegateAttention_NilSession covers armDelegateAttention nil guard.
func TestCovArmDelegateAttention_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	err := s.armDelegateAttention("")
	if err == nil || err.Error() != "delegate attention wake identity is incomplete" {
		t.Fatalf("nil session empty id: %v", err)
	}
}

// TestCovArmDelegateAttention_EmptyID covers armDelegateAttention empty ID.
func TestCovArmDelegateAttention_EmptyID(t *testing.T) {
	t.Parallel()
	s := &Session{}
	err := s.armDelegateAttention("")
	if err == nil || err.Error() != "delegate attention wake identity is incomplete" {
		t.Fatalf("empty id: %v", err)
	}
}

// TestCovIsRootDelegateAttentionReceiver_RootRuntime covers the root path.
func TestCovIsRootDelegateAttentionReceiver_RootRuntime(t *testing.T) {
	t.Parallel()
	s := &Session{}
	s.delegateController = &delegateTreeController{rootRuntime: s}
	if !s.isRootDelegateAttentionReceiver() {
		t.Fatal("root runtime should return true")
	}
}

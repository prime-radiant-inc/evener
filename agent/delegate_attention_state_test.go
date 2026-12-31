package agent

import (
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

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
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_owed", "")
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
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_owed", "")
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

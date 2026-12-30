package agent

import (
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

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
			"dlg_child":   encodeRef("", childID),
			"dlg_missing": encodeRef("", "child-missing"),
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

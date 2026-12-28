package agent

import (
	"testing"

	"primeradiant.com/evener/appwire"
)

// Retries replay the result recorded at admission, before the queued input
// runs. A question fence must therefore reject a mismatch at admission.
// See docs/internals/managers.md#question-fences.
func TestClientMutationQueueReceiptIsTerminalAppliedEvidence(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	disarmTestInterruptFence(t, sess)
	params := appwire.TurnQueueParams{
		ClientMutationID: "mutation-late-rejection",
		Input:            []appwire.InputItem{{Type: "text", Text: "delayed answer"}},
	}

	// Acceptance: applied, immediately, while the input has not run.
	first, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("accept queue: %v", err)
	}
	if first.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("first disposition = %q, want applied", first.Receipt.Disposition)
	}
	snapshot := sess.clientMutations.snapshot()
	if len(snapshot.InputQueue) != 1 {
		t.Fatalf("queue depth after acceptance = %d, want 1 (the input has not run)", len(snapshot.InputQueue))
	}
	record := snapshot.Journal[params.ClientMutationID]
	if record.Rejection != nil {
		t.Fatalf("accepted record carries a rejection: %+v", record.Rejection)
	}
	if len(record.Result) == 0 {
		t.Fatal("accepted record carries no durable result — the replay path decodes this byte string")
	}

	// Every later retry replays the applied result: the caller holding success
	// can never learn a consumption-time outcome, because the record answers
	// with the acceptance-time receipt forever.
	replayed, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("replay queue: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replayed disposition = %q, want replayed", replayed.Receipt.Disposition)
	}
	if replayed.Receipt.TurnID != first.Receipt.TurnID || len(replayed.Receipt.QueueEntryIDs) != len(first.Receipt.QueueEntryIDs) {
		t.Fatalf("replay did not decode the recorded applied result: first=%+v replayed=%+v", first.Receipt, replayed.Receipt)
	}
}

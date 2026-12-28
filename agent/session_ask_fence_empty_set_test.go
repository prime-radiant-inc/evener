package agent

import (
	"testing"

	"primeradiant.com/evener/appwire"
)

// Unfenced queue and steer accept ordinary input even when no question is
// pending. Only a caller supplying the question fence asks for a comparison
// against the observed set (docs/internals/managers.md#question-fences).
func TestAskFenceEmptySetArrivalAdmitsUnbranched(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	disarmTestInterruptFence(t, sess)

	if sess.HasPendingAsk() {
		t.Fatal("test setup broken: session must start with an empty pending set")
	}

	// A queued answer-shaped arrival against the empty set: admitted, applied.
	queue, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "mutation-empty-set-queue",
		Input:            []appwire.InputItem{{Type: "text", Text: "delayed answer"}},
	})
	if err != nil {
		t.Fatalf("queue against empty pending set: %v", err)
	}
	if queue.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("queue disposition = %q, want applied (today's unbranched admission)", queue.Receipt.Disposition)
	}

	// A user steer against the empty set: admitted, applied.
	steer, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "mutation-empty-set-steer",
		Input:            []appwire.InputItem{{Type: "text", Text: "delayed answer"}},
	})
	if err != nil {
		t.Fatalf("steer against empty pending set: %v", err)
	}
	if steer.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("steer disposition = %q, want applied (today's unbranched admission)", steer.Receipt.Disposition)
	}

	// Admitting plain input leaves the pending set empty.
	if _, got := sess.PendingAskSnapshot(); got == nil || len(got.Calls) != 0 {
		t.Fatalf("pending set after empty-set arrivals = %+v, want authoritative absence", got)
	}
}

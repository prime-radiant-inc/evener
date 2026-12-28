package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func headlessTextInput(text string) []appwire.InputItem {
	return []appwire.InputItem{{Type: "text", Text: text}}
}

func requireWireCode(t *testing.T, err error, code int) {
	t.Helper()
	if err == nil {
		t.Fatalf("err = nil, want WireError code %d", code)
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != code {
		t.Fatalf("err = %T (%v), want WireError code %d", err, err, code)
	}
}

func TestHeadlessInputQueueAcceptReplayAndProjection(t *testing.T) {
	t.Parallel()
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	actor := schema.SessionActor{Kind: "human"}

	params := appwire.TurnQueueParams{
		ClientMutationID:   "queue-1",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("first queued message"),
	}
	response, err := store.AcceptTurnQueue(params, actor)
	if err != nil {
		t.Fatalf("AcceptTurnQueue: %v", err)
	}
	if response.Receipt.Disposition != appwire.MutationDispositionApplied ||
		response.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("receipt = %+v, want applied pending", response.Receipt)
	}

	queue, pending := store.QueueProjection()
	if queue.Depth != 1 || queue.Revision != 1 || len(queue.IDs) != 1 || queue.IDs[0] != "queue_1" {
		t.Fatalf("queue projection = %+v, want one entry queue_1 revision 1", queue)
	}
	if len(queue.ClientMutationIDs) != 1 || queue.ClientMutationIDs[0] != "queue-1" ||
		len(queue.Texts) != 1 || queue.Texts[0] != "first queued message" {
		t.Fatalf("queue projection payload = %+v", queue)
	}
	if len(pending) != 1 || pending[0].ClientMutationID != "queue-1" ||
		pending[0].Method != mutationstore.MethodQueue || pending[0].QueueEntryIDs[0] != "queue_1" {
		t.Fatalf("pending projection = %+v, want the queued mutation", pending)
	}

	replay, err := store.AcceptTurnQueue(params, actor)
	if err != nil {
		t.Fatalf("replay AcceptTurnQueue: %v", err)
	}
	if replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replay receipt = %+v, want replayed", replay.Receipt)
	}
	queue, _ = store.QueueProjection()
	if queue.Depth != 1 || queue.Revision != 1 {
		t.Fatalf("replay changed the queue: %+v", queue)
	}

	mismatch := params
	mismatch.Input = headlessTextInput("different payload")
	if _, err := store.AcceptTurnQueue(mismatch, actor); !errors.Is(err, mutationstore.ErrMismatch) {
		t.Fatalf("mismatched replay err = %v, want mutationstore.ErrMismatch", err)
	}

	// The durable snapshot carries the queue into the next owner generation.
	reopened, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatalf("reopen headless store: %v", err)
	}
	queue, _ = reopened.QueueProjection()
	if queue.Depth != 1 || queue.Texts[0] != "first queued message" {
		t.Fatalf("reopened queue projection = %+v", queue)
	}

	receipts := store.MutationStatus([]string{"queue-1", "absent"})
	if len(receipts) != 1 || receipts[0].ClientMutationID != "queue-1" ||
		receipts[0].ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("MutationStatus = %+v, want queue-1 pending", receipts)
	}
}

func TestHeadlessInputDrainPromoteAndCancelQueued(t *testing.T) {
	t.Parallel()
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	actor := schema.SessionActor{Kind: "human"}

	for i, text := range []string{"one", "two"} {
		_, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
			ClientMutationID:   "queue-" + string(rune('a'+i)),
			ExpectedInstanceID: headlessSessionID,
			Input:              headlessTextInput(text),
		}, actor)
		if err != nil {
			t.Fatalf("AcceptTurnQueue %d: %v", i, err)
		}
	}

	// A stale queue revision must be rejected so the client refreshes before
	// steering messages queued since its snapshot.
	if _, err := store.AcceptTurnDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "drain-stale",
		ExpectedInstanceID:    headlessSessionID,
		ExpectedQueueRevision: 1,
		Input:                 headlessTextInput("also"),
	}, actor); !isClientMutationConflict(err) {
		t.Fatalf("stale AcceptTurnDrainAsSteer = %v, want conflict", err)
	}
	if queue, _ := store.QueueProjection(); queue.Depth != 2 {
		t.Fatalf("queue after stale drain = %+v, want depth 2", queue)
	}

	drain, err := store.AcceptTurnDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "drain-1",
		ExpectedInstanceID:    headlessSessionID,
		ExpectedQueueRevision: 2,
		Input:                 headlessTextInput("also"),
	}, actor)
	if err != nil {
		t.Fatalf("AcceptTurnDrainAsSteer: %v", err)
	}
	if drain.Receipt.Disposition != appwire.MutationDispositionApplied ||
		len(drain.Receipt.ConsumedClientMutationIDs) != 2 {
		t.Fatalf("drain receipt = %+v, want applied consuming both queue entries", drain.Receipt)
	}
	queue, pending := store.QueueProjection()
	if queue.Depth != 0 {
		t.Fatalf("queue after drain = %+v, want empty", queue)
	}
	var drainPending *appwire.PendingMutation
	for i := range pending {
		if pending[i].ClientMutationID == "drain-1" {
			drainPending = &pending[i]
		}
	}
	if drainPending == nil || drainPending.Method != mutationstore.MethodDrain {
		t.Fatalf("pending after drain = %+v, want drain-1 pending steering", pending)
	}
	if text := drainPending.Input[0].Text; text != "one\n\ntwo\n\nalso" {
		t.Fatalf("drained input text = %q, want FIFO entries then draft joined by blank lines", text)
	}

	for i, text := range []string{"three", "four"} {
		_, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
			ClientMutationID:   "queue-" + string(rune('c'+i)),
			ExpectedInstanceID: headlessSessionID,
			Input:              headlessTextInput(text),
		}, actor)
		if err != nil {
			t.Fatalf("AcceptTurnQueue after drain: %v", err)
		}
	}
	queue, _ = store.QueueProjection()
	if len(queue.IDs) != 2 || queue.IDs[1] != "queue_4" {
		t.Fatalf("queue ids after drain = %+v, want queue_3 and queue_4", queue.IDs)
	}

	promote, err := store.AcceptTurnPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		ClientMutationID:   "promote-1",
		ExpectedInstanceID: headlessSessionID,
		Index:              1,
		ExpectedEntryID:    "queue_4",
	}, actor)
	if err != nil {
		t.Fatalf("AcceptTurnPromoteQueuedAsSteer: %v", err)
	}
	if len(promote.Receipt.ConsumedClientMutationIDs) != 1 || promote.Receipt.ConsumedClientMutationIDs[0] != "queue-d" {
		t.Fatalf("promote receipt = %+v, want consume queue-d", promote.Receipt)
	}
	queue, _ = store.QueueProjection()
	if queue.Depth != 1 || queue.IDs[0] != "queue_3" {
		t.Fatalf("queue after promote = %+v, want only queue_3", queue)
	}

	cancel, err := store.AcceptTurnCancelQueued(appwire.TurnCancelQueuedParams{
		ClientMutationID:   "cancel-1",
		ExpectedInstanceID: headlessSessionID,
		Index:              0,
		ExpectedEntryID:    "queue_3",
	})
	if err != nil {
		t.Fatalf("AcceptTurnCancelQueued: %v", err)
	}
	if cancel.RemovedText != "three" ||
		cancel.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("cancel response = %+v, want removed three and removed projection", cancel)
	}
	queue, pending = store.QueueProjection()
	if queue.Depth != 0 {
		t.Fatalf("queue after cancel = %+v, want empty", queue)
	}
	steering := map[string]bool{}
	for _, p := range pending {
		steering[p.ClientMutationID] = true
	}
	if !steering["drain-1"] || !steering["promote-1"] || steering["queue-c"] {
		t.Fatalf("pending after cancel = %+v, want drain-1 and promote-1 steering only", pending)
	}

	if _, err := store.AcceptTurnCancelQueued(appwire.TurnCancelQueuedParams{
		ClientMutationID:   "cancel-empty",
		ExpectedInstanceID: headlessSessionID,
		Index:              0,
	}); err == nil {
		t.Fatal("cancel on an empty queue succeeded")
	} else {
		requireWireCode(t, err, appwire.CodeConflict)
	}
}

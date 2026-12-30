package admission_test

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

const headlessSessionID = "02wMz5TxvEMoJEDTDGOTil"

func openHeadlessStore(t *testing.T, stateDir string) *agent.HeadlessClientMutationStore {
	t.Helper()
	store, err := agent.NewHeadlessClientMutationStore(stateDir, headlessSessionID, agent.HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatalf("open headless store: %v", err)
	}
	return store
}

func headlessTextInput(text string) []appwire.InputItem {
	return []appwire.InputItem{{Type: "text", Text: text}}
}

func acceptHeadlessStart(t *testing.T, store *agent.HeadlessClientMutationStore, id, text string) appwire.TurnStartResponse {
	t.Helper()
	response, err := store.AcceptTurnStart(appwire.TurnStartParams{
		ClientMutationID:   id,
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput(text),
	}, schema.SessionActor{Kind: "human"}, false)
	if err != nil {
		t.Fatalf("AcceptTurnStart(%s): %v", id, err)
	}
	return response
}

func requireHeadlessConflict(t *testing.T, err error) {
	t.Helper()
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok || wire.Code != appwire.CodeConflict {
		t.Fatalf("got %T (%v), want wire conflict", err, err)
	}
}

func TestHeadlessInputQueueAcceptReplayAndProjection(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	store := openHeadlessStore(t, stateDir)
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
	reopened := openHeadlessStore(t, stateDir)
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
	store := openHeadlessStore(t, t.TempDir())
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
	}, actor); err == nil {
		t.Fatal("stale drain succeeded")
	} else {
		requireHeadlessConflict(t, err)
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
		requireHeadlessConflict(t, err)
	}
}
func TestHeadlessInputStartClaimCompleteAndReplay(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())

	start := acceptHeadlessStart(t, store, "start-1", "hello")
	if start.Turn.ID == "" || start.Turn.Status != appwire.TurnStatusInProgress ||
		start.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("start = %+v, want an in-progress turn with a pending receipt", start)
	}

	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("ClaimNextTurn = %+v ok=%t err=%v, want the accepted start", claim, ok, err)
	}
	if claim.Kind != agent.HeadlessInputStart || claim.ClientMutationID != "start-1" ||
		claim.TurnID != start.Turn.ID || claim.Text != "hello" || len(claim.Steering) != 0 {
		t.Fatalf("claim = %+v, want start-1 turn %s", claim, start.Turn.ID)
	}
	if _, ok, err := store.ClaimNextTurn(false); err != nil || ok {
		t.Fatalf("second ClaimNextTurn ok=%t err=%v, want no overlapping claim", ok, err)
	}

	if err := store.IncorporateClaim(claim); err != nil {
		t.Fatalf("IncorporateClaim: %v", err)
	}
	_, pending := store.QueueProjection()
	if len(pending) != 0 {
		t.Fatalf("pending after incorporation = %+v, want the incorporated turn hidden from the pending view", pending)
	}
	receipts := store.MutationStatus([]string{"start-1"})
	if len(receipts) != 1 || receipts[0].ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("start-1 receipt after incorporation = %+v, want reflected", receipts)
	}

	if err := store.CompleteTurn(claim, "terminal"); err != nil {
		t.Fatalf("CompleteTurn: %v", err)
	}
	_, pending = store.QueueProjection()
	if len(pending) != 0 {
		t.Fatalf("pending after completion = %+v, want none", pending)
	}
	if _, ok, err := store.ClaimNextTurn(false); err != nil || ok {
		t.Fatalf("ClaimNextTurn after complete ok=%t err=%v, want none", ok, err)
	}

	replay, err := store.AcceptTurnStart(appwire.TurnStartParams{
		ClientMutationID:   "start-1",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("hello"),
	}, schema.SessionActor{Kind: "human"}, false)
	if err != nil {
		t.Fatalf("replay AcceptTurnStart: %v", err)
	}
	if replay.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replay.Turn.ID != start.Turn.ID || replay.Turn.Status != appwire.TurnStatusCompleted {
		t.Fatalf("replay = %+v, want replayed completed turn %s", replay, start.Turn.ID)
	}
}

func TestHeadlessInputStartRequireIdleAndQueueOrder(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
	actor := schema.SessionActor{Kind: "human"}

	if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID:   "queue-idle",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("queued first"),
	}, actor); err != nil {
		t.Fatalf("AcceptTurnQueue: %v", err)
	}

	_, err := store.AcceptTurnStart(appwire.TurnStartParams{
		ClientMutationID:   "start-busy",
		ExpectedInstanceID: headlessSessionID,
		RequireIdle:        true,
		Input:              headlessTextInput("do not run beside the queue"),
	}, actor, false)
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != appwire.CodeConflict {
		t.Fatalf("RequireIdle start with a queued entry err = %v, want CodeConflict", err)
	}
	data, dataOK := appwire.DecodedErrorData(wire.Data)
	if !dataOK || data.EvenerErrorInfo != appwire.ErrorTargetBusy || data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
		t.Fatalf("RequireIdle start with a queued entry data = %+v, want not-accepted TargetBusy", data)
	}

	// A start accepted behind a queued message runs behind it.
	start := acceptHeadlessStart(t, store, "start-second", "start after")
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || claim.Kind != agent.HeadlessInputQueue || claim.ClientMutationID != "queue-idle" || claim.Text != "queued first" {
		t.Fatalf("first claim = %+v ok=%t err=%v, want the queued message ahead of the start", claim, ok, err)
	}
	if err := store.IncorporateClaim(claim); err != nil {
		t.Fatalf("IncorporateClaim queue: %v", err)
	}
	if err := store.CompleteTurn(claim, "terminal"); err != nil {
		t.Fatalf("CompleteTurn queue: %v", err)
	}

	next, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || next.Kind != agent.HeadlessInputStart || next.ClientMutationID != "start-second" {
		t.Fatalf("second claim = %+v ok=%t err=%v, want the start next", next, ok, err)
	}
	if next.TurnID != start.Turn.ID {
		t.Fatalf("claim turn = %q, want %q", next.TurnID, start.Turn.ID)
	}
	if err := store.IncorporateClaim(next); err != nil {
		t.Fatalf("IncorporateClaim start: %v", err)
	}
	if err := store.CompleteTurn(next, "terminal"); err != nil {
		t.Fatalf("CompleteTurn start: %v", err)
	}
}

func TestHeadlessInputInterruptParksAndFreshInputReleases(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
	actor := schema.SessionActor{Kind: "human"}

	acceptHeadlessStart(t, store, "start-stop", "long work")
	active, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("claim start = %+v ok=%t err=%v", active, ok, err)
	}
	if err := store.IncorporateClaim(active); err != nil {
		t.Fatalf("IncorporateClaim start: %v", err)
	}
	if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID:   "queue-parked",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("parked queued"),
	}, actor); err != nil {
		t.Fatalf("queue parked: %v", err)
	}
	if _, err := store.AcceptTurnSteer(appwire.TurnSteerParams{
		ClientMutationID:   "steer-parked",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("parked steer"),
	}, actor); err != nil {
		t.Fatalf("steer parked: %v", err)
	}

	var cancelErr error
	stop, err := store.InterruptTurn(appwire.TurnInterruptParams{
		ClientMutationID:   "stop-1",
		ExpectedInstanceID: headlessSessionID,
	}, agent.HeadlessInterruptSample{
		Running:           true,
		SessionProcessing: true,
		ExecutionRunning:  true,
		ExecutionTurnID:   active.TurnID,
		CancelAndWait: func() {
			cancelErr = store.CompleteTurn(active, "interrupted")
		},
	})
	if err != nil {
		t.Fatalf("InterruptTurn: %v", err)
	}
	if cancelErr != nil {
		t.Fatalf("CompleteTurn from cancel: %v", cancelErr)
	}
	if stop.Receipt.TurnID != active.TurnID ||
		stop.Receipt.Disposition != appwire.MutationDispositionApplied ||
		stop.Receipt.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("stop receipt = %+v, want applied reflected on %s", stop.Receipt, active.TurnID)
	}
	if _, ok, err := store.ClaimNextTurn(false); err != nil || ok {
		t.Fatalf("claim while parked ok=%t err=%v, want none", ok, err)
	}

	replay, err := store.InterruptTurn(appwire.TurnInterruptParams{
		ClientMutationID:   "stop-1",
		ExpectedInstanceID: headlessSessionID,
	}, agent.HeadlessInterruptSample{})
	if err != nil {
		t.Fatalf("replay InterruptTurn: %v", err)
	}
	if replay.Receipt.Disposition != appwire.MutationDispositionReplayed || replay.Receipt.TurnID != active.TurnID {
		t.Fatalf("replayed stop = %+v, want replayed for %s", replay, active.TurnID)
	}

	if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID:   "queue-fresh",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("fresh"),
	}, actor); err != nil {
		t.Fatalf("fresh queue: %v", err)
	}
	parked, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || parked.Kind != agent.HeadlessInputQueue || parked.ClientMutationID != "queue-parked" {
		t.Fatalf("claim after fresh input = %+v ok=%t err=%v, want the parked head first", parked, ok, err)
	}
	if len(parked.Steering) != 1 || parked.Steering[0].ClientMutationID != "steer-parked" {
		t.Fatalf("parked claim steering = %+v, want the parked steer delivered with it", parked.Steering)
	}
	if err := store.IncorporateClaim(parked); err != nil {
		t.Fatalf("IncorporateClaim parked: %v", err)
	}
	if err := store.CompleteTurn(parked, "terminal"); err != nil {
		t.Fatalf("CompleteTurn parked: %v", err)
	}
	next, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || next.ClientMutationID != "queue-fresh" {
		t.Fatalf("next claim = %+v ok=%t err=%v, want queue-fresh", next, ok, err)
	}
	if err := store.IncorporateClaim(next); err != nil {
		t.Fatalf("IncorporateClaim fresh: %v", err)
	}
	if err := store.CompleteTurn(next, "terminal"); err != nil {
		t.Fatalf("CompleteTurn fresh: %v", err)
	}

	if _, err := store.InterruptTurn(appwire.TurnInterruptParams{
		ClientMutationID:   "stop-idle",
		ExpectedInstanceID: headlessSessionID,
	}, agent.HeadlessInterruptSample{}); err == nil {
		t.Fatal("idle interrupt succeeded")
	} else {
		requireHeadlessConflict(t, err)
	}
	if _, err := store.InterruptTurn(appwire.TurnInterruptParams{
		ClientMutationID:   "stop-idle",
		ExpectedInstanceID: headlessSessionID,
	}, agent.HeadlessInterruptSample{}); err == nil {
		t.Fatal("replayed idle interrupt succeeded")
	} else {
		requireHeadlessConflict(t, err)
	}
}

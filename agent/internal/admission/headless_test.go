package admission_test

import (
	"errors"
	"runtime"
	"slices"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/provenance"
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

func TestHeadlessRecoveryRecordedSteeringCarrierIsFinalized(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	store := openHeadlessStore(t, stateDir)
	actor := schema.SessionActor{Kind: "human"}
	steer, err := store.AcceptTurnSteer(appwire.TurnSteerParams{
		ClientMutationID:   "steer-crash",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("change course"),
	}, actor)
	if err != nil {
		t.Fatalf("steer: %v", err)
	}
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || claim.Kind != agent.HeadlessInputSteering {
		t.Fatalf("carrier claim = %+v ok=%t err=%v", claim, ok, err)
	}

	// The transcript holds the steering row but the owner died before the
	// carrier completed.
	reopened := openHeadlessStore(t, stateDir)
	recovery, err := reopened.RecoverTranscribed(agent.HeadlessTranscriptIndex{
		Turns: map[string]agent.HeadlessTranscriptTurn{
			"steer-crash": {TurnID: claim.TurnID, StableTurnID: steer.Receipt.TurnID, Steering: true},
		},
		Completions: map[string]agent.HeadlessCompletion{},
	})
	if err != nil {
		t.Fatalf("RecoverTranscribed: %v", err)
	}
	if len(recovery.Outcomes) != 1 || recovery.Outcomes[0].TurnID != claim.TurnID ||
		recovery.Outcomes[0].Status != "uncertain" || recovery.Outcomes[0].WriteUserText != "" {
		t.Fatalf("recovery outcomes = %+v, want one uncertain carrier turn", recovery.Outcomes)
	}
	_, pending := reopened.QueueProjection()
	if len(pending) != 0 {
		t.Fatalf("pending after recovery = %+v, want the recorded steer finalized", pending)
	}
	if _, ok, err := reopened.ClaimNextTurn(false); err != nil || ok {
		t.Fatalf("ClaimNextTurn after recovery ok=%t err=%v, want none", ok, err)
	}
}

func TestHeadlessRecoveryReturnsUnrecordedClaimedQueueToHead(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	store := openHeadlessStore(t, stateDir)
	actor := schema.SessionActor{Kind: "human"}
	if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID:   "queue-crash",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("do later"),
	}, actor); err != nil {
		t.Fatalf("queue: %v", err)
	}
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || claim.Kind != agent.HeadlessInputQueue {
		t.Fatalf("queue claim = %+v ok=%t err=%v", claim, ok, err)
	}

	reopened := openHeadlessStore(t, stateDir)
	recovery, err := reopened.RecoverTranscribed(agent.HeadlessTranscriptIndex{})
	if err != nil {
		t.Fatalf("RecoverTranscribed: %v", err)
	}
	if len(recovery.Outcomes) != 0 {
		t.Fatalf("recovery outcomes = %+v, want none for a turn that never recorded", recovery.Outcomes)
	}
	queue, pending := reopened.QueueProjection()
	if queue.Depth != 1 || queue.ClientMutationIDs[0] != "queue-crash" || len(pending) != 1 ||
		pending[0].ExecutionState != "accepted" {
		t.Fatalf("queue after recovery = %+v pending=%+v, want the claim back at the head", queue, pending)
	}
	again, ok, err := reopened.ClaimNextTurn(false)
	if err != nil || !ok || again.ClientMutationID != "queue-crash" || again.TurnID != claim.TurnID {
		t.Fatalf("claim after recovery = %+v ok=%t err=%v, want queue-crash on %s", again, ok, err, claim.TurnID)
	}
}

func TestHeadlessRecoverySettlesUnconfirmedStart(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	store := openHeadlessStore(t, stateDir)
	actor := schema.SessionActor{Kind: "human"}

	dispatched := acceptHeadlessStart(t, store, "start-dispatched", "was running")
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("claim start = %+v ok=%t err=%v", claim, ok, err)
	}
	if err := store.IncorporateClaim(claim); err != nil {
		t.Fatalf("IncorporateClaim: %v", err)
	}

	reopened := openHeadlessStore(t, stateDir)
	recovery, err := reopened.RecoverTranscribed(agent.HeadlessTranscriptIndex{
		Turns: map[string]agent.HeadlessTranscriptTurn{
			"start-dispatched": {
				TurnID:       dispatched.Turn.ID,
				StableTurnID: dispatched.Turn.ID,
				User:         true,
			},
		},
		Completions: map[string]agent.HeadlessCompletion{},
	})
	if err != nil {
		t.Fatalf("RecoverTranscribed: %v", err)
	}
	if len(recovery.Outcomes) != 1 {
		t.Fatalf("recovery outcomes = %+v, want one uncertain start", recovery.Outcomes)
	}
	outcome := recovery.Outcomes[0]
	if outcome.TurnID != dispatched.Turn.ID || outcome.ClientMutationID != "start-dispatched" ||
		outcome.Status != "uncertain" || outcome.WriteUserText != "" {
		t.Fatalf("dispatched outcome = %+v, want uncertain with the user row already recorded", outcome)
	}
	if _, pending := reopened.QueueProjection(); len(pending) != 0 {
		t.Fatalf("pending after recovery = %+v, want none", pending)
	}
	replay, err := reopened.AcceptTurnStart(appwire.TurnStartParams{
		ClientMutationID:   "start-dispatched",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("was running"),
	}, actor, false)
	if err != nil {
		t.Fatalf("replay dispatched start: %v", err)
	}
	if replay.Turn.Status != appwire.TurnStatusInterrupted || replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replayed dispatched start = %+v, want replayed interrupted", replay)
	}
}

func TestHeadlessRecoveryCompletedTranscriptFinalizesWithoutOutcome(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	store := openHeadlessStore(t, stateDir)
	start := acceptHeadlessStart(t, store, "start-done", "finished")
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("claim = %+v ok=%t err=%v", claim, ok, err)
	}
	if err := store.IncorporateClaim(claim); err != nil {
		t.Fatal(err)
	}

	reopened := openHeadlessStore(t, stateDir)
	recovery, err := reopened.RecoverTranscribed(agent.HeadlessTranscriptIndex{
		Turns: map[string]agent.HeadlessTranscriptTurn{
			"start-done": {TurnID: start.Turn.ID, StableTurnID: start.Turn.ID, User: true},
		},
		Completions: map[string]agent.HeadlessCompletion{
			start.Turn.ID: {Status: schema.TurnCompleted},
		},
	})
	if err != nil {
		t.Fatalf("RecoverTranscribed: %v", err)
	}
	if len(recovery.Outcomes) != 0 {
		t.Fatalf("recovery outcomes = %+v, want none for a turn whose completion is on disk", recovery.Outcomes)
	}
	if _, pending := reopened.QueueProjection(); len(pending) != 0 {
		t.Fatalf("pending after recovery = %+v, want none", pending)
	}
	replay, err := reopened.AcceptTurnStart(appwire.TurnStartParams{
		ClientMutationID:   "start-done",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("finished"),
	}, schema.SessionActor{Kind: "human"}, false)
	if err != nil {
		t.Fatalf("replay start: %v", err)
	}
	if replay.Turn.Status != appwire.TurnStatusCompleted {
		t.Fatalf("replayed completed start = %+v, want completed", replay)
	}
	if _, err := reopened.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID:   "queue-after",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("next"),
	}, schema.SessionActor{Kind: "human"}); err != nil {
		t.Fatalf("queue after recovery: %v", err)
	}
	if _, ok, err := reopened.ClaimNextTurn(false); err != nil || !ok {
		t.Fatalf("ClaimNextTurn after recovery ok=%t err=%v, want the fresh queue entry", ok, err)
	}
}

func TestHeadlessRecoveryStartOutcomeSurvivesReplayUntilAcknowledged(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	store := openHeadlessStore(t, stateDir)
	acceptHeadlessStart(t, store, "start-unrecorded", "unrecorded work")
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("claim = %+v ok=%t err=%v", claim, ok, err)
	}
	if claim.ClientMutationID != "start-unrecorded" {
		t.Fatalf("claim = %+v", claim)
	}
	died := make(chan struct{})
	go func() {
		defer close(died)
		_, err := store.InterruptTurn(appwire.TurnInterruptParams{
			ClientMutationID: "stop-unrecorded", ExpectedInstanceID: headlessSessionID,
		}, agent.HeadlessInterruptSample{Running: true, CancelAndWait: runtime.Goexit})
		t.Errorf("the owner outlived its Stop: %v", err)
	}()
	<-died
	store = openHeadlessStore(t, stateDir)
	index := agent.HeadlessTranscriptIndex{
		Turns:       map[string]agent.HeadlessTranscriptTurn{},
		Completions: map[string]agent.HeadlessCompletion{},
	}
	first, err := store.RecoverTranscribed(index)
	if err != nil {
		t.Fatalf("RecoverTranscribed: %v", err)
	}
	if len(first.Outcomes) != 1 || first.Outcomes[0].WriteUserText != "unrecorded work" || first.Outcomes[0].Status != "interrupted" {
		t.Fatalf("first outcomes = %+v", first.Outcomes)
	}
	second, err := store.RecoverTranscribed(index)
	if err != nil {
		t.Fatalf("second RecoverTranscribed: %v", err)
	}
	if len(second.Outcomes) != 1 || second.Outcomes[0] != first.Outcomes[0] {
		t.Fatalf("recovery outcome lost across replay: %+v", second.Outcomes)
	}
}

// One revision names one queue. The queue a recovery leaves is the next owner's,
// so its revision is one more than the last owner's, whatever was moved.
func TestHeadlessRecoveryRaisesTheQueueRevisionOnce(t *testing.T) {
	t.Parallel()
	for name, claimed := range map[string]bool{"a message that still waits": false, "a message that its owner had claimed": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stateDir := t.TempDir()
			store := openHeadlessStore(t, stateDir)
			if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
				ClientMutationID: "queued", ExpectedInstanceID: headlessSessionID, Input: headlessTextInput("queued"),
			}, schema.SessionActor{Kind: "human"}); err != nil {
				t.Fatal(err)
			}
			if claimed {
				if claim, ok, err := store.ClaimNextTurn(false); err != nil || !ok {
					t.Fatalf("claim = %+v ok=%t err=%v", claim, ok, err)
				}
			}
			left, _ := store.QueueProjection()

			reopened := openHeadlessStore(t, stateDir)
			if _, err := reopened.RecoverTranscribed(agent.HeadlessTranscriptIndex{}); err != nil {
				t.Fatal(err)
			}
			if queue, _ := reopened.QueueProjection(); queue.Depth != 1 || queue.Revision != left.Revision+1 {
				t.Fatalf("queue after recovery = %+v, want the message in revision %d", queue, left.Revision+1)
			}
		})
	}
}

func incorporateDaemonStart(t *testing.T, store *agent.HeadlessClientMutationStore) (appwire.TurnStartResponse, agent.HeadlessInputClaim) {
	t.Helper()
	start := acceptHeadlessStart(t, store, "start", "first")
	first, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || first.ClientMutationID != "start" {
		t.Fatalf("start claim = %+v ok=%t err=%v", first, ok, err)
	}
	if err := store.IncorporateClaim(first); err != nil {
		t.Fatalf("IncorporateClaim start: %v", err)
	}
	return start, first
}

func TestHeadlessDaemonSteeringCarrierAndKind(t *testing.T) {
	store := openHeadlessStore(t, t.TempDir())
	if err := store.AcceptDaemonSteer("current task reminder", events.SteeringKindCurrentTask); err != nil {
		t.Fatalf("AcceptDaemonSteer: %v", err)
	}
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("ClaimNextTurn = %+v ok=%t err=%v", claim, ok, err)
	}
	if claim.Kind != agent.HeadlessInputSteering || claim.Text != "current task reminder" || len(claim.Steering) != 1 {
		t.Fatalf("carrier claim = %+v", claim)
	}
	steer := claim.Steering[0]
	if steer.Text != "current task reminder" || steer.SteeringKind != events.SteeringKindCurrentTask || steer.Source != "" {
		t.Fatalf("daemon steering input = %+v", steer)
	}
	turn := agent.HeadlessSteeringTurn(steer, claim.TurnID)
	if turn.SteeringKind != events.SteeringKindCurrentTask || turn.SteeringSource != "" {
		t.Fatalf("daemon steering turn = %+v", turn)
	}
	if turn.Authorship != nil || len(turn.ConversationInputIDs) != 0 {
		t.Fatalf("daemon steering turn carries human provenance: %+v", turn)
	}
	if err := store.IncorporateClaim(claim); err != nil {
		t.Fatalf("IncorporateClaim: %v", err)
	}
	if err := store.CompleteTurn(claim, "terminal"); err != nil {
		t.Fatalf("CompleteTurn: %v", err)
	}
	if next, ok, err := store.ClaimNextTurn(false); err != nil || ok {
		t.Fatalf("next claim = %+v ok=%t err=%v, want idle", next, ok, err)
	}
}

func TestHeadlessDaemonSteeringRidesQueueTurnAndPreservesOrder(t *testing.T) {
	store := openHeadlessStore(t, t.TempDir())
	start, first := incorporateDaemonStart(t, store)
	if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID: "queue", ExpectedInstanceID: headlessSessionID,
		Input: []appwire.InputItem{{Type: "text", Text: "queued"}},
	}, schema.SessionActor{Kind: "human"}); err != nil {
		t.Fatalf("AcceptTurnQueue: %v", err)
	}
	if err := store.AcceptDaemonSteer("next task", events.SteeringKindCurrentTask); err != nil {
		t.Fatalf("AcceptDaemonSteer first: %v", err)
	}
	if err := store.AcceptDaemonSteer("all done", events.SteeringKindTasksDone); err != nil {
		t.Fatalf("AcceptDaemonSteer second: %v", err)
	}
	if err := store.CompleteTurn(first, "terminal"); err != nil {
		t.Fatalf("CompleteTurn first: %v", err)
	}
	next, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || next.Kind != agent.HeadlessInputQueue || next.Text != "queued" {
		t.Fatalf("queue claim = %+v ok=%t err=%v", next, ok, err)
	}
	if len(next.Steering) != 2 || next.Steering[0].Text != "next task" || next.Steering[1].Text != "all done" {
		t.Fatalf("steering riding queue head = %+v", next.Steering)
	}
	if next.Steering[0].SteeringKind != events.SteeringKindCurrentTask || next.Steering[1].SteeringKind != events.SteeringKindTasksDone {
		t.Fatalf("steering kinds = %+v", next.Steering)
	}
	if err := store.IncorporateClaim(next); err != nil {
		t.Fatalf("IncorporateClaim queue: %v", err)
	}
	if err := store.CompleteTurn(next, "terminal"); err != nil {
		t.Fatalf("CompleteTurn queue: %v", err)
	}
	if remaining, ok, err := store.ClaimNextTurn(false); err != nil || ok {
		t.Fatalf("daemon steering remained after incorporation: %+v ok=%t err=%v", remaining, ok, err)
	}
	if got := start.Receipt.ClientMutationID; got != "start" {
		t.Fatalf("start receipt = %+v", got)
	}
}

func TestHeadlessDaemonSteeringRecoveryDropsRecordedCarrier(t *testing.T) {
	store := openHeadlessStore(t, t.TempDir())
	if err := store.AcceptDaemonSteer("reminder", events.SteeringKindCurrentTask); err != nil {
		t.Fatalf("AcceptDaemonSteer: %v", err)
	}
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("ClaimNextTurn = %+v ok=%t err=%v", claim, ok, err)
	}
	recovery, err := store.RecoverTranscribed(agent.HeadlessTranscriptIndex{
		Turns: map[string]agent.HeadlessTranscriptTurn{
			claim.ClientMutationID: {TurnID: claim.TurnID, Steering: true},
		},
		Completions: map[string]agent.HeadlessCompletion{},
	})
	if err != nil {
		t.Fatalf("RecoverTranscribed: %v", err)
	}
	if len(recovery.Outcomes) != 1 || recovery.Outcomes[0].TurnID != claim.TurnID {
		t.Fatalf("recovery outcomes = %+v", recovery.Outcomes)
	}
	if next, ok, err := store.ClaimNextTurn(false); err != nil || ok {
		t.Fatalf("recorded daemon steering was replayed: %+v ok=%t err=%v", next, ok, err)
	}
}

func TestHeadlessHumanNoteSteeringKeepsKindAndStripping(t *testing.T) {
	store := openHeadlessStore(t, t.TempDir())
	if _, err := store.SetHumanNote("note-1", "saved note"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || claim.Kind != agent.HeadlessInputSteering || len(claim.Steering) != 1 {
		t.Fatalf("note steering claim = %+v ok=%t err=%v", claim, ok, err)
	}
	steer := claim.Steering[0]
	if steer.SteeringKind != events.SteeringKindHumanNote || steer.Source != events.SteeringSourceUser {
		t.Fatalf("note steering input = %+v", steer)
	}
	turn := agent.HeadlessSteeringTurn(steer, claim.TurnID)
	if turn.SteeringKind != events.SteeringKindHumanNote || turn.SteeringSource != events.SteeringSourceUser {
		t.Fatalf("note steering turn = %+v", turn)
	}
	if turn.Authorship == nil || len(turn.ConversationInputIDs) == 0 {
		t.Fatalf("note steering turn lacks user provenance: %+v", turn)
	}
}
func TestHeadlessSteeringTurnCarriesInheritedConversationInputIDs(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
	actor := schema.SessionActor{Kind: "human"}
	_, first := incorporateDaemonStart(t, store)
	for _, entry := range []struct{ id, text string }{{"queue-1", "one"}, {"queue-2", "two"}} {
		if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
			ClientMutationID: entry.id, ExpectedInstanceID: headlessSessionID,
			Input: []appwire.InputItem{{Type: "text", Text: entry.text}},
		}, actor); err != nil {
			t.Fatalf("queue %s: %v", entry.id, err)
		}
	}
	if _, err := store.AcceptTurnDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID: "drain-1", ExpectedInstanceID: headlessSessionID,
		ExpectedQueueRevision: 2, Input: []appwire.InputItem{{Type: "text", Text: "drained text"}},
	}, actor); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if err := store.CompleteTurn(first, "terminal"); err != nil {
		t.Fatal(err)
	}
	carrier, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || carrier.Kind != agent.HeadlessInputSteering || len(carrier.Steering) != 1 {
		t.Fatalf("drain carrier = %+v ok=%t err=%v", carrier, ok, err)
	}
	steer := carrier.Steering[0]
	for _, want := range []string{"client:drain-1", "client:queue-1", "client:queue-2"} {
		if !slices.Contains(steer.ConversationInputIDs, want) {
			t.Fatalf("steering input IDs = %v, missing %q", steer.ConversationInputIDs, want)
		}
	}
	turn := agent.HeadlessSteeringTurn(steer, carrier.TurnID)
	for _, want := range []string{"client:drain-1", "client:queue-1", "client:queue-2"} {
		if !slices.Contains(turn.ConversationInputIDs, want) {
			t.Fatalf("steering row IDs = %v, missing %q", turn.ConversationInputIDs, want)
		}
	}
}

func TestHeadlessConversationProvenanceRetiresCanceledQueueInput(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
	actor := schema.SessionActor{Kind: "human"}
	_, active := incorporateDaemonStart(t, store)
	queued, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID: "queue-cancel", ExpectedInstanceID: headlessSessionID,
		Input: []appwire.InputItem{{Type: "text", Text: "cancel me"}},
	}, actor)
	if err != nil {
		t.Fatalf("queue: %v", err)
	}
	message := headlessPeerMessage("hello")
	if delivery, err := store.AcceptPeerMessage(message, false); err != nil || delivery != appwire.SessionMessageNextStep {
		t.Fatalf("busy delivery = %q, %v", delivery, err)
	}
	if _, err := store.AcceptTurnCancelQueued(appwire.TurnCancelQueuedParams{
		ClientMutationID: "cancel-1", ExpectedInstanceID: headlessSessionID,
		ExpectedEntryID: queued.Receipt.QueueEntryIDs[0],
	}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	state := store.ConversationProvenance()
	if !slices.Contains(state.RetiredInputs, "client:queue-cancel") {
		t.Fatalf("retired inputs = %v, want canceled queue input", state.RetiredInputs)
	}
	if !slices.Contains(state.AdmittedInputs, "client:queue-cancel") || !slices.Contains(state.AdmittedInputs, "client:start") {
		t.Fatalf("admitted inputs = %v", state.AdmittedInputs)
	}
	if err := store.CompleteTurn(active, "terminal"); err != nil {
		t.Fatal(err)
	}
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || claim.ClientMutationID != message.ID || len(claim.Steering) != 1 {
		t.Fatalf("claim after cancellation = %+v ok=%t err=%v", claim, ok, err)
	}
}

func TestHeadlessDaemonSteerReplacesSupersededTaskReminders(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
	if err := store.AcceptDaemonSteer("current task", events.SteeringKindCurrentTask); err != nil {
		t.Fatal(err)
	}
	message := headlessPeerMessage("hello")
	if _, err := store.AcceptPeerMessage(message, false); err != nil {
		t.Fatal(err)
	}
	if err := store.AcceptDaemonSteer("unrelated notice", events.SteeringKindNotification); err != nil {
		t.Fatal(err)
	}
	if err := store.AcceptDaemonSteer("all done", events.SteeringKindTasksDone,
		events.SteeringKindCurrentTask, events.SteeringKindTasksDone); err != nil {
		t.Fatal(err)
	}
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("claim = %+v ok=%t err=%v", claim, ok, err)
	}
	if len(claim.Steering) != 3 || claim.Steering[0].ClientMutationID != message.ID || claim.Steering[0].Source != events.SteeringSourcePeer {
		t.Fatalf("claim after reminder replacement = %+v", claim)
	}
	var texts, kinds []string
	for _, steer := range claim.Steering[1:] {
		texts = append(texts, steer.Text)
		kinds = append(kinds, steer.SteeringKind)
	}
	if !slices.Equal(texts, []string{"unrelated notice", "all done"}) || !slices.Equal(kinds, []string{events.SteeringKindNotification, events.SteeringKindTasksDone}) {
		t.Fatalf("claimed steering texts=%v kinds=%v, want stale task reminder replaced", texts, kinds)
	}
}

func TestHeadlessInputBoundaryOrderAndSteeringCarrier(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
	actor := schema.SessionActor{Kind: "human"}

	start := acceptHeadlessStart(t, store, "start-order", "work")
	startClaim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("claim start = %+v ok=%t err=%v", startClaim, ok, err)
	}
	if err := store.IncorporateClaim(startClaim); err != nil {
		t.Fatalf("IncorporateClaim start: %v", err)
	}

	if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID:   "queue-a",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("queued one"),
	}, actor); err != nil {
		t.Fatalf("queue a: %v", err)
	}
	if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID:   "queue-b",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("queued two"),
	}, actor); err != nil {
		t.Fatalf("queue b: %v", err)
	}
	steer, err := store.AcceptTurnSteer(appwire.TurnSteerParams{
		ClientMutationID:   "steer-a",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("steer now"),
	}, actor)
	if err != nil {
		t.Fatalf("steer a: %v", err)
	}
	if steer.Receipt.TurnID == "" || steer.Receipt.TurnID == start.Turn.ID {
		t.Fatalf("steer receipt = %+v, want its own reserved turn id", steer.Receipt)
	}
	if _, ok, err := store.ClaimNextTurn(false); err != nil || ok {
		t.Fatalf("claim while active ok=%t err=%v, want none", ok, err)
	}
	if err := store.CompleteTurn(startClaim, "terminal"); err != nil {
		t.Fatalf("CompleteTurn start: %v", err)
	}

	first, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || first.Kind != agent.HeadlessInputQueue || first.ClientMutationID != "queue-a" {
		t.Fatalf("boundary claim = %+v ok=%t err=%v, want queue-a", first, ok, err)
	}
	if first.Text != "queued one" || len(first.Steering) != 1 ||
		first.Steering[0].ClientMutationID != "steer-a" || first.Steering[0].Text != "steer now" ||
		first.Steering[0].StableTurnID != steer.Receipt.TurnID {
		t.Fatalf("boundary claim = %+v, want queue-a plus pending steering in order", first)
	}
	if err := store.IncorporateClaim(first); err != nil {
		t.Fatalf("IncorporateClaim queue-a: %v", err)
	}
	queue, pending := store.QueueProjection()
	if queue.Depth != 1 || queue.Texts[0] != "queued two" {
		t.Fatalf("queue after queue-a claim = %+v, want queue-b left", queue)
	}
	for _, p := range pending {
		if p.ClientMutationID == "steer-a" {
			t.Fatalf("steer-a still pending after incorporation: %+v", pending)
		}
	}
	if err := store.CompleteTurn(first, "terminal"); err != nil {
		t.Fatalf("CompleteTurn queue-a: %v", err)
	}

	second, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || second.Kind != agent.HeadlessInputQueue || second.ClientMutationID != "queue-b" {
		t.Fatalf("second boundary claim = %+v ok=%t err=%v, want queue-b", second, ok, err)
	}
	if len(second.Steering) != 0 {
		t.Fatalf("queue-b inherited steering: %+v", second)
	}
	if err := store.IncorporateClaim(second); err != nil {
		t.Fatalf("IncorporateClaim queue-b: %v", err)
	}
	if err := store.CompleteTurn(second, "terminal"); err != nil {
		t.Fatalf("CompleteTurn queue-b: %v", err)
	}

	carrierA, err := store.AcceptTurnSteer(appwire.TurnSteerParams{
		ClientMutationID:   "carrier-a",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("change course"),
	}, actor)
	if err != nil {
		t.Fatalf("carrier-a: %v", err)
	}
	carrierB, err := store.AcceptTurnSteer(appwire.TurnSteerParams{
		ClientMutationID:   "carrier-b",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("and hurry"),
	}, actor)
	if err != nil {
		t.Fatalf("carrier-b: %v", err)
	}
	carrier, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || carrier.Kind != agent.HeadlessInputSteering {
		t.Fatalf("carrier claim = %+v ok=%t err=%v, want a steering carrier", carrier, ok, err)
	}
	if carrier.ClientMutationID != "carrier-a" || carrier.TurnID != carrierA.Receipt.TurnID ||
		carrier.Text != "change course\n\nand hurry" || len(carrier.Steering) != 2 ||
		carrier.Steering[0].ClientMutationID != "carrier-a" ||
		carrier.Steering[1].ClientMutationID != "carrier-b" ||
		carrier.Steering[1].StableTurnID != carrierB.Receipt.TurnID {
		t.Fatalf("carrier claim = %+v, want both pending steers in order on the head steer's turn", carrier)
	}
	if _, ok, err := store.ClaimNextTurn(false); err != nil || ok {
		t.Fatalf("claim with carrier active ok=%t err=%v, want none", ok, err)
	}
	if err := store.IncorporateClaim(carrier); err != nil {
		t.Fatalf("IncorporateClaim carrier: %v", err)
	}
	_, pending = store.QueueProjection()
	if len(pending) != 0 {
		t.Fatalf("pending after carrier incorporation = %+v, want steers finalized", pending)
	}
	if err := store.CompleteTurn(carrier, "terminal"); err != nil {
		t.Fatalf("CompleteTurn carrier: %v", err)
	}
	if _, ok, err := store.ClaimNextTurn(false); err != nil || ok {
		t.Fatalf("claim after carrier complete ok=%t err=%v, want none", ok, err)
	}
}

func headlessPeerMessage(text string) agent.PeerMessage {
	return agent.PeerMessage{ID: "m1", FromRef: "local:sender", FromName: "Sender", FromProject: "evener", Text: text}
}

func TestHeadlessPeerMessageWaitsBehindAPendingQuestion(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
	delivery, err := store.AcceptPeerMessage(headlessPeerMessage("use postgres"), true)
	if err != nil || delivery != appwire.SessionMessageWaitingForUser {
		t.Fatalf("AcceptPeerMessage = %q, %v, want %q", delivery, err, appwire.SessionMessageWaitingForUser)
	}
	if claim, ok, err := store.ClaimNextTurn(true); err != nil || ok {
		t.Fatalf("claim = %+v ok=%t err=%v, want none while the question waits", claim, ok, err)
	}
	if err := store.AcceptDaemonSteer("a job finished", events.SteeringKindNotification); err != nil {
		t.Fatal(err)
	}
	claim, ok, err := store.ClaimNextTurn(true)
	if err != nil || !ok || len(claim.Steering) != 1 || claim.Steering[0].Source == events.SteeringSourcePeer || claim.ClientMutationID == "m1" {
		t.Fatalf("claim = %+v ok=%t err=%v, want only the daemon's notice", claim, ok, err)
	}
}

// The user's answer releases the messages that waited behind the question, so
// the turn that answers also reads them.
func TestHeadlessAnswerCarriesTheMessagesItReleases(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
	if _, err := store.AcceptPeerMessage(headlessPeerMessage("use postgres"), true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AcceptTurnSteer(appwire.TurnSteerParams{
		ClientMutationID: "answer", Input: headlessTextInput("sqlite"),
	}, schema.SessionActor{Kind: "human"}); err != nil {
		t.Fatal(err)
	}
	claim, ok, err := store.ClaimNextTurn(true)
	if err != nil || !ok || len(claim.Steering) != 2 || claim.ClientMutationID != "answer" {
		t.Fatalf("claim = %+v ok=%t err=%v, want the answer and the message it releases", claim, ok, err)
	}
}

func TestPeerMessageIsNotShownAsUnsentUserInput(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
	if _, err := store.AcceptPeerMessage(headlessPeerMessage("hello"), false); err != nil {
		t.Fatalf("AcceptPeerMessage: %v", err)
	}
	if _, pending := store.QueueProjection(); len(pending) != 0 {
		t.Fatalf("pending = %+v, want none", pending)
	}
}

func TestHeadlessPeerMessageIsDeliveredOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := openHeadlessStore(t, dir)
	message := headlessPeerMessage("hello")
	message.Provenance = provenance.WithSessionMessage(nil, message.FromRef, message.ID)
	delivery, err := store.AcceptPeerMessage(message, false)
	if err != nil || delivery != appwire.SessionMessageWoken {
		t.Fatalf("AcceptPeerMessage = %q, %v", delivery, err)
	}
	store = openHeadlessStore(t, dir)
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || len(claim.Steering) != 1 || claim.ClientMutationID != message.ID || provenance.SessionMessages(claim.Steering[0].Provenance) != 1 {
		t.Fatalf("ClaimNextTurn = %+v ok=%t err=%v", claim, ok, err)
	}
	if replay, err := store.AcceptPeerMessage(message, true); err != nil || replay != delivery {
		t.Fatalf("in-flight replay = %q, %v", replay, err)
	}
	turn := agent.HeadlessSteeringTurn(claim.Steering[0], claim.TurnID)
	if turn.SteeringSource != events.SteeringSourcePeer || turn.Authorship != nil || len(turn.ConversationInputIDs) != 0 {
		t.Fatalf("headless peer turn = %+v, want peer source and no human authorship", turn)
	}
	if err := store.IncorporateClaim(claim); err != nil {
		t.Fatalf("IncorporateClaim: %v", err)
	}
	if err := store.CompleteTurn(claim, "terminal"); err != nil {
		t.Fatalf("CompleteTurn: %v", err)
	}
	store = openHeadlessStore(t, dir)
	if replay, err := store.AcceptPeerMessage(message, true); err != nil || replay != delivery {
		t.Fatalf("historical replay = %q, %v", replay, err)
	}
	if claim, ok, err := store.ClaimNextTurn(false); err != nil || ok {
		t.Fatalf("second claim = %+v ok=%t err=%v, want none", claim, ok, err)
	}
}

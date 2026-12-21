package agent

import (
	"context"
	"errors"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func acceptHeadlessStart(t *testing.T, store *HeadlessClientMutationStore, id, text string, requireIdle bool) appwire.TurnStartResponse {
	t.Helper()
	response, err := store.AcceptTurnStart(appwire.TurnStartParams{
		ClientMutationID:   id,
		ExpectedInstanceID: headlessSessionID,
		RequireIdle:        requireIdle,
		Input:              headlessTextInput(text),
	}, schema.SessionActor{Kind: "human"}, false)
	if err != nil {
		t.Fatalf("AcceptTurnStart(%s): %v", id, err)
	}
	return response
}

func TestHeadlessInputStartClaimCompleteAndReplay(t *testing.T) {
	t.Parallel()
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})

	start := acceptHeadlessStart(t, store, "start-1", "hello", false)
	if start.Turn.ID == "" || start.Turn.Status != appwire.TurnStatusInProgress ||
		start.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("start = %+v, want an in-progress turn with a pending receipt", start)
	}

	if _, err := store.AcceptTurnStart(appwire.TurnStartParams{
		ClientMutationID:   "start-2",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("while active"),
	}, schema.SessionActor{Kind: "human"}, false); err == nil {
		t.Fatal("second start while a turn is active succeeded")
	} else {
		requireWireCode(t, err, appwire.CodeConflict)
	}

	claim, ok, err := store.ClaimNextTurn()
	if err != nil || !ok {
		t.Fatalf("ClaimNextTurn = %+v ok=%t err=%v, want the accepted start", claim, ok, err)
	}
	if claim.Kind != HeadlessInputStart || claim.ClientMutationID != "start-1" ||
		claim.TurnID != start.Turn.ID || claim.Text != "hello" || len(claim.Steering) != 0 {
		t.Fatalf("claim = %+v, want start-1 turn %s", claim, start.Turn.ID)
	}
	if _, ok, err := store.ClaimNextTurn(); err != nil || ok {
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
	if _, ok, err := store.ClaimNextTurn(); err != nil || ok {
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
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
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

	// A fresh non-idle start clears the holds and runs before the queue.
	start := acceptHeadlessStart(t, store, "start-first", "start now", false)
	claim, ok, err := store.ClaimNextTurn()
	if err != nil || !ok || claim.Kind != HeadlessInputStart || claim.ClientMutationID != "start-first" {
		t.Fatalf("first claim = %+v ok=%t err=%v, want the start ahead of the queue", claim, ok, err)
	}
	if claim.TurnID != start.Turn.ID {
		t.Fatalf("claim turn = %q, want %q", claim.TurnID, start.Turn.ID)
	}
	if err := store.IncorporateClaim(claim); err != nil {
		t.Fatalf("IncorporateClaim start: %v", err)
	}
	if err := store.CompleteTurn(claim, "terminal"); err != nil {
		t.Fatalf("CompleteTurn start: %v", err)
	}

	next, ok, err := store.ClaimNextTurn()
	if err != nil || !ok || next.Kind != HeadlessInputQueue || next.ClientMutationID != "queue-idle" || next.Text != "queued first" {
		t.Fatalf("queued claim = %+v ok=%t err=%v, want queue-idle next", next, ok, err)
	}
	if err := store.IncorporateClaim(next); err != nil {
		t.Fatalf("IncorporateClaim queue: %v", err)
	}
	if err := store.CompleteTurn(next, "terminal"); err != nil {
		t.Fatalf("CompleteTurn queue: %v", err)
	}
}

func TestHeadlessInputBoundaryOrderAndSteeringCarrier(t *testing.T) {
	t.Parallel()
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	actor := schema.SessionActor{Kind: "human"}

	start := acceptHeadlessStart(t, store, "start-order", "work", false)
	startClaim, ok, err := store.ClaimNextTurn()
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
	if _, ok, err := store.ClaimNextTurn(); err != nil || ok {
		t.Fatalf("claim while active ok=%t err=%v, want none", ok, err)
	}
	if err := store.CompleteTurn(startClaim, "terminal"); err != nil {
		t.Fatalf("CompleteTurn start: %v", err)
	}

	first, ok, err := store.ClaimNextTurn()
	if err != nil || !ok || first.Kind != HeadlessInputQueue || first.ClientMutationID != "queue-a" {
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

	second, ok, err := store.ClaimNextTurn()
	if err != nil || !ok || second.Kind != HeadlessInputQueue || second.ClientMutationID != "queue-b" {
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
	carrier, ok, err := store.ClaimNextTurn()
	if err != nil || !ok || carrier.Kind != HeadlessInputSteering {
		t.Fatalf("carrier claim = %+v ok=%t err=%v, want a steering carrier", carrier, ok, err)
	}
	if carrier.ClientMutationID != "carrier-a" || carrier.TurnID != carrierA.Receipt.TurnID ||
		carrier.Text != "change course\n\nand hurry" || len(carrier.Steering) != 2 ||
		carrier.Steering[0].ClientMutationID != "carrier-a" ||
		carrier.Steering[1].ClientMutationID != "carrier-b" ||
		carrier.Steering[1].StableTurnID != carrierB.Receipt.TurnID {
		t.Fatalf("carrier claim = %+v, want both pending steers in order on the head steer's turn", carrier)
	}
	if _, ok, err := store.ClaimNextTurn(); err != nil || ok {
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
	if _, ok, err := store.ClaimNextTurn(); err != nil || ok {
		t.Fatalf("claim after carrier complete ok=%t err=%v, want none", ok, err)
	}
}

func TestHeadlessInputInterruptParksAndFreshInputReleases(t *testing.T) {
	t.Parallel()
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	actor := schema.SessionActor{Kind: "human"}

	acceptHeadlessStart(t, store, "start-stop", "long work", false)
	active, ok, err := store.ClaimNextTurn()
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
	stop, err := store.InterruptTurn(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID:   "stop-1",
		ExpectedInstanceID: headlessSessionID,
	}, HeadlessInterruptSample{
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
	if _, ok, err := store.ClaimNextTurn(); err != nil || ok {
		t.Fatalf("claim while parked ok=%t err=%v, want none", ok, err)
	}

	replay, err := store.InterruptTurn(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID:   "stop-1",
		ExpectedInstanceID: headlessSessionID,
	}, HeadlessInterruptSample{})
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
	parked, ok, err := store.ClaimNextTurn()
	if err != nil || !ok || parked.Kind != HeadlessInputQueue || parked.ClientMutationID != "queue-parked" {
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
	next, ok, err := store.ClaimNextTurn()
	if err != nil || !ok || next.ClientMutationID != "queue-fresh" {
		t.Fatalf("next claim = %+v ok=%t err=%v, want queue-fresh", next, ok, err)
	}
	if err := store.IncorporateClaim(next); err != nil {
		t.Fatalf("IncorporateClaim fresh: %v", err)
	}
	if err := store.CompleteTurn(next, "terminal"); err != nil {
		t.Fatalf("CompleteTurn fresh: %v", err)
	}

	if _, err := store.InterruptTurn(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID:   "stop-idle",
		ExpectedInstanceID: headlessSessionID,
	}, HeadlessInterruptSample{}); err == nil {
		t.Fatal("idle interrupt succeeded")
	} else {
		requireWireCode(t, err, appwire.CodeConflict)
	}
	if _, err := store.InterruptTurn(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID:   "stop-idle",
		ExpectedInstanceID: headlessSessionID,
	}, HeadlessInterruptSample{}); err == nil {
		t.Fatal("replayed idle interrupt succeeded")
	} else {
		requireWireCode(t, err, appwire.CodeConflict)
	}
}

// A client disconnect after a Stop's durable reservation must not abandon the
// admitted Stop: its fence blocks the input store, and a retry that took over
// would report applied instead of replayed.
func TestHeadlessInputInterruptCompletesAfterCallerContextCanceled(t *testing.T) {
	t.Parallel()
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	acceptHeadlessStart(t, store, "start-cancelled-stop", "long work", false)
	active, ok, err := store.ClaimNextTurn()
	if err != nil || !ok {
		t.Fatalf("claim start = %+v ok=%t err=%v", active, ok, err)
	}
	if err := store.IncorporateClaim(active); err != nil {
		t.Fatalf("IncorporateClaim start: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	store.store.faults.AfterReservation = func() error {
		cancel()
		return nil
	}
	defer func() {
		store.store.faults.AfterReservation = nil
		cancel()
	}()
	cancelCalled := false
	stopParams := appwire.TurnInterruptParams{
		ClientMutationID:   "stop-cancelled",
		ExpectedInstanceID: headlessSessionID,
	}
	stop, err := store.InterruptTurn(ctx, stopParams, HeadlessInterruptSample{
		Running:           true,
		SessionProcessing: true,
		ExecutionRunning:  true,
		ExecutionTurnID:   active.TurnID,
		CancelAndWait: func() {
			cancelCalled = true
			if err := store.CompleteTurn(active, "interrupted"); err != nil {
				t.Errorf("CompleteTurn from cancel: %v", err)
			}
		},
	})
	if err != nil {
		t.Fatalf("InterruptTurn with canceled caller context: %v", err)
	}
	if !cancelCalled {
		t.Fatal("interrupt abandoned its cancel callback after the caller disconnected")
	}
	if stop.Receipt.Disposition != appwire.MutationDispositionApplied || stop.Receipt.TurnID != active.TurnID {
		t.Fatalf("stop receipt = %+v, want applied on %s", stop.Receipt, active.TurnID)
	}
	if fence := store.store.snapshot().InterruptFence; fence != nil {
		t.Fatalf("interrupt fence after disconnect = %+v, want cleared", fence)
	}

	replay, err := store.InterruptTurn(context.Background(), stopParams, HeadlessInterruptSample{})
	if err != nil {
		t.Fatalf("replay InterruptTurn: %v", err)
	}
	if replay.Receipt.Disposition != appwire.MutationDispositionReplayed || replay.Receipt.TurnID != active.TurnID {
		t.Fatalf("replayed stop = %+v, want replayed for %s", replay, active.TurnID)
	}
}

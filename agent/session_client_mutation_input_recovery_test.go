package agent

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func TestHeadlessRecoveryRecordedSteeringCarrierIsFinalized(t *testing.T) {
	t.Parallel()
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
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
	if err != nil || !ok || claim.Kind != HeadlessInputSteering {
		t.Fatalf("carrier claim = %+v ok=%t err=%v", claim, ok, err)
	}

	// The transcript holds the steering row but the owner died before the
	// carrier completed.
	reopened, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := reopened.RecoverTranscribed(HeadlessTranscriptIndex{
		Turns: map[string]HeadlessTranscriptTurn{
			"steer-crash": {TurnID: claim.TurnID, StableTurnID: steer.Receipt.TurnID, Steering: true},
		},
		Completions: map[string]HeadlessCompletion{},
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
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	actor := schema.SessionActor{Kind: "human"}
	if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID:   "queue-crash",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("do later"),
	}, actor); err != nil {
		t.Fatalf("queue: %v", err)
	}
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || claim.Kind != HeadlessInputQueue {
		t.Fatalf("queue claim = %+v ok=%t err=%v", claim, ok, err)
	}

	reopened, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := reopened.RecoverTranscribed(HeadlessTranscriptIndex{})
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
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	actor := schema.SessionActor{Kind: "human"}

	dispatched := acceptHeadlessStart(t, store, "start-dispatched", "was running", false)
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("claim start = %+v ok=%t err=%v", claim, ok, err)
	}
	if err := store.IncorporateClaim(claim); err != nil {
		t.Fatalf("IncorporateClaim: %v", err)
	}

	reopened, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := reopened.RecoverTranscribed(HeadlessTranscriptIndex{
		Turns: map[string]HeadlessTranscriptTurn{
			"start-dispatched": {
				TurnID:       dispatched.Turn.ID,
				StableTurnID: dispatched.Turn.ID,
				User:         true,
			},
		},
		Completions: map[string]HeadlessCompletion{},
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

func TestHeadlessRecoveryPreDispatchStartSettlesInterrupted(t *testing.T) {
	t.Parallel()
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	actor := schema.SessionActor{Kind: "human"}

	predispatch := acceptHeadlessStart(t, store, "start-predispatch", "never recorded", false)
	preClaim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || preClaim.TurnID != predispatch.Turn.ID {
		t.Fatalf("claim predispatch = %+v ok=%t err=%v", preClaim, ok, err)
	}

	reopened, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := reopened.RecoverTranscribed(HeadlessTranscriptIndex{})
	if err != nil {
		t.Fatalf("RecoverTranscribed: %v", err)
	}
	if len(recovery.Outcomes) != 1 {
		t.Fatalf("recovery outcomes = %+v, want the predispatch start", recovery.Outcomes)
	}
	preOutcome := recovery.Outcomes[0]
	if preOutcome.TurnID != predispatch.Turn.ID || preOutcome.ClientMutationID != "start-predispatch" ||
		preOutcome.Status != "interrupted" || preOutcome.WriteUserText != "never recorded" {
		t.Fatalf("predispatch outcome = %+v, want interrupted with the user text to record", preOutcome)
	}
	if _, pending := reopened.QueueProjection(); len(pending) != 0 {
		t.Fatalf("pending after recovery = %+v, want none", pending)
	}
	preReplay, err := reopened.AcceptTurnStart(appwire.TurnStartParams{
		ClientMutationID:   "start-predispatch",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("never recorded"),
	}, actor, false)
	if err != nil {
		t.Fatalf("replay predispatch start: %v", err)
	}
	if preReplay.Turn.Status != appwire.TurnStatusInterrupted {
		t.Fatalf("replayed predispatch start = %+v, want interrupted", preReplay)
	}
}

func TestHeadlessRecoveryCompletedTranscriptFinalizesWithoutOutcome(t *testing.T) {
	t.Parallel()
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	start := acceptHeadlessStart(t, store, "start-done", "finished", false)
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("claim = %+v ok=%t err=%v", claim, ok, err)
	}
	if err := store.IncorporateClaim(claim); err != nil {
		t.Fatal(err)
	}

	reopened, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := reopened.RecoverTranscribed(HeadlessTranscriptIndex{
		Turns: map[string]HeadlessTranscriptTurn{
			"start-done": {TurnID: start.Turn.ID, StableTurnID: start.Turn.ID, User: true},
		},
		Completions: map[string]HeadlessCompletion{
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

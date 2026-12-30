package admission_test

import (
	"runtime"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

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

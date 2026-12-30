package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"runtime"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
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
	reopened := reopenHeadlessStore(t, stateDir)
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

	reopened := reopenHeadlessStore(t, stateDir)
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

	reopened := reopenHeadlessStore(t, stateDir)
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

func TestHeadlessRecoveryReturnsUnrecordedClaimedStart(t *testing.T) {
	t.Parallel()
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	accepted := acceptHeadlessStart(t, store, "start", "never recorded", false)
	reopened := reopenHeadlessStore(t, stateDir)
	waiting := reopened.store.Snapshot()
	// However often an owner dies in this moment, it leaves the start as it was
	// accepted.
	for range 2 {
		claim, ok, err := reopened.ClaimNextTurn(false)
		if err != nil || !ok || claim.TurnID != accepted.Turn.ID {
			t.Fatalf("claim = %+v ok=%t err=%v", claim, ok, err)
		}
		reopened = reopenHeadlessStore(t, stateDir)
		recovery, err := reopened.RecoverTranscribed(HeadlessTranscriptIndex{})
		if err != nil {
			t.Fatalf("RecoverTranscribed: %v", err)
		}
		if len(recovery.Outcomes) != 0 {
			t.Fatalf("recovery outcomes = %+v, want none for a start that was not sent", recovery.Outcomes)
		}
		left := reopened.store.Snapshot()
		if !reflect.DeepEqual(left.PendingExecutions, waiting.PendingExecutions) || !reflect.DeepEqual(left.Journal, waiting.Journal) ||
			!reflect.DeepEqual(left.BudgetReservations, waiting.BudgetReservations) || left.AcceptedTurns != waiting.AcceptedTurns {
			t.Fatalf("after recovery the store holds %+v, want the start as it was accepted: %+v", left, waiting)
		}
	}
	replay, err := reopened.AcceptTurnStart(appwire.TurnStartParams{
		ClientMutationID:   "start",
		ExpectedInstanceID: headlessSessionID,
		Input:              headlessTextInput("never recorded"),
	}, schema.SessionActor{Kind: "human"}, false)
	if err != nil {
		t.Fatalf("replay start: %v", err)
	}
	if replay.Turn.ID != accepted.Turn.ID || replay.Turn.Status != appwire.TurnStatusInProgress ||
		replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replayed start = %+v, want the waiting turn %q", replay, accepted.Turn.ID)
	}
	again, ok, err := reopened.ClaimNextTurn(false)
	if err != nil || !ok || again.TurnID != accepted.Turn.ID || again.Text != "never recorded" {
		t.Fatalf("claim after recovery = %+v ok=%t err=%v, want the same turn", again, ok, err)
	}
	if err := reopened.IncorporateClaim(again); err != nil {
		t.Fatal(err)
	}
	if err := reopened.CompleteTurn(again, "terminal"); err != nil {
		t.Fatal(err)
	}
	if extra, ok, err := reopened.ClaimNextTurn(false); err != nil || ok {
		t.Fatalf("a second claim after recovery = %+v ok=%t err=%v, want none", extra, ok, err)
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

	reopened := reopenHeadlessStore(t, stateDir)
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

// A start that never reached the transcript was not sent, whether its owner had
// claimed it or not. It runs once, in the order of acceptance, unless a Stop
// named it.
func TestHeadlessRecoveryLeavesAnUnrecordedStartWaiting(t *testing.T) {
	t.Parallel()
	start := func(t *testing.T, store *HeadlessClientMutationStore, id string) string {
		t.Helper()
		return acceptHeadlessStart(t, store, id, id, false).Turn.ID
	}
	queue := func(t *testing.T, store *HeadlessClientMutationStore, id string) {
		t.Helper()
		if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
			ClientMutationID: id, ExpectedInstanceID: headlessSessionID, Input: headlessTextInput(id),
		}, schema.SessionActor{Kind: "human"}); err != nil {
			t.Fatalf("queue %s: %v", id, err)
		}
	}
	claim := func(t *testing.T, store *HeadlessClientMutationStore) HeadlessInputClaim {
		t.Helper()
		claimed, ok, err := store.ClaimNextTurn(false)
		if err != nil || !ok {
			t.Fatalf("claim = %+v ok=%t err=%v", claimed, ok, err)
		}
		return claimed
	}
	run := func(t *testing.T, store *HeadlessClientMutationStore) string {
		t.Helper()
		turnID := start(t, store, "running")
		if err := store.IncorporateClaim(claim(t, store)); err != nil {
			t.Fatal(err)
		}
		return turnID
	}
	for name, tc := range map[string]struct {
		// leave brings the store to where its owner died and names the turns the
		// transcript holds, by the message that opened each.
		leave   func(t *testing.T, store *HeadlessClientMutationStore) map[string]string
		settled []string
		runs    []string
	}{
		"behind the turn its owner died in": {
			leave: func(t *testing.T, store *HeadlessClientMutationStore) map[string]string {
				running := run(t, store)
				start(t, store, "first")
				queue(t, store, "second")
				start(t, store, "third")
				return map[string]string{"running": running}
			},
			settled: []string{"running uncertain"},
			runs:    []string{"first", "second", "third"},
		},
		"behind a claim that was never recorded": {
			leave: func(t *testing.T, store *HeadlessClientMutationStore) map[string]string {
				start(t, store, "running")
				claim(t, store)
				start(t, store, "first")
				return nil
			},
			runs: []string{"running", "first"},
		},
		"claimed, named by a Stop, and never recorded": {
			leave: func(t *testing.T, store *HeadlessClientMutationStore) map[string]string {
				start(t, store, "running")
				claimed := claim(t, store)
				start(t, store, "first")
				armStopFence(t, store, "stop", claimed.TurnID)
				return nil
			},
			settled: []string{"running interrupted"},
			runs:    []string{"first"},
		},
		"alone, naming the active slot": {
			leave: func(t *testing.T, store *HeadlessClientMutationStore) map[string]string {
				start(t, store, "first")
				return nil
			},
			runs: []string{"first"},
		},
		"recorded all the same": {
			leave: func(t *testing.T, store *HeadlessClientMutationStore) map[string]string {
				return map[string]string{"first": start(t, store, "first")}
			},
			settled: []string{"first uncertain"},
		},
		"named by a Stop": {
			leave: func(t *testing.T, store *HeadlessClientMutationStore) map[string]string {
				armStopFence(t, store, "stop", start(t, store, "first"))
				return nil
			},
			settled: []string{"first interrupted"},
		},
		"behind a turn that a Stop named": {
			leave: func(t *testing.T, store *HeadlessClientMutationStore) map[string]string {
				running := run(t, store)
				start(t, store, "first")
				armStopFence(t, store, "stop", running)
				return map[string]string{"running": running}
			},
			settled: []string{"running interrupted"},
			runs:    []string{"first"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
			index := HeadlessTranscriptIndex{Turns: map[string]HeadlessTranscriptTurn{}, Completions: map[string]HeadlessCompletion{}}
			for id, turnID := range tc.leave(t, store) {
				index.Turns[id] = HeadlessTranscriptTurn{TurnID: turnID, StableTurnID: turnID, User: true}
			}

			var settled, ran []string
			// The second restart finds everything as the first one left it.
			for range 2 {
				reopened := reopenHeadlessStore(t, stateDir)
				recovery, err := reopened.RecoverTranscribed(index)
				if err != nil {
					t.Fatal(err)
				}
				for _, outcome := range recovery.Outcomes {
					settled = append(settled, outcome.ClientMutationID+" "+outcome.Status)
					if err := reopened.AcknowledgeRecoveryOutcome(outcome); err != nil {
						t.Fatal(err)
					}
				}
				for {
					next, ok, err := reopened.ClaimNextTurn(false)
					if err != nil {
						t.Fatal(err)
					}
					if !ok {
						break
					}
					ran = append(ran, next.ClientMutationID)
					if err := reopened.IncorporateClaim(next); err != nil {
						t.Fatal(err)
					}
					if err := reopened.CompleteTurn(next, "terminal"); err != nil {
						t.Fatal(err)
					}
				}
			}
			if !slices.Equal(settled, tc.settled) || !slices.Equal(ran, tc.runs) {
				t.Fatalf("recovery settled %q and ran %q, want %q and %q", settled, ran, tc.settled, tc.runs)
			}
		})
	}
}

// One revision names one queue. The queue a recovery leaves is the next owner's,
// so its revision is one more than the last owner's, whatever was moved.
func TestHeadlessRecoveryRaisesTheQueueRevisionOnce(t *testing.T) {
	t.Parallel()
	for name, claimed := range map[string]bool{"a message that still waits": false, "a message that its owner had claimed": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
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

			reopened := reopenHeadlessStore(t, stateDir)
			if _, err := reopened.RecoverTranscribed(HeadlessTranscriptIndex{}); err != nil {
				t.Fatal(err)
			}
			if queue, _ := reopened.QueueProjection(); queue.Depth != 1 || queue.Revision != left.Revision+1 {
				t.Fatalf("queue after recovery = %+v, want the message in revision %d", queue, left.Revision+1)
			}
		})
	}
}

// armStopFence journals an accepted but unfinished interrupt of the turn.
func armStopFence(t *testing.T, store *HeadlessClientMutationStore, id, turnID string) {
	t.Helper()
	if err := store.store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: id, ExpectedTurnID: turnID}
		payload := json.RawMessage(`{"clientMutationId":"` + id + `"}`)
		payloadHash := sha256.Sum256(payload)
		snapshot.Journal[id] = mutationstore.Record{
			ClientMutationID:  id,
			Method:            mutationstore.MethodInterrupt,
			OperationState:    mutationstore.OperationInFlight,
			ExecutionState:    "interruptRequested",
			ProjectionState:   appwire.MutationProjectionReflected,
			Payload:           payload,
			PayloadHash:       hex.EncodeToString(payloadHash[:]),
			AttemptGeneration: 1,
		}
		snapshot.QueueHeld = true
		return nil
	}); err != nil {
		t.Fatalf("arm fence: %v", err)
	}
}

func TestHeadlessRecoveryInterruptFenceEmitsInterruptedOutcome(t *testing.T) {
	t.Parallel()
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	acceptHeadlessStart(t, store, "start-fenced", "work", false)
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("claim = %+v ok=%t err=%v", claim, ok, err)
	}
	if err := store.IncorporateClaim(claim); err != nil {
		t.Fatalf("IncorporateClaim: %v", err)
	}
	armStopFence(t, store, "stop-crash", claim.TurnID)
	index := HeadlessTranscriptIndex{
		Turns: map[string]HeadlessTranscriptTurn{
			"start-fenced":    {TurnID: claim.TurnID, User: true},
			"steer-on-fenced": {TurnID: claim.TurnID, Steering: true},
		},
		Completions: map[string]HeadlessCompletion{},
	}
	recovery, err := store.RecoverTranscribed(index)
	if err != nil {
		t.Fatalf("RecoverTranscribed: %v", err)
	}
	if len(recovery.Outcomes) != 1 || recovery.Outcomes[0].TurnID != claim.TurnID || recovery.Outcomes[0].Status != "interrupted" {
		t.Fatalf("fenced recovery outcomes = %+v, want one interrupted turn", recovery.Outcomes)
	}
	if _, pending := store.store.Snapshot().PendingExecutions["start-fenced"]; pending {
		t.Fatal("fenced turn stayed pending after recovery")
	}

	again, err := store.RecoverTranscribed(index)
	if err != nil {
		t.Fatalf("second RecoverTranscribed: %v", err)
	}
	if len(again.Outcomes) != 1 || again.Outcomes[0] != recovery.Outcomes[0] {
		t.Fatalf("unacknowledged outcome did not replay: %+v", again.Outcomes)
	}
	if err := store.AcknowledgeRecoveryOutcome(recovery.Outcomes[0]); err != nil {
		t.Fatalf("AcknowledgeRecoveryOutcome: %v", err)
	}
	completedIndex := index
	completedIndex.Completions = map[string]HeadlessCompletion{claim.TurnID: {Status: schema.TurnCompleted}}
	third, err := store.RecoverTranscribed(completedIndex)
	if err != nil {
		t.Fatalf("third RecoverTranscribed: %v", err)
	}
	if len(third.Outcomes) != 0 {
		t.Fatalf("acknowledged outcome replayed: %+v", third.Outcomes)
	}
}

func TestHeadlessRecoveryStopFenceHonorsRecordedCompletion(t *testing.T) {
	t.Parallel()
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	acceptHeadlessStart(t, store, "start-completed", "work", false)
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("claim = %+v ok=%t err=%v", claim, ok, err)
	}
	if err := store.IncorporateClaim(claim); err != nil {
		t.Fatalf("IncorporateClaim: %v", err)
	}
	armStopFence(t, store, "stop-after-complete", claim.TurnID)
	recovery, err := store.RecoverTranscribed(HeadlessTranscriptIndex{
		Turns: map[string]HeadlessTranscriptTurn{
			"start-completed": {TurnID: claim.TurnID, User: true},
		},
		Completions: map[string]HeadlessCompletion{claim.TurnID: {Status: schema.TurnCompleted}},
	})
	if err != nil {
		t.Fatalf("RecoverTranscribed: %v", err)
	}
	if len(recovery.Outcomes) != 0 {
		t.Fatalf("completed fenced turn emitted recovery outcomes: %+v", recovery.Outcomes)
	}
	snapshot := store.store.Snapshot()
	if snapshot.InterruptFence != nil {
		t.Fatal("fence survived recovery")
	}
	if record := snapshot.Journal["start-completed"]; record.ExecutionState != "terminal" {
		t.Fatalf("completed fenced turn record = %+v, want terminal", record)
	}
}

// A Stop that names a queued prompt whose user row is missing restores its
// original text as an interrupted turn when the claim was incorporated; an
// unincorporated claim stays held in the queue, and a recorded user row is not
// restored a second time.
func TestHeadlessRecoveryStopFenceQueuedPrompt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		incorporate   bool
		recorded      bool
		wantOutcome   bool
		wantWriteText string
		wantHeld      bool
	}{
		{
			name:          "incorporated without user row",
			incorporate:   true,
			wantOutcome:   true,
			wantWriteText: "queued prompt text",
		},
		{
			name:     "claimed and never incorporated",
			wantHeld: true,
		},
		{
			name:        "incorporated with recorded user row",
			incorporate: true,
			recorded:    true,
			wantOutcome: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
			if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
				ClientMutationID:   "queue-fenced",
				ExpectedInstanceID: headlessSessionID,
				Input:              headlessTextInput("queued prompt text"),
			}, schema.SessionActor{Kind: "human"}); err != nil {
				t.Fatalf("queue: %v", err)
			}
			claim, ok, err := store.ClaimNextTurn(false)
			if err != nil || !ok || claim.Kind != HeadlessInputQueue {
				t.Fatalf("queue claim = %+v ok=%t err=%v", claim, ok, err)
			}
			if tc.incorporate {
				if err := store.IncorporateClaim(claim); err != nil {
					t.Fatalf("IncorporateClaim: %v", err)
				}
			}
			armStopFence(t, store, "stop-queue", claim.TurnID)

			reopened := reopenHeadlessStore(t, stateDir)
			index := HeadlessTranscriptIndex{
				Turns:       map[string]HeadlessTranscriptTurn{},
				Completions: map[string]HeadlessCompletion{},
			}
			if tc.recorded {
				index.Turns["queue-fenced"] = HeadlessTranscriptTurn{
					TurnID: claim.TurnID, StableTurnID: claim.TurnID, User: true,
				}
			}
			recovery, err := reopened.RecoverTranscribed(index)
			if err != nil {
				t.Fatalf("RecoverTranscribed: %v", err)
			}
			if !tc.wantOutcome {
				if len(recovery.Outcomes) != 0 {
					t.Fatalf("recovery outcomes = %+v, want none for an unincorporated claim", recovery.Outcomes)
				}
			} else {
				if len(recovery.Outcomes) != 1 {
					t.Fatalf("recovery outcomes = %+v, want one interrupted queued turn", recovery.Outcomes)
				}
				outcome := recovery.Outcomes[0]
				if outcome.TurnID != claim.TurnID || outcome.ClientMutationID != "queue-fenced" ||
					outcome.Status != "interrupted" || outcome.WriteUserText != tc.wantWriteText {
					t.Fatalf("outcome = %+v, want interrupted queue-fenced with original text %q", outcome, tc.wantWriteText)
				}
				again, err := reopened.RecoverTranscribed(index)
				if err != nil {
					t.Fatalf("second RecoverTranscribed: %v", err)
				}
				if len(again.Outcomes) != 1 || again.Outcomes[0] != outcome {
					t.Fatalf("second recovery outcomes = %+v, want %+v", again.Outcomes, outcome)
				}
				if err := reopened.AcknowledgeRecoveryOutcome(outcome); err != nil {
					t.Fatalf("AcknowledgeRecoveryOutcome: %v", err)
				}
				if third, err := reopened.RecoverTranscribed(index); err != nil || len(third.Outcomes) != 0 {
					t.Fatalf("recovery after acknowledgment = %+v err=%v, want none", third, err)
				}
			}
			queue, pending := reopened.QueueProjection()
			if tc.wantHeld {
				if !reopened.store.Snapshot().QueueHeld || queue.Depth != 1 || queue.ClientMutationIDs[0] != "queue-fenced" ||
					len(pending) != 1 || pending[0].ExecutionState != "accepted" {
					t.Fatalf("held queue = %+v pending=%+v QueueHeld=%t, want queue-fenced held",
						queue, pending, reopened.store.Snapshot().QueueHeld)
				}
			} else if queue.Depth != 0 || len(pending) != 0 {
				t.Fatalf("queue after recovery = %+v pending=%+v, want empty", queue, pending)
			}
			if _, ok, err := reopened.ClaimNextTurn(false); err != nil || ok {
				t.Fatalf("ClaimNextTurn after recovery ok=%t err=%v, want nothing dispatched", ok, err)
			}
			if !tc.wantOutcome {
				return
			}
			replay, err := reopened.AcceptTurnQueue(appwire.TurnQueueParams{
				ClientMutationID:   "queue-fenced",
				ExpectedInstanceID: headlessSessionID,
				Input:              headlessTextInput("queued prompt text"),
			}, schema.SessionActor{Kind: "human"})
			if err != nil {
				t.Fatalf("replay queued mutation: %v", err)
			}
			if replay.Receipt.Disposition != appwire.MutationDispositionReplayed {
				t.Fatalf("replayed queued mutation = %+v, want replayed", replay)
			}
			if queue, _ := reopened.QueueProjection(); queue.Depth != 0 {
				t.Fatalf("queue after replay = %+v, want nothing queued", queue)
			}
			if _, ok, err := reopened.ClaimNextTurn(false); err != nil || ok {
				t.Fatalf("ClaimNextTurn after replay ok=%t err=%v, want nothing dispatched", ok, err)
			}
		})
	}
}

func TestHeadlessRecoveryStartOutcomeSurvivesReplayUntilAcknowledged(t *testing.T) {
	t.Parallel()
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	acceptHeadlessStart(t, store, "start-unrecorded", "unrecorded work", false)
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
		}, HeadlessInterruptSample{Running: true, CancelAndWait: runtime.Goexit})
		t.Errorf("the owner outlived its Stop: %v", err)
	}()
	<-died
	store = reopenHeadlessStore(t, stateDir)
	index := HeadlessTranscriptIndex{
		Turns:       map[string]HeadlessTranscriptTurn{},
		Completions: map[string]HeadlessCompletion{},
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

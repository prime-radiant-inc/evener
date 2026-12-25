package agent

import (
	"reflect"
	"slices"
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

func TestHeadlessRecoveryReturnsUnrecordedClaimedStart(t *testing.T) {
	t.Parallel()
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	accepted := acceptHeadlessStart(t, store, "start", "never recorded", false)
	reopened, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatal(err)
	}
	waiting := reopened.store.snapshot()
	// However often an owner dies in this moment, it leaves the start as it was
	// accepted.
	for range 2 {
		claim, ok, err := reopened.ClaimNextTurn(false)
		if err != nil || !ok || claim.TurnID != accepted.Turn.ID {
			t.Fatalf("claim = %+v ok=%t err=%v", claim, ok, err)
		}
		if reopened, err = NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{}); err != nil {
			t.Fatal(err)
		}
		recovery, err := reopened.RecoverTranscribed(HeadlessTranscriptIndex{})
		if err != nil {
			t.Fatalf("RecoverTranscribed: %v", err)
		}
		if len(recovery.Outcomes) != 0 {
			t.Fatalf("recovery outcomes = %+v, want none for a start that was not sent", recovery.Outcomes)
		}
		left := reopened.store.snapshot()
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

// A start that never reached the transcript was not sent, whether its owner had
// claimed it or not. It runs once, in the order of acceptance, unless a Stop
// named it or parked what is ahead of it.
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
		"behind a message that a Stop parked": {
			leave: func(t *testing.T, store *HeadlessClientMutationStore) map[string]string {
				running := run(t, store)
				queue(t, store, "parked")
				start(t, store, "behind")
				armStopFence(t, store, "stop", running)
				return map[string]string{"running": running}
			},
			settled: []string{"running interrupted"},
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
				reopened, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{})
				if err != nil {
					t.Fatal(err)
				}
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

// What a reader is shown of a stopped session's input is what its next owner
// finds waiting: the same messages, under the same turns, in a queue of the same
// revision.
func TestHeadlessRecoveryKeepsTheInputAReaderIsShown(t *testing.T) {
	t.Parallel()
	queue := func(t *testing.T, store *HeadlessClientMutationStore, id string) {
		t.Helper()
		if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
			ClientMutationID: id, ExpectedInstanceID: headlessSessionID, Input: headlessTextInput(id),
		}, schema.SessionActor{Kind: "human"}); err != nil {
			t.Fatal(err)
		}
	}
	// Each names the message to run next and its turn, if it has one.
	for name, leave := range map[string]func(*testing.T, *HeadlessClientMutationStore) (id, turnID string){
		"a start and a queued message": func(t *testing.T, store *HeadlessClientMutationStore) (string, string) {
			accepted := acceptHeadlessStart(t, store, "start", "work", false)
			queue(t, store, "queued")
			return "start", accepted.Turn.ID
		},
		"a start that its owner had claimed": func(t *testing.T, store *HeadlessClientMutationStore) (string, string) {
			acceptHeadlessStart(t, store, "start", "work", false)
			claim, ok, err := store.ClaimNextTurn(false)
			if err != nil || !ok {
				t.Fatalf("claim = %+v ok=%t err=%v", claim, ok, err)
			}
			queue(t, store, "queued")
			return "start", claim.TurnID
		},
		"a queued message": func(t *testing.T, store *HeadlessClientMutationStore) (string, string) {
			queue(t, store, "queued")
			return "queued", ""
		},
		"a queued message that its owner had claimed": func(t *testing.T, store *HeadlessClientMutationStore) (string, string) {
			queue(t, store, "queued")
			queue(t, store, "after")
			claim, ok, err := store.ClaimNextTurn(false)
			if err != nil || !ok {
				t.Fatalf("claim = %+v ok=%t err=%v", claim, ok, err)
			}
			return "queued", claim.TurnID
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
			id, turnID := leave(t, store)
			shownQueue, shown, err := ReadPersistedClientMutationProjection(t.Context(), stateDir, headlessSessionID)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(shown, func(pending appwire.PendingMutation) bool { return pending.ClientMutationID == id }) {
				t.Fatalf("a reader is shown %+v, want %q among them", shown, id)
			}

			reopened, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{})
			if err != nil {
				t.Fatal(err)
			}
			recovery, err := reopened.RecoverTranscribed(HeadlessTranscriptIndex{})
			if err != nil {
				t.Fatal(err)
			}
			queue, waiting := reopened.QueueProjection()
			if len(recovery.Outcomes) != 0 || !reflect.DeepEqual(waiting, shown) || !reflect.DeepEqual(queue, shownQueue) {
				t.Fatalf("after recovery %+v and %+v wait and %+v settled, want what the reader was shown: %+v and %+v",
					waiting, queue, recovery.Outcomes, shown, shownQueue)
			}
			if next, ok, err := reopened.ClaimNextTurn(false); err != nil || !ok || next.ClientMutationID != id || turnID != "" && next.TurnID != turnID {
				t.Fatalf("the next to run is %+v ok=%t err=%v, want %q as turn %q", next, ok, err, id, turnID)
			}
		})
	}
}

// A Stop that ended a start before it was sent decides how its turn ends. How
// much of the message the owner had recorded by then does not: the transcript can
// hold the message while the journal's note of that was refused.
func TestHeadlessRecoveryKeepsAStoppedStartStopped(t *testing.T) {
	t.Parallel()
	const id = "stopped"
	for name, recorded := range map[string]bool{"message recorded": true, "message not recorded": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
			acceptHeadlessStart(t, store, id, "work", false)
			claim, ok, err := store.ClaimNextTurn(false)
			if err != nil || !ok {
				t.Fatalf("claim = %+v ok=%t err=%v", claim, ok, err)
			}
			if _, err := store.InterruptTurn(appwire.TurnInterruptParams{ClientMutationID: "stop"}, HeadlessInterruptSample{}); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if pending := loadHeadlessSnapshot(t, stateDir).PendingExecutions[id]; pending.ExecutionState != appwire.PendingMutationEnded {
				t.Fatalf("setup: the stopped start is %+v, want it ended and owed its record", pending)
			}
			index := HeadlessTranscriptIndex{}
			if recorded {
				index.Turns = map[string]HeadlessTranscriptTurn{id: {TurnID: claim.TurnID, StableTurnID: claim.TurnID, User: true}}
			}
			reopened, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{})
			if err != nil {
				t.Fatal(err)
			}
			recovery, err := reopened.RecoverTranscribed(index)
			if err != nil {
				t.Fatalf("RecoverTranscribed: %v", err)
			}
			if len(recovery.Outcomes) != 1 || recovery.Outcomes[0].TurnID != claim.TurnID || recovery.Outcomes[0].Status != "interrupted" {
				t.Errorf("recovery outcomes = %+v, want the start's turn interrupted", recovery.Outcomes)
			}
			if record := loadHeadlessSnapshot(t, stateDir).Journal[id]; record.ExecutionState != "interrupted" {
				t.Errorf("the start's journal record is %q, want it interrupted", record.ExecutionState)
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

			reopened, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := reopened.RecoverTranscribed(HeadlessTranscriptIndex{}); err != nil {
				t.Fatal(err)
			}
			if queue, _ := reopened.QueueProjection(); queue.Depth != 1 || queue.Revision != left.Revision+1 {
				t.Fatalf("queue after recovery = %+v, want the message in revision %d", queue, left.Revision+1)
			}
		})
	}
}

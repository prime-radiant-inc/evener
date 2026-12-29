package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"runtime"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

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

			reopened, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{})
			if err != nil {
				t.Fatal(err)
			}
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
	store, err = NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatal(err)
	}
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

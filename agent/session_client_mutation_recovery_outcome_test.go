package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"runtime"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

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
	if err := store.store.mutate(func(snapshot *clientMutationSnapshot) error {
		snapshot.InterruptFence = &clientMutationInterruptFence{
			ClientMutationID: "stop-crash",
			ExpectedTurnID:   claim.TurnID,
		}
		payload := json.RawMessage(`{"clientMutationId":"stop-crash"}`)
		payloadHash := sha256.Sum256(payload)
		snapshot.Journal["stop-crash"] = clientMutationRecord{
			ClientMutationID:  "stop-crash",
			Method:            clientMutationMethodInterrupt,
			OperationState:    clientMutationOperationInFlight,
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
	if _, pending := store.store.snapshot().PendingExecutions["start-fenced"]; pending {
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
	if err := store.store.mutate(func(snapshot *clientMutationSnapshot) error {
		snapshot.InterruptFence = &clientMutationInterruptFence{
			ClientMutationID: "stop-after-complete",
			ExpectedTurnID:   claim.TurnID,
		}
		payload := json.RawMessage(`{"clientMutationId":"stop-after-complete"}`)
		hash := sha256.Sum256(payload)
		snapshot.Journal["stop-after-complete"] = clientMutationRecord{
			ClientMutationID:  "stop-after-complete",
			Method:            clientMutationMethodInterrupt,
			OperationState:    clientMutationOperationInFlight,
			ExecutionState:    "interruptRequested",
			ProjectionState:   appwire.MutationProjectionReflected,
			Payload:           payload,
			PayloadHash:       hex.EncodeToString(hash[:]),
			AttemptGeneration: 1,
		}
		return nil
	}); err != nil {
		t.Fatalf("arm fence: %v", err)
	}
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
	snapshot := store.store.snapshot()
	if snapshot.InterruptFence != nil {
		t.Fatal("fence survived recovery")
	}
	if record := snapshot.Journal["start-completed"]; record.ExecutionState != "terminal" {
		t.Fatalf("completed fenced turn record = %+v, want terminal", record)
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

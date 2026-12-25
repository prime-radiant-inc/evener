package agent

import (
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func newDaemonSteeringStore(t *testing.T) *HeadlessClientMutationStore {
	t.Helper()
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	return store
}

func TestHeadlessDaemonSteeringCarrierAndKind(t *testing.T) {
	store := newDaemonSteeringStore(t)
	if err := store.AcceptDaemonSteer("current task reminder", events.SteeringKindCurrentTask); err != nil {
		t.Fatalf("AcceptDaemonSteer: %v", err)
	}
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("ClaimNextTurn = %+v ok=%t err=%v", claim, ok, err)
	}
	if claim.Kind != HeadlessInputSteering || claim.Text != "current task reminder" || len(claim.Steering) != 1 {
		t.Fatalf("carrier claim = %+v", claim)
	}
	steer := claim.Steering[0]
	if steer.Text != "current task reminder" || steer.SteeringKind != events.SteeringKindCurrentTask || steer.Source != "" {
		t.Fatalf("daemon steering input = %+v", steer)
	}
	turn := HeadlessSteeringTurn(steer, claim.TurnID)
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
	store := newDaemonSteeringStore(t)
	start := acceptHeadlessStart(t, store, "start", "first", false)
	first, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || first.ClientMutationID != "start" {
		t.Fatalf("start claim = %+v ok=%t err=%v", first, ok, err)
	}
	if err := store.IncorporateClaim(first); err != nil {
		t.Fatalf("IncorporateClaim start: %v", err)
	}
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
	if err != nil || !ok || next.Kind != HeadlessInputQueue || next.Text != "queued" {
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
	store := newDaemonSteeringStore(t)
	if err := store.AcceptDaemonSteer("reminder", events.SteeringKindCurrentTask); err != nil {
		t.Fatalf("AcceptDaemonSteer: %v", err)
	}
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("ClaimNextTurn = %+v ok=%t err=%v", claim, ok, err)
	}
	recovery, err := store.RecoverTranscribed(HeadlessTranscriptIndex{
		Turns: map[string]HeadlessTranscriptTurn{
			claim.ClientMutationID: {TurnID: claim.TurnID, Steering: true},
		},
		Completions: map[string]HeadlessCompletion{},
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
	store := newDaemonSteeringStore(t)
	if _, err := store.SetHumanNote("note-1", "saved note"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || claim.Kind != HeadlessInputSteering || len(claim.Steering) != 1 {
		t.Fatalf("note steering claim = %+v ok=%t err=%v", claim, ok, err)
	}
	steer := claim.Steering[0]
	if steer.SteeringKind != events.SteeringKindHumanNote || steer.Source != events.SteeringSourceUser {
		t.Fatalf("note steering input = %+v", steer)
	}
	turn := HeadlessSteeringTurn(steer, claim.TurnID)
	if turn.SteeringKind != events.SteeringKindHumanNote || turn.SteeringSource != events.SteeringSourceUser {
		t.Fatalf("note steering turn = %+v", turn)
	}
	if turn.Authorship == nil || len(turn.ConversationInputIDs) == 0 {
		t.Fatalf("note steering turn lacks user provenance: %+v", turn)
	}
}

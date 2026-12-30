package agent

import (
	"slices"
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

func incorporateDaemonStart(t *testing.T, store *HeadlessClientMutationStore) (appwire.TurnStartResponse, HeadlessInputClaim) {
	t.Helper()
	start := acceptHeadlessStart(t, store, "start", "first", false)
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
func TestHeadlessSteeringTurnCarriesInheritedConversationInputIDs(t *testing.T) {
	t.Parallel()
	store := newDaemonSteeringStore(t)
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
	if err != nil || !ok || carrier.Kind != HeadlessInputSteering || len(carrier.Steering) != 1 {
		t.Fatalf("drain carrier = %+v ok=%t err=%v", carrier, ok, err)
	}
	steer := carrier.Steering[0]
	for _, want := range []string{"client:drain-1", "client:queue-1", "client:queue-2"} {
		if !slices.Contains(steer.ConversationInputIDs, want) {
			t.Fatalf("steering input IDs = %v, missing %q", steer.ConversationInputIDs, want)
		}
	}
	turn := HeadlessSteeringTurn(steer, carrier.TurnID)
	for _, want := range []string{"client:drain-1", "client:queue-1", "client:queue-2"} {
		if !slices.Contains(turn.ConversationInputIDs, want) {
			t.Fatalf("steering row IDs = %v, missing %q", turn.ConversationInputIDs, want)
		}
	}
}

func TestHeadlessConversationProvenanceRetiresCanceledQueueInput(t *testing.T) {
	t.Parallel()
	store := newDaemonSteeringStore(t)
	actor := schema.SessionActor{Kind: "human"}
	incorporateDaemonStart(t, store)
	queued, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID: "queue-cancel", ExpectedInstanceID: headlessSessionID,
		Input: []appwire.InputItem{{Type: "text", Text: "cancel me"}},
	}, actor)
	if err != nil {
		t.Fatalf("queue: %v", err)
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
}

func TestHeadlessDaemonSteerReplacesSupersededTaskReminders(t *testing.T) {
	t.Parallel()
	store := newDaemonSteeringStore(t)
	if err := store.AcceptDaemonSteer("current task", events.SteeringKindCurrentTask); err != nil {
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
	var texts, kinds []string
	for _, steer := range claim.Steering {
		texts = append(texts, steer.Text)
		kinds = append(kinds, steer.SteeringKind)
	}
	if !slices.Equal(texts, []string{"unrelated notice", "all done"}) || !slices.Equal(kinds, []string{events.SteeringKindNotification, events.SteeringKindTasksDone}) {
		t.Fatalf("claimed steering texts=%v kinds=%v, want stale task reminder replaced", texts, kinds)
	}
}

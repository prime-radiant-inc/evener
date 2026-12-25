package agent

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func TestHeadlessSteeringTurnCarriesInheritedConversationInputIDs(t *testing.T) {
	t.Parallel()
	store := newDaemonSteeringStore(t)
	actor := schema.SessionActor{Kind: "human"}
	acceptHeadlessStart(t, store, "start", "first", false)
	first, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("start claim = %+v ok=%t err=%v", first, ok, err)
	}
	if err := store.IncorporateClaim(first); err != nil {
		t.Fatal(err)
	}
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
	acceptHeadlessStart(t, store, "start", "first", false)
	first, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("start claim = %+v ok=%t err=%v", first, ok, err)
	}
	if err := store.IncorporateClaim(first); err != nil {
		t.Fatal(err)
	}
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

package admission_test

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func incorporateDaemonStart(t *testing.T, store *agent.HeadlessClientMutationStore) (appwire.TurnStartResponse, agent.HeadlessInputClaim) {
	t.Helper()
	start := acceptHeadlessStart(t, store, "start", "first")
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
	store := openHeadlessStore(t, t.TempDir())
	if err := store.AcceptDaemonSteer("current task reminder", events.SteeringKindCurrentTask); err != nil {
		t.Fatalf("AcceptDaemonSteer: %v", err)
	}
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("ClaimNextTurn = %+v ok=%t err=%v", claim, ok, err)
	}
	if claim.Kind != agent.HeadlessInputSteering || claim.Text != "current task reminder" || len(claim.Steering) != 1 {
		t.Fatalf("carrier claim = %+v", claim)
	}
	steer := claim.Steering[0]
	if steer.Text != "current task reminder" || steer.SteeringKind != events.SteeringKindCurrentTask || steer.Source != "" {
		t.Fatalf("daemon steering input = %+v", steer)
	}
	turn := agent.HeadlessSteeringTurn(steer, claim.TurnID)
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
	store := openHeadlessStore(t, t.TempDir())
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
	if err != nil || !ok || next.Kind != agent.HeadlessInputQueue || next.Text != "queued" {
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
	store := openHeadlessStore(t, t.TempDir())
	if err := store.AcceptDaemonSteer("reminder", events.SteeringKindCurrentTask); err != nil {
		t.Fatalf("AcceptDaemonSteer: %v", err)
	}
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("ClaimNextTurn = %+v ok=%t err=%v", claim, ok, err)
	}
	recovery, err := store.RecoverTranscribed(agent.HeadlessTranscriptIndex{
		Turns: map[string]agent.HeadlessTranscriptTurn{
			claim.ClientMutationID: {TurnID: claim.TurnID, Steering: true},
		},
		Completions: map[string]agent.HeadlessCompletion{},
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
	store := openHeadlessStore(t, t.TempDir())
	if _, err := store.SetHumanNote("note-1", "saved note"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || claim.Kind != agent.HeadlessInputSteering || len(claim.Steering) != 1 {
		t.Fatalf("note steering claim = %+v ok=%t err=%v", claim, ok, err)
	}
	steer := claim.Steering[0]
	if steer.SteeringKind != events.SteeringKindHumanNote || steer.Source != events.SteeringSourceUser {
		t.Fatalf("note steering input = %+v", steer)
	}
	turn := agent.HeadlessSteeringTurn(steer, claim.TurnID)
	if turn.SteeringKind != events.SteeringKindHumanNote || turn.SteeringSource != events.SteeringSourceUser {
		t.Fatalf("note steering turn = %+v", turn)
	}
	if turn.Authorship == nil || len(turn.ConversationInputIDs) == 0 {
		t.Fatalf("note steering turn lacks user provenance: %+v", turn)
	}
}
func TestHeadlessSteeringTurnCarriesInheritedConversationInputIDs(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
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
	if err != nil || !ok || carrier.Kind != agent.HeadlessInputSteering || len(carrier.Steering) != 1 {
		t.Fatalf("drain carrier = %+v ok=%t err=%v", carrier, ok, err)
	}
	steer := carrier.Steering[0]
	for _, want := range []string{"client:drain-1", "client:queue-1", "client:queue-2"} {
		if !slices.Contains(steer.ConversationInputIDs, want) {
			t.Fatalf("steering input IDs = %v, missing %q", steer.ConversationInputIDs, want)
		}
	}
	turn := agent.HeadlessSteeringTurn(steer, carrier.TurnID)
	for _, want := range []string{"client:drain-1", "client:queue-1", "client:queue-2"} {
		if !slices.Contains(turn.ConversationInputIDs, want) {
			t.Fatalf("steering row IDs = %v, missing %q", turn.ConversationInputIDs, want)
		}
	}
}

func TestHeadlessConversationProvenanceRetiresCanceledQueueInput(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
	actor := schema.SessionActor{Kind: "human"}
	_, active := incorporateDaemonStart(t, store)
	queued, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID: "queue-cancel", ExpectedInstanceID: headlessSessionID,
		Input: []appwire.InputItem{{Type: "text", Text: "cancel me"}},
	}, actor)
	if err != nil {
		t.Fatalf("queue: %v", err)
	}
	message := headlessPeerMessage("hello")
	if delivery, err := store.AcceptPeerMessage(message, false); err != nil || delivery != appwire.SessionMessageNextStep {
		t.Fatalf("busy delivery = %q, %v", delivery, err)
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
	if err := store.CompleteTurn(active, "terminal"); err != nil {
		t.Fatal(err)
	}
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || claim.ClientMutationID != message.ID || len(claim.Steering) != 1 {
		t.Fatalf("claim after cancellation = %+v ok=%t err=%v", claim, ok, err)
	}
}

func TestHeadlessDaemonSteerReplacesSupersededTaskReminders(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
	if err := store.AcceptDaemonSteer("current task", events.SteeringKindCurrentTask); err != nil {
		t.Fatal(err)
	}
	message := headlessPeerMessage("hello")
	if _, err := store.AcceptPeerMessage(message, false); err != nil {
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
	if len(claim.Steering) != 3 || claim.Steering[0].ClientMutationID != message.ID || claim.Steering[0].Source != events.SteeringSourcePeer {
		t.Fatalf("claim after reminder replacement = %+v", claim)
	}
	var texts, kinds []string
	for _, steer := range claim.Steering[1:] {
		texts = append(texts, steer.Text)
		kinds = append(kinds, steer.SteeringKind)
	}
	if !slices.Equal(texts, []string{"unrelated notice", "all done"}) || !slices.Equal(kinds, []string{events.SteeringKindNotification, events.SteeringKindTasksDone}) {
		t.Fatalf("claimed steering texts=%v kinds=%v, want stale task reminder replaced", texts, kinds)
	}
}

func TestHeadlessInputBoundaryOrderAndSteeringCarrier(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
	actor := schema.SessionActor{Kind: "human"}

	start := acceptHeadlessStart(t, store, "start-order", "work")
	startClaim, ok, err := store.ClaimNextTurn(false)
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
	if _, ok, err := store.ClaimNextTurn(false); err != nil || ok {
		t.Fatalf("claim while active ok=%t err=%v, want none", ok, err)
	}
	if err := store.CompleteTurn(startClaim, "terminal"); err != nil {
		t.Fatalf("CompleteTurn start: %v", err)
	}

	first, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || first.Kind != agent.HeadlessInputQueue || first.ClientMutationID != "queue-a" {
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

	second, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || second.Kind != agent.HeadlessInputQueue || second.ClientMutationID != "queue-b" {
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
	carrier, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || carrier.Kind != agent.HeadlessInputSteering {
		t.Fatalf("carrier claim = %+v ok=%t err=%v, want a steering carrier", carrier, ok, err)
	}
	if carrier.ClientMutationID != "carrier-a" || carrier.TurnID != carrierA.Receipt.TurnID ||
		carrier.Text != "change course\n\nand hurry" || len(carrier.Steering) != 2 ||
		carrier.Steering[0].ClientMutationID != "carrier-a" ||
		carrier.Steering[1].ClientMutationID != "carrier-b" ||
		carrier.Steering[1].StableTurnID != carrierB.Receipt.TurnID {
		t.Fatalf("carrier claim = %+v, want both pending steers in order on the head steer's turn", carrier)
	}
	if _, ok, err := store.ClaimNextTurn(false); err != nil || ok {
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
	if _, ok, err := store.ClaimNextTurn(false); err != nil || ok {
		t.Fatalf("claim after carrier complete ok=%t err=%v, want none", ok, err)
	}
}

func headlessPeerMessage(text string) agent.PeerMessage {
	return agent.PeerMessage{ID: "m1", FromRef: "local:sender", FromName: "Sender", FromProject: "evener", Text: text}
}

func TestHeadlessPeerMessageWaitsBehindAPendingQuestion(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
	delivery, err := store.AcceptPeerMessage(headlessPeerMessage("use postgres"), true)
	if err != nil || delivery != appwire.SessionMessageWaitingForUser {
		t.Fatalf("AcceptPeerMessage = %q, %v, want %q", delivery, err, appwire.SessionMessageWaitingForUser)
	}
	if claim, ok, err := store.ClaimNextTurn(true); err != nil || ok {
		t.Fatalf("claim = %+v ok=%t err=%v, want none while the question waits", claim, ok, err)
	}
	if err := store.AcceptDaemonSteer("a job finished", events.SteeringKindNotification); err != nil {
		t.Fatal(err)
	}
	claim, ok, err := store.ClaimNextTurn(true)
	if err != nil || !ok || len(claim.Steering) != 1 || claim.Steering[0].Source == events.SteeringSourcePeer || claim.ClientMutationID == "m1" {
		t.Fatalf("claim = %+v ok=%t err=%v, want only the daemon's notice", claim, ok, err)
	}
}

// The user's answer releases the messages that waited behind the question, so
// the turn that answers also reads them.
func TestHeadlessAnswerCarriesTheMessagesItReleases(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
	if _, err := store.AcceptPeerMessage(headlessPeerMessage("use postgres"), true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AcceptTurnSteer(appwire.TurnSteerParams{
		ClientMutationID: "answer", Input: headlessTextInput("sqlite"),
	}, schema.SessionActor{Kind: "human"}); err != nil {
		t.Fatal(err)
	}
	claim, ok, err := store.ClaimNextTurn(true)
	if err != nil || !ok || len(claim.Steering) != 2 || claim.ClientMutationID != "answer" {
		t.Fatalf("claim = %+v ok=%t err=%v, want the answer and the message it releases", claim, ok, err)
	}
}

func TestPeerMessageIsNotShownAsUnsentUserInput(t *testing.T) {
	t.Parallel()
	store := openHeadlessStore(t, t.TempDir())
	if _, err := store.AcceptPeerMessage(headlessPeerMessage("hello"), false); err != nil {
		t.Fatalf("AcceptPeerMessage: %v", err)
	}
	if _, pending := store.QueueProjection(); len(pending) != 0 {
		t.Fatalf("pending = %+v, want none", pending)
	}
}

func TestHeadlessPeerMessageIsDeliveredOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := openHeadlessStore(t, dir)
	message := headlessPeerMessage("hello")
	message.Provenance = provenance.WithSessionMessage(nil, message.FromRef, message.ID)
	delivery, err := store.AcceptPeerMessage(message, false)
	if err != nil || delivery != appwire.SessionMessageWoken {
		t.Fatalf("AcceptPeerMessage = %q, %v", delivery, err)
	}
	store = openHeadlessStore(t, dir)
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok || len(claim.Steering) != 1 || claim.ClientMutationID != message.ID || provenance.SessionMessages(claim.Steering[0].Provenance) != 1 {
		t.Fatalf("ClaimNextTurn = %+v ok=%t err=%v", claim, ok, err)
	}
	if replay, err := store.AcceptPeerMessage(message, true); err != nil || replay != delivery {
		t.Fatalf("in-flight replay = %q, %v", replay, err)
	}
	turn := agent.HeadlessSteeringTurn(claim.Steering[0], claim.TurnID)
	if turn.SteeringSource != events.SteeringSourcePeer || turn.Authorship != nil || len(turn.ConversationInputIDs) != 0 {
		t.Fatalf("headless peer turn = %+v, want peer source and no human authorship", turn)
	}
	if err := store.IncorporateClaim(claim); err != nil {
		t.Fatalf("IncorporateClaim: %v", err)
	}
	if err := store.CompleteTurn(claim, "terminal"); err != nil {
		t.Fatalf("CompleteTurn: %v", err)
	}
	store = openHeadlessStore(t, dir)
	if replay, err := store.AcceptPeerMessage(message, true); err != nil || replay != delivery {
		t.Fatalf("historical replay = %q, %v", replay, err)
	}
	if claim, ok, err := store.ClaimNextTurn(false); err != nil || ok {
		t.Fatalf("second claim = %+v ok=%t err=%v, want none", claim, ok, err)
	}
}

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

func TestClientMutation_SteerPublicPathUsesDurableAuthority(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	markProcessing(sess)

	sess.SteerFromUser("durable steer")

	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.PendingExecutions) != 1 {
		t.Fatalf("durable steering executions = %d, want 1", len(snapshot.PendingExecutions))
	}
	for _, pending := range snapshot.PendingExecutions {
		if pending.Method != "turn/steer" || len(pending.Input) != 1 || pending.Input[0].Text != "durable steer" {
			t.Fatalf("pending steering = %#v", pending)
		}
	}
}

// TestClientMutation_SteerStaysAcceptedUntilDurableAppend: popping a steer
// writes nothing durable; the store keeps it accepted (and the projection
// shows it pending) until its transcript append lands, and in between it is
// out of the in-memory queue.
func TestClientMutation_SteerStaysAcceptedUntilDurableAppend(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnSteerParams{
		ClientMutationID: "steer-claim",
		Input:            []appwire.InputItem{{Type: "text", Text: "look here"}},
	}
	response, err := sess.AcceptClientMutationSteer(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	if pending, ok := projectedClientMutation(sess, params.ClientMutationID); !ok || pending.ExecutionState != "accepted" {
		t.Fatalf("accepted steering projection = %#v, ok=%v", pending, ok)
	}
	msg, ok := sess.popSteeringHead()
	if !ok {
		t.Fatal("popSteeringHead returned empty")
	}
	popped := sess.clientMutations.Snapshot()
	if popped.PendingExecutions[params.ClientMutationID].ExecutionState != "accepted" {
		t.Fatalf("a popped steer is not accepted in the store: %#v", popped.PendingExecutions[params.ClientMutationID])
	}
	if pending, ok := projectedClientMutation(sess, params.ClientMutationID); !ok || pending.ExecutionState != "accepted" {
		t.Fatalf("popped steering projection = %#v, ok=%v", pending, ok)
	}
	if sess.hasPendingUserSteering() {
		t.Fatal("a popped steer is still in the in-memory queue")
	}
	if msg.StableTurnID != response.Receipt.TurnID {
		t.Fatalf("steering stable turn = %q, receipt = %q", msg.StableTurnID, response.Receipt.TurnID)
	}

	sess.consumeSteeringMessage(msg)
	incorporated := sess.clientMutations.Snapshot()
	if _, ok := incorporated.PendingExecutions[params.ClientMutationID]; ok {
		t.Fatal("incorporated steering remained pending")
	}
	record := incorporated.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationTerminal || record.ExecutionState != "incorporated" {
		t.Fatalf("steering terminal record = (%q,%q)", record.OperationState, record.ExecutionState)
	}
	last := sess.history[len(sess.history)-1]
	if last.ClientMutationID != params.ClientMutationID || last.StableTurnID != response.Receipt.TurnID {
		t.Fatalf("steering transcript identity = (%q,%q)", last.ClientMutationID, last.StableTurnID)
	}
}

func TestClientMutation_SteerAppendFailureReturnsSameIdentityRunnable(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnSteerParams{
		ClientMutationID: "steer-append-failure",
		Input:            []appwire.InputItem{{Type: "text", Text: "retry steer"}},
	}
	response, err := sess.AcceptClientMutationSteer(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	msg, ok := sess.popSteeringHead()
	if !ok {
		t.Fatal("popSteeringHead returned empty")
	}
	sess.reflectDurableClientSteering()
	if got := sess.SteeringQueueSnapshot(); len(got) != 0 {
		t.Fatalf("claimed steering was reprojected before append outcome: %#v", got)
	}
	sess.clientMutationTranscriptAppend = func(schema.Turn) error {
		return errors.New("injected transcript append failure")
	}
	sess.consumeSteeringMessage(msg)

	snapshot := sess.clientMutations.Snapshot()
	pending, ok := snapshot.PendingExecutions[params.ClientMutationID]
	if !ok || pending.ExecutionState != "accepted" || pending.TurnID != response.Receipt.TurnID {
		t.Fatalf("runnable steering = %#v, ok=%v", pending, ok)
	}
	steering := sess.SteeringQueueSnapshot()
	if len(steering) != 1 || steering[0].Text != "retry steer" {
		t.Fatalf("runtime steering after append failure = %#v", steering)
	}
}

func TestClientMutation_SteeringClaimRestoreDoesNotConsumeTurnBudget(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnSteerParams{
		ClientMutationID: "steer-claimed-budget-restore",
		Input:            []appwire.InputItem{{Type: "text", Text: "restore steering"}},
	}
	if _, err := sess.AcceptClientMutationSteer(params); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	if _, ok := sess.popSteeringHead(); !ok {
		t.Fatal("popSteeringHead returned empty")
	}
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.AcceptedTurns = 3
		return nil
	}); err != nil {
		t.Fatalf("seed accepted turns: %v", err)
	}

	sess.restoreDurableClientMutationQueues()
	snapshot := sess.clientMutations.Snapshot()
	pending := snapshot.PendingExecutions[params.ClientMutationID]
	if pending.ExecutionState != "accepted" {
		t.Fatalf("restored steering = %#v", pending)
	}
	if snapshot.AcceptedTurns != 3 {
		t.Fatalf("accepted turns after steering restore = %d, want 3", snapshot.AcceptedTurns)
	}
	if _, reserved := snapshot.BudgetReservations[params.ClientMutationID]; reserved {
		t.Fatal("restored steering acquired a user-turn budget reservation")
	}
}

func TestClientMutation_CommunicateEndTurnDefersClientSteering(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	clientImage := appwire.InputItem{
		Type:      "image",
		MediaType: "image/png",
		Data:      []byte("client-image"),
		Name:      "client.png",
	}
	params := appwire.TurnSteerParams{
		ClientMutationID: "communicate-steer",
		Input: []appwire.InputItem{
			{Type: "text", Text: "client update"},
			clientImage,
		},
	}
	_, err := sess.AcceptClientMutationSteer(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	daemonImage := ImageAttachment{MediaType: "image/png", Data: []byte("daemon-image"), Name: "daemon.png"}
	if ok, err := sess.trySteerWithImages("daemon reminder", []ImageAttachment{daemonImage}); err != nil || !ok {
		t.Fatal("queue daemon steering")
	}

	communicate := sess.reg.Get(sess.resultToolName())
	if communicate == nil {
		t.Fatal("production communicate tool is not registered")
	}
	raw, err := communicate.Exec(context.Background(), nil, map[string]any{
		"content": "done",
		"next":    "send_and_end_turn",
	})
	if err != nil {
		t.Fatalf("communicate(end_turn): %v", err)
	}
	var result struct {
		Inbox []string `json:"inbox"`
	}
	if err := json.Unmarshal([]byte(raw.(tool.StateResult).Output), &result); err != nil {
		t.Fatalf("decode communicate result: %v", err)
	}
	// The client entry is first, so preserving queue order means the terminal
	// communicate drain cannot skip it to expose the daemon entry behind it.
	// Both entries remain pending for the next carrier/ordinary steering turn.
	if got, want := result.Inbox, []string{}; !slices.Equal(got, want) {
		t.Fatalf("communicate inbox = %#v, want %#v", got, want)
	}

	snapshot := sess.clientMutations.Snapshot()
	record := snapshot.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationApplied ||
		record.ExecutionState != "accepted" {
		t.Fatalf("deferred steering record = (%q,%q), want applied/accepted",
			record.OperationState, record.ExecutionState)
	}
	if pending, ok := snapshot.PendingExecutions[params.ClientMutationID]; !ok || pending.ExecutionState != "accepted" {
		t.Fatalf("deferred steering pending execution = %#v, want accepted", pending)
	}
	if len(snapshot.SteeringOrder) != 1 {
		t.Fatalf("deferred steering order = %#v, want one client entry", snapshot.SteeringOrder)
	}

	steering := sess.SteeringQueueSnapshot()
	if len(steering) != 2 ||
		steering[0].Text != "client update" || len(steering[0].Images) != 1 ||
		steering[1].Text != "daemon reminder" || len(steering[1].Images) != 1 {
		t.Fatalf("post-communicate steering = %#v, want client then daemon entries with images", steering)
	}
	for _, turn := range sess.history {
		if turn.ClientMutationID == params.ClientMutationID {
			t.Fatalf("deferred client steering was incorporated into history: %#v", turn)
		}
	}
}

func TestClientMutation_SteeringProducerReplayStaysReflectedAfterTranscriptIncorporation(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"steer", "drain", "promote"} {
		t.Run(operation, func(t *testing.T) {
			sess := newTestSession(t)
			mutationID := operation + "-incorporated-reflection"
			var replay func() (appwire.MutationReceipt, error)

			switch operation {
			case "steer":
				params := appwire.TurnSteerParams{
					ClientMutationID: mutationID,
					Input:            []appwire.InputItem{{Type: "text", Text: "steer text"}},
				}
				if _, err := sess.AcceptClientMutationSteer(params); err != nil {
					t.Fatalf("AcceptClientMutationSteer: %v", err)
				}
				replay = func() (appwire.MutationReceipt, error) {
					response, err := sess.AcceptClientMutationSteer(params)
					return response.Receipt, err
				}
			case "drain":
				if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
					ClientMutationID: "drain-source",
					Input:            []appwire.InputItem{{Type: "text", Text: "drain text"}},
				}); err != nil {
					t.Fatalf("queue drain source: %v", err)
				}
				params := appwire.TurnDrainAsSteerParams{
					ClientMutationID:      mutationID,
					ExpectedQueueRevision: sess.clientMutations.Snapshot().QueueRevision,
				}
				if _, err := sess.AcceptClientMutationDrainAsSteer(params); err != nil {
					t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
				}
				replay = func() (appwire.MutationReceipt, error) {
					response, err := sess.AcceptClientMutationDrainAsSteer(params)
					return response.Receipt, err
				}
			case "promote":
				queued, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
					ClientMutationID: "promote-source",
					Input:            []appwire.InputItem{{Type: "text", Text: "promote text"}},
				})
				if err != nil {
					t.Fatalf("queue promote source: %v", err)
				}
				params := appwire.TurnPromoteQueuedAsSteerParams{
					Index:            0,
					ClientMutationID: mutationID,
					ExpectedEntryID:  queued.Receipt.QueueEntryIDs[0],
				}
				if _, err := sess.AcceptClientMutationPromoteQueuedAsSteer(params); err != nil {
					t.Fatalf("AcceptClientMutationPromoteQueuedAsSteer: %v", err)
				}
				replay = func() (appwire.MutationReceipt, error) {
					response, err := sess.AcceptClientMutationPromoteQueuedAsSteer(params)
					return response.Receipt, err
				}
			}

			msg, ok := sess.popSteeringHead()
			if !ok || msg.ClientMutationID != mutationID {
				t.Fatalf("claimed steering = %#v, ok=%v", msg, ok)
			}
			if sess.consumeSteeringMessage(msg) == steeringAppendFailed {
				t.Fatal("consumeSteeringMessage did not durably incorporate steering")
			}

			receipt, err := replay()
			if err != nil {
				t.Fatalf("replay incorporated %s mutation: %v", operation, err)
			}
			if receipt.Disposition != appwire.MutationDispositionReplayed ||
				receipt.ProjectionState != appwire.MutationProjectionReflected {
				t.Fatalf("incorporated %s replay receipt = %#v, want replayed/reflected", operation, receipt)
			}
			record := sess.clientMutations.Snapshot().Journal[mutationID]
			if record.OperationState != mutationstore.OperationTerminal ||
				record.ExecutionState != "incorporated" ||
				record.ProjectionState != appwire.MutationProjectionReflected ||
				len(record.Payload) != 0 {
				t.Fatalf("incorporated %s record = %#v, want compact terminal reflected tombstone", operation, record)
			}
		})
	}
}

func TestClientSteeringFromSnapshot(t *testing.T) {
	t.Parallel()
	t.Run("with accepted steering", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			SteeringOrder: []string{"cm_1", "cm_2"},
			PendingExecutions: map[string]appwire.PendingMutation{
				"cm_1": {
					Method:         mutationstore.MethodSteer,
					ExecutionState: "accepted",
					TurnID:         "turn_1",
					Input:          []appwire.InputItem{{Type: "text", Text: "steer1"}},
				},
				"cm_2": {
					Method:         mutationstore.MethodSteer,
					ExecutionState: "incorporated",
					TurnID:         "turn_2",
					Input:          []appwire.InputItem{{Type: "text", Text: "steer2"}},
				},
			},
		}
		steering := clientSteeringFromSnapshot(*snap)
		if len(steering) != 1 {
			t.Fatalf("expected 1 steering message, got %d", len(steering))
		}
		if steering[0].Text != "steer1" {
			t.Fatalf("text = %q", steering[0].Text)
		}
		if steering[0].ClientMutationID != "cm_1" {
			t.Fatalf("cmID = %q", steering[0].ClientMutationID)
		}
		if steering[0].StableTurnID != "turn_1" {
			t.Fatalf("turnID = %q", steering[0].StableTurnID)
		}
		if steering[0].Source != events.SteeringSourceUser {
			t.Fatalf("source = %q", steering[0].Source)
		}
	})
	t.Run("empty", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			SteeringOrder:     []string{},
			PendingExecutions: map[string]appwire.PendingMutation{},
		}
		steering := clientSteeringFromSnapshot(*snap)
		if len(steering) != 0 {
			t.Fatalf("expected 0 steering messages")
		}
	})
	t.Run("non-existent pending", func(t *testing.T) {
		snap := &mutationstore.Snapshot{
			SteeringOrder:     []string{"cm_1"},
			PendingExecutions: map[string]appwire.PendingMutation{},
		}
		steering := clientSteeringFromSnapshot(*snap)
		if len(steering) != 0 {
			t.Fatalf("expected 0 steering messages for non-existent pending")
		}
	})
}

func TestRestoredManagerSteeringKeepsAuthor(t *testing.T) {
	t.Parallel()
	// A Manager-authored steer is pending when the process restarts. The
	// pending-execution codec must round-trip its author, and the restored
	// steering delivery must carry it: an actor-less restore would deliver the
	// Manager's message as unattributed input.
	manager := appwire.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	pending := mutationstore.PendingExecutions{
		"cm_steer": {
			Actor:            manager,
			ClientMutationID: "cm_steer",
			Method:           mutationstore.MethodSteer,
			ExecutionState:   "accepted",
			TurnID:           "turn_1",
			Input:            []appwire.InputItem{{Type: "text", Text: "manager steer"}},
		},
	}
	encoded, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	var restored mutationstore.PendingExecutions
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	snap := &mutationstore.Snapshot{
		SteeringOrder:     []string{"cm_steer"},
		PendingExecutions: restored,
	}
	steering := clientSteeringFromSnapshot(*snap)
	if len(steering) != 1 {
		t.Fatalf("expected 1 steering message, got %d", len(steering))
	}
	if got, want := steering[0].Actor, (schema.SessionActor{Kind: manager.Kind, ManagerRef: manager.ManagerRef}); got != want {
		t.Fatalf("restored steering actor = %#v, want %#v", got, want)
	}
}

// Steer never creates a queue entry. Queue and steer share the journal
// record, so it carries the preconditions needed across a restart.
// See docs/internals/managers.md#question-fences.
func TestClientMutationSteerCarriesThroughTheJournalRecordNotTheQueueEntry(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(t.TempDir()))
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	disarmTestInterruptFence(t, sess)

	// A steer writes a journal record without adding a queue entry.
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "mutation-steer-carry",
		Input:            []appwire.InputItem{{Type: "text", Text: "steered note"}},
	}); err != nil {
		t.Fatalf("accept steer: %v", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	steerRecord, ok := snapshot.Journal["mutation-steer-carry"]
	if !ok || steerRecord.Method != mutationstore.MethodSteer {
		t.Fatalf("steer journal record = %+v, want a durable steer record", steerRecord)
	}
	if len(steerRecord.Payload) == 0 {
		t.Fatal("steer journal record carries no payload")
	}
	if len(snapshot.InputQueue) != 0 {
		t.Fatalf("steer created queue entries: %+v — the queue entry is not the steer's carrier", snapshot.InputQueue)
	}

	// Queue also appends an entry keyed by the same mutation ID.
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "mutation-queue-carry",
		Input:            []appwire.InputItem{{Type: "text", Text: "queued input"}},
	}); err != nil {
		t.Fatalf("accept queue: %v", err)
	}
	snapshot = sess.clientMutations.Snapshot()
	queueRecord, ok := snapshot.Journal["mutation-queue-carry"]
	if !ok || queueRecord.Method != mutationstore.MethodQueue {
		t.Fatalf("queue journal record = %+v, want a durable queue record", queueRecord)
	}
	if len(snapshot.InputQueue) != 1 || snapshot.InputQueue[0].ClientMutationID != "mutation-queue-carry" {
		t.Fatalf("queue entries = %+v, want the accepted queue entry", snapshot.InputQueue)
	}

	// Only the journal record carries preconditions.
	if _, ok := reflect.TypeFor[mutationstore.Record]().FieldByName("Preconditions"); !ok {
		t.Fatal("mutationstore.Record lost its Preconditions field — the pair's landing zone moved")
	}
	if _, ok := reflect.TypeFor[mutationstore.QueueEntry]().FieldByName("Preconditions"); ok {
		t.Fatal("mutationstore.QueueEntry gained a Preconditions field — re-evaluate the carry: the steer record must carry the pair too")
	}
	// And the wire shapes agree: the record serializes its preconditions, the
	// queue entry has no field for one.
	rev := uint64(3)
	record, err := json.Marshal(mutationstore.Record{Preconditions: mutationstore.Preconditions{ExpectedQueueRevision: &rev}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(record), "preconditions") {
		t.Fatalf("journal record does not serialize preconditions: %s", record)
	}
	entry, err := json.Marshal(mutationstore.QueueEntry{ID: "queue_1", ClientMutationID: "mutation-queue-carry"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(entry), "preconditions") {
		t.Fatalf("queue entry serializes preconditions: %s", entry)
	}

	// The journal record is also the crash-restart carrier: a fresh store over
	// the same state directory replays the steer from it.
	reopened, err := newClientMutationStore(sess.stateDir, sess.ID())
	if err != nil {
		t.Fatalf("reopen client mutation store: %v", err)
	}
	resnapshot := reopened.Snapshot()
	if _, ok := resnapshot.Journal["mutation-steer-carry"]; !ok {
		t.Fatal("reopened store lost the steer journal record — the steer has no other durable carry")
	}
}

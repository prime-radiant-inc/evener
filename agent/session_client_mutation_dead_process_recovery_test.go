package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// queueTransform is one mutation that reserves waiting messages before it
// takes them. Each call of send is an attempt under the same mutation id.
type queueTransform struct {
	method string
	id     string
	send   func(*Session) error
}

// queueHeadTransforms returns one transform per method whose reservation a
// restart releases, all naming the queue head headID at queue revision revision.
func queueHeadTransforms(headID string, revision uint64) []queueTransform {
	return []queueTransform{
		{method: mutationstore.MethodDrain, id: "drain", send: func(s *Session) error {
			_, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
				ClientMutationID:      "drain",
				ExpectedQueueRevision: revision,
				Input:                 []appwire.InputItem{{Type: "text", Text: "steer"}},
			})
			return err
		}},
		{method: mutationstore.MethodPromote, id: "promote", send: func(s *Session) error {
			_, err := s.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
				ClientMutationID: "promote",
				ExpectedEntryID:  headID,
			})
			return err
		}},
	}
}

// forEachDeadQueueReservation runs check against a session restored after its
// process died between a transform's reservation and its effect, with the
// messages "first" and "second" waiting.
func forEachDeadQueueReservation(t *testing.T, check func(t *testing.T, s *Session, transform queueTransform, headID string)) {
	t.Helper()
	for i, method := range []string{mutationstore.MethodDrain, mutationstore.MethodPromote} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dying := newQueuePersistTestSession(t, dir)
			defer dying.Close()
			queueFirstAndSecond(t, dying)
			before := dying.clientMutations.Snapshot()
			headID := before.InputQueue[0].ID
			transform := queueHeadTransforms(headID, before.QueueRevision)[i]
			failNextReservation(dying)
			if err := transform.send(dying); err == nil {
				t.Fatal("the transform outlived its process")
			}

			restored := restoreQueuePersistTestSession(t, dir, dying.ID())
			defer restored.Close()
			record := restored.clientMutations.Snapshot().Journal[transform.id]
			if record.OperationState != mutationstore.OperationInFlight || len(record.StableQueueEntryIDs) == 0 {
				t.Fatalf("restored record = %+v, want an in-flight reservation", record)
			}
			check(t, restored, transform, headID)
		})
	}
}

func queueFirstAndSecond(t *testing.T, s *Session) {
	t.Helper()
	for _, text := range []string{"first", "second"} {
		if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: text,
			Input:            []appwire.InputItem{{Type: "text", Text: text}},
		}); err != nil {
			t.Fatalf("queue %s: %v", text, err)
		}
	}
}

// failNextReservation stops the next mutation after its reservation is durable
// and before its effect.
func failNextReservation(s *Session) {
	s.clientMutations.Faults.AfterReservation = func() error {
		s.clientMutations.Faults.AfterReservation = nil
		return errors.New("stopped after the reservation")
	}
}

func requireNotAccepted(t *testing.T, err error) {
	t.Helper()
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("error = %v, want a wire refusal", err)
	}
	data, ok := appwire.ErrorDataOf(wire.Data)
	if !ok || data.MutationOutcome != appwire.MutationOutcomeNotAccepted || data.Cause != appwire.JournaledRejectionCause {
		t.Fatalf("refusal data = %+v, want a journaled not-accepted outcome", data)
	}
}

// waitingMessageCount counts the places a message is still waiting in: its own
// queue entry, and any pending steer that carries its text.
func waitingMessageCount(s *Session, text string) int {
	count := 0
	snapshot := s.clientMutations.Snapshot()
	for _, entry := range snapshot.InputQueue {
		if entry.ClientMutationID == text {
			count++
		}
	}
	for _, id := range snapshot.SteeringOrder {
		for _, consumed := range consumedMutationIDsFromResult(snapshot.Journal[id].Result) {
			if consumed == text {
				count++
			}
		}
	}
	return count
}

func TestDeadProcessQueueReservationLetsMessageRun(t *testing.T) {
	t.Parallel()
	forEachDeadQueueReservation(t, func(t *testing.T, s *Session, transform queueTransform, _ string) {
		if !s.hasPendingUserInputToRun() {
			t.Fatal("the restored session finds no waiting message to run")
		}
		if popped := s.popQueueHead(); popped.ClientMutationID != "first" {
			t.Fatalf("claimed message = %q, want first", popped.ClientMutationID)
		}

		// The message is running, so a late retry can no longer have it. A
		// promote has nothing left to do, and a drain still takes the other one.
		var steering []string
		if transform.method == mutationstore.MethodDrain {
			steering = []string{transform.id}
		}
		for range 2 {
			if err := transform.send(s); err != nil {
				t.Fatalf("retry: %v", err)
			}
		}
		if got := s.clientMutations.Snapshot().SteeringOrder; !slices.Equal(got, steering) {
			t.Fatalf("steering = %v, want %v", got, steering)
		}
		if got := waitingMessageCount(s, "first"); got != 0 {
			t.Fatalf("running message still waits in %d places", got)
		}
		if got := waitingMessageCount(s, "second"); got != 1 {
			t.Fatalf("other message waits in %d places, want 1", got)
		}
	})
}

// A drain whose messages have all left the queue still carries its typed text;
// one without any has nothing left to do.
func TestDeadProcessDrainRunsItsTypedTextWithoutMessages(t *testing.T) {
	t.Parallel()
	forEachDeadQueueReservation(t, func(t *testing.T, s *Session, transform queueTransform, _ string) {
		cancelWaitingMessages(t, s)
		if err := transform.send(s); err != nil {
			t.Fatalf("retry: %v", err)
		}
		snapshot := s.clientMutations.Snapshot()
		if transform.method == mutationstore.MethodPromote {
			if len(snapshot.SteeringOrder) != 0 {
				t.Fatalf("steering = %v, want none from a promote whose message is gone", snapshot.SteeringOrder)
			}
			return
		}
		if len(snapshot.SteeringOrder) != 1 {
			t.Fatalf("steering = %v, want the typed text", snapshot.SteeringOrder)
		}
		input := snapshot.PendingExecutions[snapshot.SteeringOrder[0]].Input
		if len(input) != 1 || input[0].Text != "steer" {
			t.Fatalf("steered input = %+v, want only the typed text", input)
		}
	})
}

func cancelWaitingMessages(t *testing.T, s *Session) {
	t.Helper()
	for _, entry := range s.clientMutations.Snapshot().InputQueue {
		if _, err := s.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
			ClientMutationID: "cancel-" + entry.ClientMutationID,
			ExpectedEntryID:  entry.ID,
		}); err != nil {
			t.Fatalf("cancel %s: %v", entry.ClientMutationID, err)
		}
	}
}

// A request nobody retries owes the session nothing, so it must not keep an
// idle daemon running, also not after another restart.
func TestDeadProcessQueueReservationDoesNotBlockRetirement(t *testing.T) {
	t.Parallel()
	forEachDeadQueueReservation(t, func(t *testing.T, s *Session, transform queueTransform, _ string) {
		cancelWaitingMessages(t, s)
		again := restoreQueuePersistTestSession(t, s.stateDir, s.ID())
		defer again.Close()
		for name, sess := range map[string]*Session{"restored": s, "restored again": again} {
			if record := sess.clientMutations.Snapshot().Journal[transform.id]; record.OperationState != mutationstore.OperationInFlight {
				t.Fatalf("%s: record = %+v, want the request still open for a retry", name, record)
			}
			if blockers := sess.retirementInputBlockers(); len(blockers) != 0 {
				t.Errorf("%s: retirement blockers = %+v, want none", name, blockers)
			}
		}
	})
}

// A request that holds no waiting message waits for its retry too: it owes the
// session nothing until then, and the retry carries it out once.
func TestDeadProcessRequestWaitsForItsRetry(t *testing.T) {
	t.Parallel()
	typed := []appwire.InputItem{{Type: "text", Text: "typed"}}
	for method, send := range map[string]func(s *Session, linkID string) error{
		mutationstore.MethodStart: func(s *Session, _ string) error {
			_, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "request", Input: typed})
			return err
		},
		mutationstore.MethodQueue: func(s *Session, _ string) error {
			_, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "request", Input: typed})
			return err
		},
		mutationstore.MethodSteer: func(s *Session, _ string) error {
			_, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "request", Input: typed})
			return err
		},
		mutationstore.MethodDrain: func(s *Session, _ string) error {
			_, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: "request", Input: typed})
			return err
		},
		mutationstore.MethodUrlsRemove: func(s *Session, linkID string) error {
			_, err := s.RemoveSessionURL("request", linkID)
			return err
		},
	} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dying := newQueuePersistTestSession(t, dir)
			defer dying.Close()
			link, err := dying.notes.AddURL(dying.notesHost(), "https://example.test/a", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := dying.notesHost().PersistMeta(); err != nil {
				t.Fatal(err)
			}
			failNextReservation(dying)
			if err := send(dying, link.ID); err == nil {
				t.Fatal("the request outlived its process")
			}

			restored := restoreQueuePersistTestSession(t, dir, dying.ID())
			defer restored.Close()
			if record := restored.clientMutations.Snapshot().Journal["request"]; record.OperationState != mutationstore.OperationInFlight {
				t.Fatalf("restored record = %+v, want the request open for a retry", record)
			}
			if blockers := restored.retirementInputBlockers(); len(blockers) != 0 {
				t.Errorf("retirement blockers = %+v, want none", blockers)
			}
			failNextReservation(restored)
			if err := send(restored, link.ID); err == nil {
				t.Fatal("the stopped retry succeeded")
			}
			if blockers := restored.retirementInputBlockers(); len(blockers) == 0 {
				t.Error("a request this process took over does not hold the daemon")
			}

			for range 2 {
				if err := send(restored, link.ID); err != nil {
					t.Fatalf("retry: %v", err)
				}
			}
			snapshot := restored.clientMutations.Snapshot()
			messages := 0
			for _, entry := range snapshot.InputQueue {
				if entry.ClientMutationID == "request" {
					messages++
				}
			}
			if _, ok := snapshot.PendingExecutions["request"]; ok {
				messages++
			}
			wantMessages, wantLinks := 1, 1
			if method == mutationstore.MethodUrlsRemove {
				wantMessages, wantLinks = 0, 0
			}
			if links := len(restored.notes.StagedURLs(restored.notesHost())); messages != wantMessages || links != wantLinks {
				t.Errorf("after the retries %d messages wait and %d links stand, want %d and %d", messages, links, wantMessages, wantLinks)
			}
		})
	}
}

// A request whose effect the disk refused may never be retried either. An
// attempt that still runs beside it is not let go with it.
func TestRefusedRequestDoesNotBlockRetirement(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	defer s.Close()
	request, err := mutationstore.NewRequest(mutationstore.MethodUrlsRemove, "running", struct{ ID string }{ID: "link"})
	if err != nil {
		t.Fatal(err)
	}
	running, err := s.clientMutations.Reserve(request)
	if err != nil {
		t.Fatal(err)
	}
	steer := func() error {
		_, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "steer", Input: []appwire.InputItem{{Type: "text", Text: "typed"}}})
		return err
	}
	s.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return errors.New("no space left") }
	if err := steer(); err == nil {
		t.Fatal("the steer succeeded on a disk that refused it")
	}
	s.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	if blockers := s.retirementInputBlockers(); len(blockers) == 0 {
		t.Error("the running attempt does not hold the daemon")
	}
	if err := s.clientMutations.Update(running.Lease, func(_ *mutationstore.Snapshot, record *mutationstore.Record) error {
		mutationstore.Reject(record, appwire.Conflict("no such link"))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if blockers := s.retirementInputBlockers(); len(blockers) != 0 {
		t.Errorf("retirement blockers = %+v, want none for the refused steer", blockers)
	}
	for range 2 {
		if err := steer(); err != nil {
			t.Fatalf("retry: %v", err)
		}
	}
	if steering := s.clientMutations.Snapshot().SteeringOrder; !slices.Equal(steering, []string{"steer"}) {
		t.Errorf("steering = %v, want the steer once", steering)
	}
}

// A person removed the message, so a restart completes the removal whether or
// not a retry comes.
func TestDeadProcessCancelRemovesItsMessage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dying := newQueuePersistTestSession(t, dir)
	defer dying.Close()
	queueFirstAndSecond(t, dying)
	cancel := appwire.TurnCancelQueuedParams{
		ClientMutationID: "cancel",
		ExpectedEntryID:  dying.clientMutations.Snapshot().InputQueue[0].ID,
	}
	failNextReservation(dying)
	if _, err := dying.AcceptClientMutationCancelQueued(cancel); err == nil {
		t.Fatal("the cancel outlived its process")
	}

	// Nothing has been written yet, so each restart finds the same files.
	restoreQueuePersistTestSession(t, dir, dying.ID()).Close()
	restored := restoreQueuePersistTestSession(t, dir, dying.ID())
	defer restored.Close()
	if got := waitingMessageCount(restored, "first"); got != 0 {
		t.Fatalf("removed message waits in %d places", got)
	}
	for range 2 {
		response, err := restored.AcceptClientMutationCancelQueued(cancel)
		if err != nil {
			t.Fatalf("late retry: %v", err)
		}
		if response.Receipt.Disposition != appwire.MutationDispositionReplayed || response.RemovedText != "first" {
			t.Fatalf("late retry = %+v, want the removal replayed", response)
		}
	}
	if popped := restored.popQueueHead(); popped.ClientMutationID != "second" {
		t.Fatalf("claimed message = %q, want second", popped.ClientMutationID)
	}
}

func TestDeadProcessQueueReservationRetryBeforeMessageRuns(t *testing.T) {
	t.Parallel()
	forEachDeadQueueReservation(t, func(t *testing.T, s *Session, transform queueTransform, _ string) {
		// A retry that stops at the same point holds its messages again: this
		// process may still complete it.
		failNextReservation(s)
		if err := transform.send(s); err == nil {
			t.Fatal("the stopped retry succeeded")
		}
		if popped := s.popQueueHead(); popped.ClientMutationID != "" {
			t.Fatalf("claimed %q while a live mutation reserves it", popped.ClientMutationID)
		}

		for range 2 {
			if err := transform.send(s); err != nil {
				t.Fatalf("retry: %v", err)
			}
		}
		if got := waitingMessageCount(s, "first"); got != 1 {
			t.Fatalf("reserved message waits in %d places, want 1", got)
		}
		if got := waitingMessageCount(s, "second"); got != 1 {
			t.Fatalf("other message waits in %d places, want 1", got)
		}
	})
}

func TestDeadProcessQueueReservationRetryYieldsToLiveReservation(t *testing.T) {
	t.Parallel()
	forEachDeadQueueReservation(t, func(t *testing.T, s *Session, transform queueTransform, headID string) {
		live := func() error {
			_, err := s.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
				ClientMutationID: "live-cancel",
				ExpectedEntryID:  headID,
			})
			return err
		}
		failNextReservation(s)
		if err := live(); err == nil {
			t.Fatal("the stopped cancel succeeded")
		}

		retry := func() {
			t.Helper()
			if err := transform.send(s); transform.method != mutationstore.MethodDrain {
				requireNotAccepted(t, err)
			} else if err != nil {
				t.Fatalf("retry of the drain, which goes on without the held message: %v", err)
			}
		}
		retry()
		if err := live(); err != nil {
			t.Fatalf("cancel that holds the message: %v", err)
		}
		retry()
		if got := waitingMessageCount(s, "first"); got != 0 {
			t.Fatalf("cancelled message waits in %d places", got)
		}
		if got := waitingMessageCount(s, "second"); got != 1 {
			t.Fatalf("other message waits in %d places, want 1", got)
		}
	})
}

func TestHeadlessDeadProcessQueueReservationLetsMessageRun(t *testing.T) {
	t.Parallel()
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	actor := schema.SessionActor{Kind: "human"}
	if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID: "first",
		Input:            headlessTextInput("first"),
	}, actor); err != nil {
		t.Fatalf("queue: %v", err)
	}
	drain := appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "drain",
		ExpectedQueueRevision: store.store.Snapshot().QueueRevision,
	}
	store.store.Faults.AfterReservation = func() error { return errors.New("stopped after the reservation") }
	if _, err := store.AcceptTurnDrainAsSteer(drain, actor); err == nil {
		t.Fatal("the drain outlived its process")
	}

	reopened := reopenHeadlessStore(t, stateDir)
	claim, ok, err := reopened.ClaimNextTurn(false)
	if err != nil || !ok || claim.ClientMutationID != "first" {
		t.Fatalf("claim = %+v ok=%t err=%v, want the waiting message", claim, ok, err)
	}
	if _, err := reopened.AcceptTurnDrainAsSteer(drain, actor); err != nil {
		t.Fatalf("retry of the drain: %v", err)
	}
	if steering := reopened.store.Snapshot().SteeringOrder; len(steering) != 0 {
		t.Fatalf("steering = %v, want none: the message runs already", steering)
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
		return startHeadlessClaimedTurn(t, store, "running", "running").TurnID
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

// startHeadlessClaimedTurn accepts and claims a headless start, records the
// claim, and returns it as an owner does before it dies.
func startHeadlessClaimedTurn(t *testing.T, store *HeadlessClientMutationStore, id, text string) HeadlessInputClaim {
	t.Helper()
	acceptHeadlessStart(t, store, id, text, false)
	claim, ok, err := store.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("claim = %+v ok=%t err=%v", claim, ok, err)
	}
	if err := store.IncorporateClaim(claim); err != nil {
		t.Fatalf("IncorporateClaim: %v", err)
	}
	return claim
}

func TestHeadlessRecoveryInterruptFenceEmitsInterruptedOutcome(t *testing.T) {
	t.Parallel()
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	claim := startHeadlessClaimedTurn(t, store, "start-fenced", "work")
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
	claim := startHeadlessClaimedTurn(t, store, "start-completed", "work")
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

// A Stop finalizes only from rows its durability probe can vouch for: the
// probe runs after the cancel and before the fence retires the pending
// execution, so a refusal leaves the fence pending with the recovery
// payload intact -- the state an owner that died mid-Stop leaves, which the
// recovery pass finalizes once the rows are durable.
func TestHeadlessInterruptKeepsTheFenceWhenDurabilityRefuses(t *testing.T) {
	t.Parallel()
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	active := startHeadlessClaimedTurn(t, store, "start-unsynced", "held text")
	cancelled := false
	_, err := store.InterruptTurn(appwire.TurnInterruptParams{
		ClientMutationID:   "stop-unsynced",
		ExpectedInstanceID: headlessSessionID,
	}, HeadlessInterruptSample{
		Running:           true,
		SessionProcessing: true,
		ExecutionRunning:  true,
		ExecutionTurnID:   active.TurnID,
		CancelAndWait: func() {
			cancelled = true
		},
		DurabilityProbe: func() error { return errors.New("injected durability refusal") },
	})
	if err == nil {
		t.Fatal("InterruptTurn finalized a Stop whose rows the probe refused")
	}
	if !cancelled {
		t.Fatal("the refusal skipped the cancellation")
	}
	snapshot := store.store.Committed()
	if snapshot.InterruptFence == nil || snapshot.InterruptFence.ExpectedTurnID != active.TurnID {
		t.Fatalf("fence after the refusal = %+v, want it pending on %s", snapshot.InterruptFence, active.TurnID)
	}
	if _, ok := snapshot.PendingExecutions["start-unsynced"]; !ok {
		t.Fatal("the refusal deleted the pending execution")
	}
	if snapshot.Journal["start-unsynced"].Payload == nil {
		t.Fatal("the refusal dropped the recovery payload")
	}
}

func TestHeadlessRecoverySteeringOutcomePass(t *testing.T) {
	t.Parallel()
	t.Run("sorts mutations and keeps first per turn", func(t *testing.T) {
		t.Parallel()
		index := HeadlessTranscriptIndex{
			Turns: map[string]HeadlessTranscriptTurn{
				"cm-z":    {TurnID: "turn_1", Steering: true},
				"cm-b":    {TurnID: "turn_1", Steering: true},
				"cm-a":    {TurnID: "turn_2", Steering: true},
				"cm-user": {TurnID: "turn_3", User: true},
			},
			Completions: map[string]HeadlessCompletion{},
		}
		var recovery HeadlessRecovery
		recovery.appendSteeringOutcomes(index, nil, "")
		if len(recovery.Outcomes) != 2 {
			t.Fatalf("outcomes = %+v, want two", recovery.Outcomes)
		}
		for i, want := range []HeadlessRecoveredOutcome{
			{TurnID: "turn_2", ClientMutationID: "cm-a", Status: "uncertain"},
			{TurnID: "turn_1", ClientMutationID: "cm-b", Status: "uncertain"},
		} {
			got := recovery.Outcomes[i]
			if got.TurnID != want.TurnID || got.ClientMutationID != want.ClientMutationID || got.Status != want.Status {
				t.Fatalf("outcome[%d] = %+v, want %+v", i, got, want)
			}
		}
	})
	t.Run("skips completed dispatched seen and unnamed turns", func(t *testing.T) {
		t.Parallel()
		index := HeadlessTranscriptIndex{
			Turns: map[string]HeadlessTranscriptTurn{
				"steer-dispatched": {TurnID: "turn_dispatched", Steering: true},
				"steer-completed":  {TurnID: "turn_completed", Steering: true},
				"steer-seen":       {TurnID: "turn_seen", Steering: true},
				"steer-untracked":  {TurnID: "", Steering: true},
				"steer-fenced":     {TurnID: "turn_fenced", Steering: true},
				"steer-other":      {TurnID: "turn_other", Steering: true},
			},
			Completions: map[string]HeadlessCompletion{
				"turn_completed": {Status: schema.TurnCompleted},
			},
		}
		recovery := HeadlessRecovery{Outcomes: []HeadlessRecoveredOutcome{
			{TurnID: "turn_seen", ClientMutationID: "earlier", Status: "uncertain"},
		}}
		recovery.appendSteeringOutcomes(index, map[string]bool{"turn_dispatched": true}, "turn_fenced")
		if len(recovery.Outcomes) != 3 {
			t.Fatalf("outcomes = %+v, want existing plus two steering outcomes", recovery.Outcomes)
		}
		if got := recovery.Outcomes[0]; got.TurnID != "turn_seen" || got.ClientMutationID != "earlier" {
			t.Fatalf("existing outcome = %+v, want it preserved", got)
		}
		for i, want := range []HeadlessRecoveredOutcome{
			{TurnID: "turn_fenced", ClientMutationID: "steer-fenced", Status: "interrupted"},
			{TurnID: "turn_other", ClientMutationID: "steer-other", Status: "uncertain"},
		} {
			got := recovery.Outcomes[i+1]
			if got.TurnID != want.TurnID || got.ClientMutationID != want.ClientMutationID || got.Status != want.Status {
				t.Fatalf("outcome[%d] = %+v, want %+v", i+1, got, want)
			}
		}
	})
	t.Run("looks up steering evidence lazily with failure first", func(t *testing.T) {
		t.Parallel()
		index := HeadlessTranscriptIndex{Turns: map[string]HeadlessTranscriptTurn{
			"failed":   {Failure: true, Steering: true},
			"steering": {Steering: true},
			"user":     {User: true},
		}}
		for id, want := range map[string]string{
			"failed":   "failed",
			"steering": "incorporated",
			"user":     "",
			"missing":  "",
		} {
			if got := index.recordedSteering(id); got != want {
				t.Fatalf("recordedSteering(%q) = %q, want %q", id, got, want)
			}
		}
	})
}

func BenchmarkHeadlessRecoveryLargeTranscriptIndex(b *testing.B) {
	store, err := NewHeadlessClientMutationStore(b.TempDir(), headlessSessionID, HeadlessClientMutationConfig{})
	if err != nil {
		b.Fatalf("NewHeadlessClientMutationStore: %v", err)
	}
	index := HeadlessTranscriptIndex{
		Turns:       make(map[string]HeadlessTranscriptTurn, 4096),
		Completions: map[string]HeadlessCompletion{},
	}
	for i := range 4096 {
		id := fmt.Sprintf("turn_%05d", i)
		index.Turns[id] = HeadlessTranscriptTurn{TurnID: id, User: true}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := store.RecoverTranscribed(index); err != nil {
			b.Fatal(err)
		}
	}
}

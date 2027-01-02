package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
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
		ExpectedQueueRevision: store.Store().Snapshot().QueueRevision,
	}
	store.Store().Faults.AfterReservation = func() error { return errors.New("stopped after the reservation") }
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
	if steering := reopened.Store().Snapshot().SteeringOrder; len(steering) != 0 {
		t.Fatalf("steering = %v, want none: the message runs already", steering)
	}
}

func TestHeadlessRecoveryReturnsUnrecordedClaimedStart(t *testing.T) {
	t.Parallel()
	store, stateDir := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	accepted := acceptHeadlessStart(t, store, "start", "never recorded", false)
	reopened := reopenHeadlessStore(t, stateDir)
	waiting := reopened.Store().Snapshot()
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
		left := reopened.Store().Snapshot()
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
	if err := store.Store().Mutate(func(snapshot *mutationstore.Snapshot) error {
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
	if _, pending := store.Store().Snapshot().PendingExecutions["start-fenced"]; pending {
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
	snapshot := store.Store().Snapshot()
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
				if !reopened.Store().Snapshot().QueueHeld || queue.Depth != 1 || queue.ClientMutationIDs[0] != "queue-fenced" ||
					len(pending) != 1 || pending[0].ExecutionState != "accepted" {
					t.Fatalf("held queue = %+v pending=%+v QueueHeld=%t, want queue-fenced held",
						queue, pending, reopened.Store().Snapshot().QueueHeld)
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
	snapshot := store.Store().Committed()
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
		recovery.AppendSteeringOutcomes(index, nil, "")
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
		recovery.AppendSteeringOutcomes(index, map[string]bool{"turn_dispatched": true}, "turn_fenced")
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
			if got := index.RecordedSteering(id); got != want {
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

// acceptAndClaimStart accepts a durable start and claims it as its runner does.
func acceptAndClaimStart(t *testing.T, sess *Session, params appwire.TurnStartParams) (appwire.TurnStartResponse, queuedInput) {
	t.Helper()
	started, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	return started, claimed
}

// closeAndRestorePersistedSession closes sess and restores it from dir as a
// later daemon process does. The caller closes the restored session.
func closeAndRestorePersistedSession(t *testing.T, sess *Session, dir string) *Session {
	t.Helper()
	id := sess.ID()
	sess.Close()
	return restoreQueuePersistTestSession(t, dir, id)
}

func TestClientMutation_StartAcceptedRecordRestoresAsRunnableStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-accepted-recovery",
		Input: []appwire.InputItem{
			{Type: "text", Text: "resume this exact start"},
			{Type: "image", MediaType: "image/png", Data: []byte("start-image"), Name: "start.png"},
		},
	}
	request := testClientMutationRequest(t, "turn/start", params.ClientMutationID, params)
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.NextTurnSequence = 1
		snapshot.Journal[params.ClientMutationID] = mutationstore.Record{
			ClientMutationID:  params.ClientMutationID,
			Method:            "turn/start",
			Payload:           append(json.RawMessage(nil), request.Payload...),
			StableTurnID:      "turn_1",
			PayloadHash:       request.PayloadHash,
			OperationState:    mutationstore.OperationApplied,
			ExecutionState:    "accepted",
			ProjectionState:   appwire.MutationProjectionReflected,
			AttemptGeneration: 1,
		}
		snapshot.BudgetReservations[params.ClientMutationID] = mutationstore.BudgetReservation{
			TurnID: "turn_1",
			Slots:  1,
		}
		snapshot.PendingExecutions[params.ClientMutationID] = appwire.PendingMutation{
			ClientMutationID: params.ClientMutationID,
			Method:           "turn/start",
			Input:            mutationstore.CloneInput(params.Input),
			ExecutionState:   "accepted",
			TurnID:           "turn_1",
			ProjectionState:  appwire.MutationProjectionReflected,
		}
		return nil
	}); err != nil {
		t.Fatalf("seed accepted start: %v", err)
	}
	restored := closeAndRestorePersistedSession(t, sess, dir)
	defer restored.Close()

	wakes := 0
	restored.SetClientMutationStartWakeFunc(func() { wakes++ })
	if wakes != 1 {
		t.Fatalf("restored accepted start wake count = %d, want 1", wakes)
	}
	if got := restored.WireState(); got != string(SessionProcessing) {
		t.Fatalf("restored accepted start wire state = %q, want runnable %q", got, SessionProcessing)
	}
	if got := restored.SteeringQueueSnapshot(); len(got) != 0 {
		t.Fatalf("restored accepted start was projected as steering: %#v", got)
	}
	pending := restored.clientMutations.Snapshot().PendingExecutions[params.ClientMutationID]
	if pending.ExecutionState != "accepted" ||
		pending.TurnID != "turn_1" ||
		!reflect.DeepEqual(pending.Input, params.Input) {
		t.Fatalf("restored accepted start = %#v, want complete runnable input with stable identity", pending)
	}
	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil {
		t.Fatalf("claimClientMutationStart after restore: %v", err)
	}
	if !ok ||
		claimed.ClientMutationID != params.ClientMutationID ||
		claimed.StableTurnID != "turn_1" ||
		claimed.Text != "resume this exact start" ||
		len(claimed.Images) != 1 {
		t.Fatalf("restored claimed start = %#v, ok=%v", claimed, ok)
	}
}

func TestClientMutation_StartAcceptanceOwnsRunnableInputBeforeWake(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-before-wake",
		Input: []appwire.InputItem{
			{Type: "text", Text: "run after durable acceptance"},
			{Type: "image", MediaType: "image/png", Data: []byte("start-image"), Name: "start.png"},
		},
	}
	var atWake mutationstore.Snapshot
	wakes := 0
	sess.SetClientMutationStartWakeFunc(func() {
		wakes++
		atWake = sess.clientMutations.Snapshot()
	})

	response, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if wakes != 1 {
		t.Fatalf("wake count = %d, want 1", wakes)
	}
	record := atWake.Journal[params.ClientMutationID]
	pending := atWake.PendingExecutions[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationApplied ||
		record.ExecutionState != "accepted" ||
		record.StableTurnID == "" ||
		pending.ExecutionState != "accepted" ||
		pending.TurnID != record.StableTurnID ||
		!reflect.DeepEqual(pending.Input, params.Input) {
		t.Fatalf("state visible to wake = record %#v pending %#v", record, pending)
	}
	reservation, reserved := atWake.BudgetReservations[params.ClientMutationID]
	if !reserved || reservation.TurnID != record.StableTurnID || reservation.Slots != 1 {
		t.Fatalf("budget reservation visible to wake = %#v, present=%v", reservation, reserved)
	}
	if atWake.ActiveTurnID != record.StableTurnID ||
		response.Turn.ID != record.StableTurnID ||
		response.Receipt.TurnID != record.StableTurnID {
		t.Fatalf("stable turn identities: active=%q turn=%q receipt=%q record=%q",
			atWake.ActiveTurnID, response.Turn.ID, response.Receipt.TurnID, record.StableTurnID)
	}

	replayed, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("replay accepted start: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Turn.ID != response.Turn.ID {
		t.Fatalf("replayed start = %#v, want same turn with replayed receipt", replayed)
	}
	if wakes != 2 {
		t.Fatalf("wake count after replayed still-runnable start = %d, want 2", wakes)
	}

	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil {
		t.Fatalf("claimClientMutationStart: %v", err)
	}
	if !ok ||
		claimed.ClientMutationID != params.ClientMutationID ||
		claimed.StableTurnID != record.StableTurnID ||
		claimed.Text != "run after durable acceptance" ||
		len(claimed.Images) != 1 {
		t.Fatalf("claimed start = %#v, ok=%v", claimed, ok)
	}
	claimedSnapshot := sess.clientMutations.Snapshot()
	if got := claimedSnapshot.PendingExecutions[params.ClientMutationID].ExecutionState; got != "claimed" {
		t.Fatalf("claimed execution state = %q, want claimed", got)
	}
	if _, reserved := claimedSnapshot.BudgetReservations[params.ClientMutationID]; reserved {
		t.Fatal("claimed start retained its budget reservation")
	}
	if claimedSnapshot.AcceptedTurns != 1 {
		t.Fatalf("accepted turns after claim = %d, want 1", claimedSnapshot.AcceptedTurns)
	}
}

func TestClientMutation_ProcessStartUsesDurablePayloadAndIdentity(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }),
		withConfig(SessionConfig{
			MaxSubagentDepth: 1,
			testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}),
	)
	params := appwire.TurnStartParams{
		ClientMutationID: "process-durable-start",
		Input: []appwire.InputItem{
			{Type: "text", Text: "process this durable input"},
			{Type: "image", MediaType: "image/png", Data: []byte("image-bytes"), Name: "input.png"},
		},
	}
	accepted, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}

	result, claimed, err := sess.ProcessClientMutationStart(context.Background(), nil)
	if err != nil {
		t.Fatalf("ProcessClientMutationStart: %v", err)
	}
	if !claimed {
		t.Fatal("ProcessClientMutationStart reported no durable start")
	}
	if result != "done" {
		t.Fatalf("ProcessClientMutationStart result = %q, want done", result)
	}

	sess.mu.Lock()
	var userTurn *schema.Turn
	for i := range sess.history {
		if sess.history[i].ClientMutationID == params.ClientMutationID &&
			sess.history[i].Kind == schema.TurnUserInput {
			turn := sess.history[i]
			userTurn = &turn
			break
		}
	}
	sess.mu.Unlock()
	if userTurn == nil {
		t.Fatal("durable start produced no identity-bearing user turn")
	}
	if userTurn.StableTurnID != accepted.Turn.ID {
		t.Fatalf("user turn stable ID = %q, want %q", userTurn.StableTurnID, accepted.Turn.ID)
	}
	if userTurn.Message.Role != llm.RoleUser {
		t.Fatalf("user turn role = %q, want %q", userTurn.Message.Role, llm.RoleUser)
	}
	if len(userTurn.Message.Content) != 2 {
		t.Fatalf("user turn content = %#v, want text and image parts", userTurn.Message.Content)
	}
	textPart := userTurn.Message.Content[0]
	if textPart.Kind != llm.ContentText || textPart.Text != "process this durable input" {
		t.Fatalf("user turn text part = %#v, want durable text", textPart)
	}
	imagePart := userTurn.Message.Content[1]
	if imagePart.Kind != llm.ContentImage || imagePart.Image == nil {
		t.Fatalf("user turn image part = %#v, want durable image", imagePart)
	}
	if imagePart.Image.MediaType != "image/png" || string(imagePart.Image.Data) != "image-bytes" {
		t.Fatalf("user turn image = %#v, want durable PNG bytes", imagePart.Image)
	}
}

func TestClientMutation_StartCrashAfterReservationRecoversCompleteIntent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-reservation-crash",
		Input: []appwire.InputItem{
			{Type: "text", Text: "recover complete reservation"},
			{Type: "image", MediaType: "image/png", Data: []byte("reserved-image"), Name: "reserved.png"},
		},
	}
	injected := errors.New("crash after start reservation")
	sess.clientMutations.Faults.AfterReservation = func() error { return injected }
	if _, err := sess.AcceptClientMutationStart(params); !errors.Is(err, injected) {
		t.Fatalf("AcceptClientMutationStart error = %v, want %v", err, injected)
	}
	reserved := sess.clientMutations.Snapshot()
	record := reserved.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationInFlight ||
		record.StableTurnID == "" ||
		record.AttemptGeneration != 1 {
		t.Fatalf("reserved start record = %#v", record)
	}
	if reservation, ok := reserved.BudgetReservations[params.ClientMutationID]; !ok ||
		reservation.TurnID != record.StableTurnID ||
		reservation.Slots != 1 {
		t.Fatalf("reserved start budget = %#v, ok=%v", reservation, ok)
	}
	var payload appwire.TurnStartParams
	if err := json.Unmarshal(record.Payload, &payload); err != nil {
		t.Fatalf("decode reserved start payload: %v", err)
	}
	if !reflect.DeepEqual(payload.Input, params.Input) {
		t.Fatalf("reserved start input = %#v, want %#v", payload.Input, params.Input)
	}
	restored := closeAndRestorePersistedSession(t, sess, dir)
	defer restored.Close()
	response, err := restored.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("recover reserved start: %v", err)
	}
	if response.Turn.ID != record.StableTurnID {
		t.Fatalf("recovered turn ID = %q, want %q", response.Turn.ID, record.StableTurnID)
	}
	recovered := restored.clientMutations.Snapshot()
	if recovered.Journal[params.ClientMutationID].AttemptGeneration != 2 ||
		!reflect.DeepEqual(recovered.PendingExecutions[params.ClientMutationID].Input, params.Input) {
		t.Fatalf("recovered start snapshot = %#v", recovered)
	}
}

func TestClientMutation_StartClaimedWithoutTranscriptRestoresRunnableSameTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-claimed-recovery",
		Input:            []appwire.InputItem{{Type: "text", Text: "resume claimed start"}},
	}
	started, _ := acceptAndClaimStart(t, sess, params)
	restored := closeAndRestorePersistedSession(t, sess, dir)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	pending := snapshot.PendingExecutions[params.ClientMutationID]
	if pending.Method != mutationstore.MethodStart ||
		pending.ExecutionState != "accepted" ||
		pending.TurnID != started.Turn.ID ||
		!reflect.DeepEqual(pending.Input, params.Input) {
		t.Fatalf("restored claimed start = %#v", pending)
	}
	if _, reserved := snapshot.BudgetReservations[params.ClientMutationID]; !reserved {
		t.Fatal("restored claimed start has no turn-budget reservation")
	}
	if snapshot.AcceptedTurns != 0 {
		t.Fatalf("accepted turns after returning claimed start = %d, want 0", snapshot.AcceptedTurns)
	}
	reclaimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("reclaim restored start: claimed=%#v ok=%v err=%v", reclaimed, ok, err)
	}
	if reclaimed.ClientMutationID != params.ClientMutationID ||
		reclaimed.StableTurnID != started.Turn.ID ||
		reclaimed.Text != "resume claimed start" {
		t.Fatalf("reclaimed start = %#v, want original logical turn", reclaimed)
	}
}

// TestClientMutation_StartReplayStaysPendingWhileClaimed pins the contract on
// the PRIMARY start path: AcceptClientMutationStart's replay branch copies
// lookup.Record.ProjectionState straight into the receipt
// (session_client_mutation.go's replay-disposition handling), so a turn/start
// retry between claim and transcript incorporation must still read pending.
// The input is durable and claimed, but nothing describes it as visible until
// markClaimedUserTranscriptIncorporated runs; reporting reflected here is the
// exact browser symptom this task exists to fix
// (mutationOutboxIndexedDB.ts:172 retains only on "pending"), reached through
// the primary start entry point rather than the queue path.
func TestClientMutation_StartReplayStaysPendingWhileClaimed(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-claimed-reflection",
		Input:            []appwire.InputItem{{Type: "text", Text: "run me"}},
	}
	_, claimed := acceptAndClaimStart(t, sess, params)
	if claimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("claimClientMutationStart claimed = %#v, want %q", claimed, params.ClientMutationID)
	}

	replayed, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("replay claimed start: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("claimed start replay receipt = %#v, want replayed/pending", replayed.Receipt)
	}
	snapshot := sess.clientMutations.Snapshot()
	if got := snapshot.PendingExecutions[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("claimed start pending projection = %q, want pending", got)
	}
}

func TestClientMutation_StartClaimedWithTranscriptRestoresRunnableWithoutDuplicateAppend(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-incorporated-recovery",
		Input:            []appwire.InputItem{{Type: "text", Text: "resume after append"}},
	}
	started, claimed := acceptAndClaimStart(t, sess, params)
	turn := schema.NewTurn(schema.TurnUserInput, admission.BuildUserInputMessage(claimed.Text, claimed.Images, nil))
	turn.ClientMutationID = claimed.ClientMutationID
	turn.StableTurnID = claimed.StableTurnID
	if err := sess.appendTurnAfterTranscriptWrite(
		turn,
		func() error { return sess.appendClientMutationTranscriptLocked(turn) },
		func() { sess.history = append(sess.history, turn) },
	); err != nil {
		t.Fatalf("append claimed start: %v", err)
	}
	if err := sess.markClaimedUserTranscriptIncorporated(claimed.ClientMutationID); err != nil {
		t.Fatalf("mark claimed start incorporated: %v", err)
	}
	restored := closeAndRestorePersistedSession(t, sess, dir)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	pending, ok := snapshot.PendingExecutions[params.ClientMutationID]
	if !ok ||
		pending.Method != mutationstore.MethodStart ||
		pending.ExecutionState != "incorporated" ||
		pending.TurnID != started.Turn.ID ||
		!reflect.DeepEqual(pending.Input, params.Input) {
		t.Fatalf("restored incorporated start = %#v, ok=%v", pending, ok)
	}
	if snapshot.Journal[params.ClientMutationID].OperationState == mutationstore.OperationTerminal {
		t.Fatal("restored incorporated start was terminalized as steering")
	}
	if len(snapshot.SteeringOrder) != 0 || len(restored.SteeringQueueSnapshot()) != 0 {
		t.Fatalf("restored start entered steering projection: order=%v queue=%v",
			snapshot.SteeringOrder, restored.SteeringQueueSnapshot())
	}
	reclaimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim incorporated start: claimed=%#v ok=%v err=%v", reclaimed, ok, err)
	}
	if reclaimed.ClientMutationID != params.ClientMutationID ||
		reclaimed.StableTurnID != started.Turn.ID {
		t.Fatalf("incorporated recovery claim = %#v", reclaimed)
	}
	// The reclaim above resumes a start whose transcript item was already
	// durably written before the crash (asserted above: ExecutionState
	// "incorporated"). Reclaiming it must not downgrade that already-visible
	// state back to pending -- only a fresh accepted->claimed transition
	// earns a pending write.
	afterReclaim := restored.clientMutations.Snapshot()
	if got := afterReclaim.Journal[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionReflected {
		t.Fatalf("incorporated start reclaim record projection = %q, want reflected", got)
	}
	if got := afterReclaim.PendingExecutions[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionReflected {
		t.Fatalf("incorporated start reclaim pending projection = %q, want reflected", got)
	}
	before := countClientMutationTranscriptTurns(t, restored, params.ClientMutationID)
	if err := restored.acceptUserInput(
		withQueuedClientMutation(context.Background(), reclaimed),
		reclaimed.Text,
		reclaimed.Images,
		nil,
		false,
	); err != nil {
		t.Fatalf("resume incorporated start: %v", err)
	}
	after := countClientMutationTranscriptTurns(t, restored, params.ClientMutationID)
	if after != before {
		t.Fatalf("incorporated recovery appended duplicate transcript item: before=%d after=%d", before, after)
	}
}

func TestClientMutation_IncorporationFailureWritesOneFailedIdentityBearingUserItem(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	params := appwire.TurnStartParams{
		ClientMutationID: "start-incorporation-failure",
		Input:            []appwire.InputItem{{Type: "text", Text: "preserve failed start"}},
	}
	started, claimed := acceptAndClaimStart(t, sess, params)
	injected := errors.New("deterministic pre-append failure")
	sess.clientMutationPreAppendFailure = func(schema.Turn) error { return injected }

	err := sess.acceptUserInput(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		nil,
		false,
	)
	if !errors.Is(err, injected) {
		t.Fatalf("acceptUserInput error = %v, want %v", err, injected)
	}
	snapshot := sess.clientMutations.Snapshot()
	record := snapshot.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationTerminal ||
		record.ExecutionState != "failed" ||
		record.ProjectionState != appwire.MutationProjectionReflected ||
		len(record.Payload) != 0 {
		t.Fatalf("failed mutation record = %#v", record)
	}
	if _, ok := snapshot.PendingExecutions[params.ClientMutationID]; ok {
		t.Fatal("failed mutation remained runnable")
	}
	if snapshot.ActiveTurnID != "" {
		t.Fatalf("active turn after deterministic failure = %q", snapshot.ActiveTurnID)
	}
	var liveUser, liveFailure int
	for {
		select {
		case event := <-sess.Events():
			switch event.Kind {
			case events.EventUserInput:
				data, _ := event.Data.(events.UserInputData)
				if data.ClientMutationID == params.ClientMutationID && data.StableTurnID == started.Turn.ID {
					liveUser++
				}
			case events.EventError:
				liveFailure++
			}
		default:
			if liveUser != 1 || liveFailure != 1 {
				t.Fatalf("live failed projection: user=%d error=%d, want 1 each", liveUser, liveFailure)
			}
			goto eventsDrained
		}
	}
eventsDrained:
	restored := closeAndRestorePersistedSession(t, sess, dir)
	defer restored.Close()
	var userTurns, failureTurns int
	for _, turn := range restored.history {
		if turn.ClientMutationID != params.ClientMutationID {
			continue
		}
		if turn.StableTurnID != started.Turn.ID {
			t.Fatalf("failed transcript stable turn = %q, want %q", turn.StableTurnID, started.Turn.ID)
		}
		switch turn.Kind {
		case schema.TurnUserInput:
			userTurns++
		case schema.TurnFailure:
			failureTurns++
			if turn.Error == nil || turn.Error.Message == "" {
				t.Fatalf("failure turn has no diagnostic: %#v", turn)
			}
		}
	}
	if userTurns != 1 || failureTurns != 1 {
		t.Fatalf("failed transcript items: user=%d failure=%d, want 1 each", userTurns, failureTurns)
	}
	replayed, err := restored.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("replay failed start receipt: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Turn.ID != started.Turn.ID {
		t.Fatalf("failed start replay = %#v", replayed)
	}
}

func TestClientMutation_StartTranscriptIOFailureRemainsRunnable(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-transcript-io-failure",
		Input:            []appwire.InputItem{{Type: "text", Text: "retry durable append"}},
	}
	started, claimed := acceptAndClaimStart(t, sess, params)
	injected := errors.New("transcript storage unavailable")
	sess.clientMutationTranscriptAppend = func(schema.Turn) error { return injected }
	err := sess.acceptUserInput(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		nil,
		false,
	)
	if !errors.Is(err, injected) {
		t.Fatalf("acceptUserInput error = %v, want %v", err, injected)
	}
	snapshot := sess.clientMutations.Snapshot()
	pending := snapshot.PendingExecutions[params.ClientMutationID]
	if pending.ExecutionState != "accepted" || pending.TurnID != started.Turn.ID {
		t.Fatalf("start after transcript I/O failure = %#v", pending)
	}
	if _, ok := snapshot.BudgetReservations[params.ClientMutationID]; !ok {
		t.Fatal("transcript I/O failure lost start budget reservation")
	}
	if snapshot.Journal[params.ClientMutationID].OperationState != mutationstore.OperationApplied {
		t.Fatalf("transcript I/O failure terminalized start: %#v", snapshot.Journal[params.ClientMutationID])
	}
}

func TestClientMutation_StartTranscriptIOFailureProcessPathRemainsRunnable(t *testing.T) {
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("must not run") }))
	sess, err := NewSession(
		client,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{StateDir: dir, testOnly: testConfig{metaFS: afero.NewMemMapFs()}},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-process-transcript-io-failure",
		Input:            []appwire.InputItem{{Type: "text", Text: "retry whole process path"}},
	}
	started, claimed := acceptAndClaimStart(t, sess, params)
	injected := errors.New("transcript storage unavailable")
	sess.clientMutationTranscriptAppend = func(schema.Turn) error { return injected }
	_, err = sess.processInputKindWithProvenance(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		EntryUserInput,
		nil,
	)
	if !errors.Is(err, injected) {
		t.Fatalf("process claimed start error = %v, want %v", err, injected)
	}
	snapshot := sess.clientMutations.Snapshot()
	pending := snapshot.PendingExecutions[params.ClientMutationID]
	if pending.ExecutionState != "accepted" || pending.TurnID != started.Turn.ID {
		t.Fatalf("start after process-level transcript I/O failure = %#v", pending)
	}
	if snapshot.Journal[params.ClientMutationID].OperationState != mutationstore.OperationApplied {
		t.Fatalf("process-level transcript I/O failure terminalized start: %#v", snapshot.Journal[params.ClientMutationID])
	}
}

func TestClientMutation_StartLifecycleTerminalizesAfterRunnerCompletion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }))
	sess, err := NewSession(
		client,
		withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(dir),
		SessionConfig{StateDir: dir, testOnly: testConfig{metaFS: afero.NewMemMapFs()}},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	params := appwire.TurnStartParams{
		ClientMutationID: "start-runner-terminal",
		Input:            []appwire.InputItem{{Type: "text", Text: "finish this start"}},
	}
	started, claimed := acceptAndClaimStart(t, sess, params)
	ctx := withQueuedClientMutation(context.Background(), claimed)
	if _, err := sess.processInputKindWithProvenance(
		ctx,
		claimed.Text,
		claimed.Images,
		EntryUserInput,
		nil,
	); err != nil {
		t.Fatalf("process claimed start: %v", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	record := snapshot.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationTerminal ||
		record.ExecutionState != "terminal" ||
		len(record.Payload) != 0 {
		t.Fatalf("completed start record = %#v", record)
	}
	if snapshot.ActiveTurnID != "" {
		t.Fatalf("active turn after completion = %q", snapshot.ActiveTurnID)
	}
	if _, pending := snapshot.PendingExecutions[params.ClientMutationID]; pending {
		t.Fatal("completed start remained pending")
	}
	replayed, err := sess.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("replay completed start: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Turn.ID != started.Turn.ID {
		t.Fatalf("completed start replay = %#v", replayed)
	}
}

// crashStartIncorporationAtBoundary claims a start, injects a pre-append
// failure, and crashes the session at the named failure-recovery boundary.
func crashStartIncorporationAtBoundary(t *testing.T, boundary, mutationID, text string) (string, string, appwire.TurnStartParams, appwire.TurnStartResponse, *Session) {
	t.Helper()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	params := appwire.TurnStartParams{
		ClientMutationID: mutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: text}},
	}
	started, claimed := acceptAndClaimStart(t, sess, params)
	failure := errors.New("deterministic pre-append failure")
	crash := errors.New("simulated crash at " + boundary)
	sess.clientMutationPreAppendFailure = func(schema.Turn) error { return failure }
	sess.clientMutationFailureRecoveryFault = func(got string) error {
		if got == boundary {
			return crash
		}
		return nil
	}
	err := sess.acceptUserInput(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		nil,
		false,
	)
	if !errors.Is(err, failure) || !errors.Is(err, crash) {
		t.Fatalf("acceptUserInput error = %v, want failure and crash", err)
	}
	return dir, id, params, started, sess
}

func TestClientMutation_IncorporationFailureCrashBoundariesRecoverWithoutDuplicates(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"after_user", "after_failure"} {
		t.Run(boundary, func(t *testing.T) {
			dir, _, params, started, sess := crashStartIncorporationAtBoundary(
				t, boundary, "start-failure-crash-"+boundary, "recover failed start")
			record := sess.clientMutations.Snapshot().Journal[params.ClientMutationID]
			if record.ExecutionState != "failureRecording" || record.Failure == nil {
				t.Fatalf("crash did not retain failure intent: %#v", record)
			}
			restored := closeAndRestorePersistedSession(t, sess, dir)
			defer restored.Close()
			var userTurns, failureTurns int
			for _, turn := range restored.history {
				if turn.ClientMutationID != params.ClientMutationID {
					continue
				}
				if turn.StableTurnID != started.Turn.ID {
					t.Fatalf("recovered stable turn = %q, want %q", turn.StableTurnID, started.Turn.ID)
				}
				switch turn.Kind {
				case schema.TurnUserInput:
					userTurns++
				case schema.TurnFailure:
					failureTurns++
				}
			}
			if userTurns != 1 || failureTurns != 1 {
				t.Fatalf("recovered failed transcript items: user=%d failure=%d", userTurns, failureTurns)
			}
			recovered := restored.clientMutations.Snapshot()
			if recovered.Journal[params.ClientMutationID].ExecutionState != "failed" {
				t.Fatalf("recovered failure record = %#v", recovered.Journal[params.ClientMutationID])
			}
			if _, pending := recovered.PendingExecutions[params.ClientMutationID]; pending {
				t.Fatal("recovered failure remained pending")
			}
		})
	}
}

// TestRestoreSession_RestoredTranscriptIncludesClientMutationFailureRecovery
// pins restore-tail transcript visibility across the failure-recovery append:
// the entries restore hands to rearmRootDelegateAttentionFromTranscript and the
// TranscriptEntries count on SessionStart must match what transcriptview.ReadTranscriptFull
// sees in the same file, rather than keeping the pre-recovery list.
func TestRestoreSession_RestoredTranscriptIncludesClientMutationFailureRecovery(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"after_user", "after_failure"} {
		t.Run(boundary, func(t *testing.T) {
			dir, id, params, started, sess := crashStartIncorporationAtBoundary(
				t, boundary, "start-failure-recovery-visibility-"+boundary, "recover failed start for the retained list")
			sess.Close()

			var entries []transcript.Entry
			restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{
				testOnly: testConfig{
					delegateAttentionFoldEntries: func(got *transcript.Entries) (attentionfold.Fold, error) {
						entries = got.Retained()
						return attentionfold.FromEntries(entries)
					},
				},
			})
			var sessionStartEntries int
			var gotSessionStart bool
			drained := make(chan struct{})
			restored.ConsumeEventsLossless(func(ev events.SessionEvent) {
				if ev.Kind == events.EventSessionStart {
					if data, ok := ev.Data.(events.SessionStartData); ok {
						sessionStartEntries = data.TranscriptEntries
						gotSessionStart = true
					}
				}
			}, func() { close(drained) })
			restored.Close()
			<-drained
			if entries == nil {
				t.Fatal("restore handed over no transcript entries")
			}
			path := transcriptPath(restored.stateDir, restored.id)
			onDisk, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
			if err != nil {
				t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
			}
			if len(entries) != len(onDisk.Entries) {
				t.Fatalf("retained entries = %d, on-disk entries = %d; the recovery append must be visible to the retained list", len(entries), len(onDisk.Entries))
			}
			if !gotSessionStart || sessionStartEntries != len(onDisk.Entries) {
				t.Fatalf("SessionStart TranscriptEntries = %d (seen=%t), want %d", sessionStartEntries, gotSessionStart, len(onDisk.Entries))
			}
			// Same count and same last turn: the retained list ends where the
			// file ends, so serve's projection fence cannot lag the file. The
			// last turn compared is the last model-history one: the recovered
			// failure's execution ends with a transcript-only completion.
			lastHistory := func(entries []transcript.Entry) transcript.Entry {
				for _, entry := range slices.Backward(entries) {
					if !entry.Turn.Kind.TranscriptOnly() {
						return entry
					}
				}
				return transcript.Entry{}
			}
			lastRetained, lastOnDisk := lastHistory(entries), lastHistory(onDisk.Entries)
			if lastRetained.Turn.StableTurnID != lastOnDisk.Turn.StableTurnID ||
				lastRetained.Turn.Kind != lastOnDisk.Turn.Kind ||
				lastRetained.Turn.ClientMutationID != lastOnDisk.Turn.ClientMutationID {
				t.Fatalf("last retained turn = %#v, want the on-disk last turn %#v", lastRetained.Turn, lastOnDisk.Turn)
			}
			if lastOnDisk.Turn.ClientMutationID != params.ClientMutationID {
				t.Fatalf("on-disk last turn mutation = %q, want the recovered failure %q", lastOnDisk.Turn.ClientMutationID, params.ClientMutationID)
			}
			if lastOnDisk.Turn.StableTurnID != started.Turn.ID {
				t.Fatalf("on-disk last stable turn = %q, want %q", lastOnDisk.Turn.StableTurnID, started.Turn.ID)
			}
		})
	}
}

func TestRecoverClientMutationFailuresNil(t *testing.T) {
	t.Parallel()
	var s *Session
	if err := s.recoverClientMutationFailures(true); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
}

func TestRecoverClientMutationFailuresNilStore(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if err := s.recoverClientMutationFailures(true); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
}

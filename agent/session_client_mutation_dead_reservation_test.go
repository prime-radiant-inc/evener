package agent

import (
	"errors"
	"slices"
	"testing"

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
		{method: clientMutationMethodDrain, id: "drain", send: func(s *Session) error {
			_, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
				ClientMutationID:      "drain",
				ExpectedQueueRevision: revision,
				Input:                 []appwire.InputItem{{Type: "text", Text: "steer"}},
			})
			return err
		}},
		{method: clientMutationMethodPromote, id: "promote", send: func(s *Session) error {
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
	for i, method := range []string{clientMutationMethodDrain, clientMutationMethodPromote} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dying := newQueuePersistTestSession(t, dir)
			defer dying.Close()
			queueFirstAndSecond(t, dying)
			before := dying.clientMutations.snapshot()
			headID := before.InputQueue[0].ID
			transform := queueHeadTransforms(headID, before.QueueRevision)[i]
			failNextReservation(dying)
			if err := transform.send(dying); err == nil {
				t.Fatal("the transform outlived its process")
			}

			restored := restoreQueuePersistTestSession(t, dir, dying.ID())
			defer restored.Close()
			record := restored.clientMutations.snapshot().Journal[transform.id]
			if record.OperationState != clientMutationOperationInFlight || len(record.StableQueueEntryIDs) == 0 {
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
	s.clientMutations.faults.AfterReservation = func() error {
		s.clientMutations.faults.AfterReservation = nil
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
	snapshot := s.clientMutations.snapshot()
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
		if transform.method == clientMutationMethodDrain {
			steering = []string{transform.id}
		}
		for range 2 {
			if err := transform.send(s); err != nil {
				t.Fatalf("retry: %v", err)
			}
		}
		if got := s.clientMutations.snapshot().SteeringOrder; !slices.Equal(got, steering) {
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
		snapshot := s.clientMutations.snapshot()
		if transform.method == clientMutationMethodPromote {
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
	for _, entry := range s.clientMutations.snapshot().InputQueue {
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
			if record := sess.clientMutations.snapshot().Journal[transform.id]; record.OperationState != clientMutationOperationInFlight {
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
		clientMutationMethodStart: func(s *Session, _ string) error {
			_, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "request", Input: typed})
			return err
		},
		clientMutationMethodQueue: func(s *Session, _ string) error {
			_, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "request", Input: typed})
			return err
		},
		clientMutationMethodSteer: func(s *Session, _ string) error {
			_, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "request", Input: typed})
			return err
		},
		clientMutationMethodDrain: func(s *Session, _ string) error {
			_, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: "request", Input: typed})
			return err
		},
		clientMutationMethodUrlsRemove: func(s *Session, linkID string) error {
			_, err := s.RemoveSessionURL("request", linkID)
			return err
		},
	} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dying := newQueuePersistTestSession(t, dir)
			defer dying.Close()
			link, err := dying.addSessionURL("https://example.test/a", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := dying.persistNotesMeta(); err != nil {
				t.Fatal(err)
			}
			failNextReservation(dying)
			if err := send(dying, link.ID); err == nil {
				t.Fatal("the request outlived its process")
			}

			restored := restoreQueuePersistTestSession(t, dir, dying.ID())
			defer restored.Close()
			if record := restored.clientMutations.snapshot().Journal["request"]; record.OperationState != clientMutationOperationInFlight {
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
			snapshot := restored.clientMutations.snapshot()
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
			if method == clientMutationMethodUrlsRemove {
				wantMessages, wantLinks = 0, 0
			}
			if links := len(restored.snapshotSessionURLsLocked()); messages != wantMessages || links != wantLinks {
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
	request, err := newClientMutationRequest(clientMutationMethodUrlsRemove, "running", struct{ ID string }{ID: "link"})
	if err != nil {
		t.Fatal(err)
	}
	running, err := s.clientMutations.reserve(request)
	if err != nil {
		t.Fatal(err)
	}
	steer := func() error {
		_, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "steer", Input: []appwire.InputItem{{Type: "text", Text: "typed"}}})
		return err
	}
	s.clientMutations.faults.BeforeEffectSnapshotRename = func() error { return errors.New("no space left") }
	if err := steer(); err == nil {
		t.Fatal("the steer succeeded on a disk that refused it")
	}
	s.clientMutations.faults.BeforeEffectSnapshotRename = nil
	if blockers := s.retirementInputBlockers(); len(blockers) == 0 {
		t.Error("the running attempt does not hold the daemon")
	}
	if err := s.clientMutations.update(running.Lease, func(_ *clientMutationSnapshot, record *clientMutationRecord) error {
		rejectClientMutation(record, appwire.Conflict("no such link"))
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
	if steering := s.clientMutations.snapshot().SteeringOrder; !slices.Equal(steering, []string{"steer"}) {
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
		ExpectedEntryID:  dying.clientMutations.snapshot().InputQueue[0].ID,
	}
	failNextReservation(dying)
	if _, err := dying.AcceptClientMutationCancelQueued(cancel); err == nil {
		t.Fatal("the cancel outlived its process")
	}

	queue, _, err := ReadPersistedClientMutationProjection(t.Context(), dir, dying.ID())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(queue.ClientMutationIDs, []string{"second"}) {
		t.Fatalf("queue of the stopped session = %+v, want only the other message", queue)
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
			if err := transform.send(s); transform.method != clientMutationMethodDrain {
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
		ExpectedQueueRevision: store.store.snapshot().QueueRevision,
	}
	store.store.faults.AfterReservation = func() error { return errors.New("stopped after the reservation") }
	if _, err := store.AcceptTurnDrainAsSteer(drain, actor); err == nil {
		t.Fatal("the drain outlived its process")
	}

	reopened, err := NewHeadlessClientMutationStore(stateDir, headlessSessionID, HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatal(err)
	}
	claim, ok, err := reopened.ClaimNextTurn(false)
	if err != nil || !ok || claim.ClientMutationID != "first" {
		t.Fatalf("claim = %+v ok=%t err=%v, want the waiting message", claim, ok, err)
	}
	if _, err := reopened.AcceptTurnDrainAsSteer(drain, actor); err != nil {
		t.Fatalf("retry of the drain: %v", err)
	}
	if steering := reopened.store.snapshot().SteeringOrder; len(steering) != 0 {
		t.Fatalf("steering = %v, want none: the message runs already", steering)
	}
}

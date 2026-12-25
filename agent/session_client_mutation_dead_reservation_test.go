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

// queueHeadTransforms returns one transform per method that reserves entries,
// all naming the queue head headID at queue revision revision.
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
		{method: clientMutationMethodCancel, id: "cancel", send: func(s *Session) error {
			_, err := s.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
				ClientMutationID: "cancel",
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
	for i, method := range []string{clientMutationMethodDrain, clientMutationMethodPromote, clientMutationMethodCancel} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			dying := newQueuePersistTestSession(t, dir)
			defer dying.Close()
			for _, text := range []string{"first", "second"} {
				if _, err := dying.AcceptClientMutationQueue(appwire.TurnQueueParams{
					ClientMutationID: text,
					Input:            []appwire.InputItem{{Type: "text", Text: text}},
				}); err != nil {
					t.Fatalf("queue %s: %v", text, err)
				}
			}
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

		// The message is running, so a late retry can no longer have it. The
		// drain still takes the other one.
		var steering []string
		if transform.method == clientMutationMethodDrain {
			steering = []string{transform.id}
		}
		for range 2 {
			if err := transform.send(s); transform.method == clientMutationMethodCancel {
				requireNotAccepted(t, err)
			} else if err != nil {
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
		want := 1
		if transform.method == clientMutationMethodCancel {
			want = 0
		}
		if got := waitingMessageCount(s, "first"); got != want {
			t.Fatalf("reserved message waits in %d places, want %d", got, want)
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

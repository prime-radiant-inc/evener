package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// TestPersistedClientMutationProjectionMatchesRestore kills a session at each
// point accepted input can be left unfinished and reads what its files still
// owe. The answer is the one the restored session gives, so a client that shows
// the waiting input before the resume sees nothing appear, vanish or double
// when the session comes back.
func TestPersistedClientMutationProjectionMatchesRestore(t *testing.T) {
	t.Parallel()
	const start, queue, steer = "cold-start", "cold-queue", "cold-steer"
	text := []appwire.InputItem{{Type: "text", Text: "unfinished"}}
	acceptStart := func(t *testing.T, sess *Session) {
		t.Helper()
		if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: start, Input: text}); err != nil {
			t.Fatalf("AcceptClientMutationStart: %v", err)
		}
	}
	acceptQueue := func(t *testing.T, sess *Session) {
		t.Helper()
		if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: queue, Input: text}); err != nil {
			t.Fatalf("AcceptClientMutationQueue: %v", err)
		}
	}
	claim := func(t *testing.T, sess *Session) queuedInput {
		t.Helper()
		claimed, ok, err := sess.claimClientMutationStart()
		if err != nil || !ok {
			t.Fatalf("claimClientMutationStart: ok=%v err=%v", ok, err)
		}
		return claimed
	}
	record := func(sess *Session, claimed queuedInput) error {
		return sess.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, false)
	}
	// failStart lets an accepted start fail and the process die at boundary of
	// recording that failure.
	failStart := func(t *testing.T, sess *Session, boundary string) {
		t.Helper()
		acceptStart(t, sess)
		claimed := claim(t, sess)
		sess.clientMutationPreAppendFailure = func(schema.Turn) error { return errors.New("append failed") }
		sess.clientMutationFailureRecoveryFault = func(reached string) error {
			if reached == boundary {
				return errors.New("crash")
			}
			return nil
		}
		if err := record(sess, claimed); err == nil {
			t.Fatal("acceptUserInput succeeded, want the crash")
		}
	}
	// setState puts one execution back to a state an earlier write left, for a
	// crash between the transcript append and the store's own mark.
	setState := func(t *testing.T, sess *Session, id, state string) {
		t.Helper()
		if err := sess.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
			pending := snapshot.PendingExecutions[id]
			pending.ExecutionState = state
			pending.ProjectionState = appwire.MutationProjectionPending
			snapshot.PendingExecutions[id] = pending
			entry := snapshot.Journal[id]
			entry.ExecutionState = state
			entry.ProjectionState = appwire.MutationProjectionPending
			snapshot.Journal[id] = entry
			return nil
		}); err != nil {
			t.Fatalf("set %s to %s: %v", id, state, err)
		}
	}

	for _, tc := range []struct {
		name  string
		crash func(t *testing.T, sess *Session)
		want  []string
		// cutOff is the message of a turn the crash cut off, or whose failure it
		// did: it does not wait, and its turn is still to be finished.
		cutOff []string
	}{
		{"nothing accepted", func(*testing.T, *Session) {}, nil, nil},
		{"accepted", func(t *testing.T, sess *Session) {
			acceptStart(t, sess)
			acceptQueue(t, sess)
		}, []string{start, queue}, nil},
		{"start claimed, not recorded", func(t *testing.T, sess *Session) {
			acceptStart(t, sess)
			claim(t, sess)
		}, []string{start}, nil},
		{"queued message claimed, not recorded", func(t *testing.T, sess *Session) {
			acceptQueue(t, sess)
			if claimed, err := sess.popQueueHeadRefusingPoison(); err != nil || claimed.ClientMutationID != queue {
				t.Fatalf("claimed %q, err %v; want the queued message", claimed.ClientMutationID, err)
			}
		}, []string{queue}, nil},
		{"start recorded, not marked", func(t *testing.T, sess *Session) {
			acceptStart(t, sess)
			acceptQueue(t, sess)
			if err := record(sess, claim(t, sess)); err != nil {
				t.Fatalf("acceptUserInput: %v", err)
			}
			setState(t, sess, start, "claimed")
		}, []string{queue}, []string{start}},
		{"start recorded and marked", func(t *testing.T, sess *Session) {
			acceptStart(t, sess)
			if err := record(sess, claim(t, sess)); err != nil {
				t.Fatalf("acceptUserInput: %v", err)
			}
		}, nil, []string{start}},
		{"start failed, failure not recorded", func(t *testing.T, sess *Session) {
			failStart(t, sess, "after_user")
		}, nil, []string{start}},
		{"start failed, nothing recorded", func(t *testing.T, sess *Session) {
			failStart(t, sess, "before_user")
		}, []string{start}, nil},
		{"steer not recorded", func(t *testing.T, sess *Session) {
			setTestClientMutationActiveTurn(t, sess, "turn_running")
			if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: steer, Input: text}); err != nil {
				t.Fatalf("AcceptClientMutationSteer: %v", err)
			}
		}, []string{steer}, nil},
		{"Stop accepted, not finished", func(t *testing.T, sess *Session) {
			acceptStart(t, sess)
			acceptQueue(t, sess)
			turnID := claim(t, sess).StableTurnID
			if err := sess.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
				payload := json.RawMessage(`{"clientMutationId":"cold-stop"}`)
				hash := sha256.Sum256(payload)
				snapshot.Journal["cold-stop"] = clientMutationRecord{
					ClientMutationID:  "cold-stop",
					Method:            clientMutationMethodInterrupt,
					OperationState:    clientMutationOperationInFlight,
					ExecutionState:    "interruptRequested",
					ProjectionState:   appwire.MutationProjectionReflected,
					Payload:           payload,
					PayloadHash:       hex.EncodeToString(hash[:]),
					AttemptGeneration: 1,
				}
				snapshot.InterruptFence = &clientMutationInterruptFence{ClientMutationID: "cold-stop", ExpectedTurnID: turnID}
				return nil
			}); err != nil {
				t.Fatalf("arm the interrupt fence: %v", err)
			}
		}, []string{queue, start}, nil},
		{"steer parked by a Stop", func(t *testing.T, sess *Session) {
			setTestClientMutationActiveTurn(t, sess, "turn_running")
			if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: steer, Input: text}); err != nil {
				t.Fatalf("AcceptClientMutationSteer: %v", err)
			}
			if err := sess.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
				snapshot.SteeringHeld = true
				return nil
			}); err != nil {
				t.Fatalf("hold the steering: %v", err)
			}
		}, []string{steer}, nil},
		{"start behind a message parked by a Stop", func(t *testing.T, sess *Session) {
			acceptQueue(t, sess)
			acceptStart(t, sess)
			if err := sess.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
				snapshot.QueueHeld = true
				return nil
			}); err != nil {
				t.Fatalf("hold the queue: %v", err)
			}
		}, []string{queue, start}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			sess := newQueuePersistTestSession(t, dir)
			defer sess.Close()
			if err := sess.ensureClientMutationStore(); err != nil {
				t.Fatalf("ensureClientMutationStore: %v", err)
			}
			tc.crash(t, sess)
			image := filepath.Join(t.TempDir(), "crashed")
			if err := os.CopyFS(image, os.DirFS(dir)); err != nil {
				t.Fatalf("copy the crash image: %v", err)
			}

			coldQueue, coldPending, err := ReadPersistedClientMutationProjection(t.Context(), image, sess.ID())
			if err != nil {
				t.Fatalf("ReadPersistedClientMutationProjection: %v", err)
			}
			var got []string
			for _, pending := range coldPending {
				got = append(got, pending.ClientMutationID)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("waiting input = %q, want %q", got, tc.want)
			}

			unfinished, runs, err := ReadPersistedUnfinishedInput(t.Context(), image, sess.ID())
			if err != nil {
				t.Fatalf("ReadPersistedUnfinishedInput: %v", err)
			}
			if want := slices.Sorted(slices.Values(slices.Concat(tc.want, tc.cutOff))); !slices.Equal(unfinished, want) {
				t.Errorf("unfinished input = %q, want %q", unfinished, want)
			}

			restored := restoreQueuePersistTestSession(t, image, sess.ID())
			defer restored.Close()
			if want := restored.hasRunnableClientMutationStart() || restored.hasPendingUserInputToRun(); runs != want {
				t.Errorf("unfinished input runs = %v before the resume, %v after it", runs, want)
			}
			restoredQueue, restoredPending := restored.ClientMutationProjection()
			// The resume records a message that ended, so the transcript shows it.
			coldPending = slices.DeleteFunc(coldPending, func(pending appwire.PendingMutation) bool {
				return pending.ExecutionState == appwire.PendingMutationEnded
			})
			if !reflect.DeepEqual(coldQueue, restoredQueue) {
				t.Errorf("queue before the resume = %+v\nafter it = %+v", coldQueue, restoredQueue)
			}
			if len(coldPending)+len(restoredPending) > 0 && !reflect.DeepEqual(coldPending, restoredPending) {
				t.Errorf("pending before the resume = %+v\nafter it = %+v", coldPending, restoredPending)
			}

			// A steer alone is no work to stop until a turn takes it.
			if !restored.sessionWorkPending() {
				return
			}
			// A Stop a client sends again may come before the resumed session
			// runs any of this input. None of it runs then.
			if _, err := restored.InterruptClientMutation(t.Context(), appwire.TurnInterruptParams{ClientMutationID: "mutation-stop-again"}, func() {}); err != nil {
				t.Fatalf("Stop after the resume: %v", err)
			}
			if restored.hasRunnableClientMutationStart() || restored.hasPendingUserInputToRun() {
				t.Error("a stopped session still has input to run")
			}
		})
	}
}

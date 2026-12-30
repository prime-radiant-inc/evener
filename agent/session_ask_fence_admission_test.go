package agent

import (
	"encoding/json"
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

func TestAskFenceAdmissionRefusesStalePair(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"start", "queue", "steer"} {
		t.Run(mode, func(t *testing.T) {
			s := newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(t.TempDir()))
			armLiveAskExecution(s)
			appendAsk(s, "Q1")
			appendAsk(s, "Q2")
			payload := []byte(`{"clientMutationId":"stale-answer","input":[{"type":"text","text":"answer-sentinel"}],"expectedAskRevision":1,"expectedAskBootGeneration":"previous-boot"}`)
			accept := func() error {
				switch mode {
				case "start":
					var params appwire.TurnStartParams
					if err := json.Unmarshal(payload, &params); err != nil {
						t.Fatal(err)
					}
					_, err := s.AcceptClientMutationStart(params)
					return err
				case "queue":
					var params appwire.TurnQueueParams
					if err := json.Unmarshal(payload, &params); err != nil {
						t.Fatal(err)
					}
					_, err := s.AcceptClientMutationQueue(params)
					return err
				default:
					var params appwire.TurnSteerParams
					if err := json.Unmarshal(payload, &params); err != nil {
						t.Fatal(err)
					}
					_, err := s.AcceptClientMutationSteer(params)
					return err
				}
			}
			for attempt := range 2 {
				err := accept()
				var wire appwire.WireError
				if !errors.As(err, &wire) {
					t.Fatalf("attempt %d admitted a stale answer, error=%v", attempt, err)
				}
				data, ok := appwire.DecodedErrorData(wire.Data)
				if !ok || data.EvenerErrorInfo != "ask-fence-mismatch" || data.ClientMutationID != "stale-answer" || data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
					t.Fatalf("attempt %d refusal = %#v, error=%v", attempt, wire, err)
				}
			}
			if got := s.askPendingCount(); got != 2 {
				t.Fatalf("pending questions = %d, want 2", got)
			}
			snapshot := s.clientMutations.Snapshot()
			if snapshot.Journal["stale-answer"].OperationState != mutationstore.OperationRejected || len(snapshot.InputQueue) != 0 || len(snapshot.PendingExecutions) != 0 {
				t.Fatalf("refused mutation has runnable work: %+v", snapshot)
			}
			if got := s.clientMutationTranscriptItems("stale-answer", ""); got.User || got.Steering {
				t.Fatalf("refused answer reached transcript: %+v", got)
			}
		})
	}
}

// Unfenced queue and steer accept ordinary input even when no question is
// pending. Only a caller supplying the question fence asks for a comparison
// against the observed set (docs/internals/managers.md#question-fences).
func TestAskFenceEmptySetArrivalAdmitsUnbranched(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	disarmTestInterruptFence(t, sess)

	if sess.HasPendingAsk() {
		t.Fatal("test setup broken: session must start with an empty pending set")
	}

	// A queued answer-shaped arrival against the empty set: admitted, applied.
	queue, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "mutation-empty-set-queue",
		Input:            []appwire.InputItem{{Type: "text", Text: "delayed answer"}},
	})
	if err != nil {
		t.Fatalf("queue against empty pending set: %v", err)
	}
	if queue.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("queue disposition = %q, want applied (today's unbranched admission)", queue.Receipt.Disposition)
	}

	// A user steer against the empty set: admitted, applied.
	steer, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "mutation-empty-set-steer",
		Input:            []appwire.InputItem{{Type: "text", Text: "delayed answer"}},
	})
	if err != nil {
		t.Fatalf("steer against empty pending set: %v", err)
	}
	if steer.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("steer disposition = %q, want applied (today's unbranched admission)", steer.Receipt.Disposition)
	}

	// Admitting plain input leaves the pending set empty.
	if _, got := sess.PendingAskSnapshot(); got == nil || len(got.Calls) != 0 {
		t.Fatalf("pending set after empty-set arrivals = %+v, want authoritative absence", got)
	}
}

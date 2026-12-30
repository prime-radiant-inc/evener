package agent

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
)

func requireAskFenceError(t *testing.T, err error, info appwire.ErrorInfo) {
	t.Helper()
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("error=%v, want typed %s", err, info)
	}
	data, ok := appwire.DecodedErrorData(wire.Data)
	if !ok || data.EvenerErrorInfo != info {
		t.Fatalf("error data=%+v, want %s", data, info)
	}
}

func TestAskFenceEmptyAndMalformedCaptureRefused(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(t.TempDir()))
	s.SetBootGeneration("current")
	_, pair := s.PendingAskSnapshot()
	_, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "empty-fence", Input: clientMutationInput("input", nil, nil), ExpectedAskRevision: &pair.Revision, ExpectedAskBootGeneration: pair.BootGeneration})
	requireAskFenceError(t, err, appwire.ErrorAskFenceMismatch)
	_, err = s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "empty-steer-fence", Input: clientMutationInput("input", nil, nil), ExpectedAskRevision: &pair.Revision, ExpectedAskBootGeneration: pair.BootGeneration})
	requireAskFenceError(t, err, appwire.ErrorAskFenceMismatch)
	// Inject the explicitly unreachable malformed representation directly:
	// a nonempty question set whose exhaustive capture names nothing.
	_, err = captureAskFence(&appwire.PendingQuestion{Count: 1}, pair, &pair.Revision, pair.BootGeneration)
	requireAskFenceError(t, err, appwire.ErrorAskFenceMismatch)
	armLiveAskExecution(s)
	appendAsk(s, "legacy-test")
	s.mu.Lock()
	s.questions.Replace(append(s.questions.Questions(), admission.AskQuestion{Question: "legacy"}, admission.AskQuestion{Question: "partial-id", TurnID: "only-one-id"}))
	s.mu.Unlock()
	question, state := s.PendingAskSnapshot()
	capture, err := captureAskFence(question, state, &state.Revision, state.BootGeneration)
	if err != nil || len(capture.Resolution.Calls) != 1 || capture.Resolution.LegacyCount != 2 {
		t.Fatalf("nonexhaustive capture=%+v err=%v", capture, err)
	}
}

func TestAskFenceSteerCaptureSurvivesJournalReopenAndCopy(t *testing.T) {
	t.Parallel()
	s := newDurableAdmissionAskSession(t, SessionConfig{})
	seedDurableAdmissionAsk(t, s)
	s.SetBootGeneration("current")
	_, pair := s.PendingAskSnapshot()
	params := appwire.TurnSteerParams{ClientMutationID: "fenced-steer", Input: clientMutationInput("answer", nil, nil), ExpectedAskRevision: &pair.Revision, ExpectedAskBootGeneration: pair.BootGeneration}
	first, err := s.AcceptClientMutationSteer(params)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := newClientMutationStore(s.stateDir, s.ID())
	if err != nil {
		t.Fatal(err)
	}
	record := reopened.Snapshot().Journal[params.ClientMutationID]
	p := record.Preconditions
	if p.ExpectedAskRevision == nil || *p.ExpectedAskRevision != pair.Revision || p.ExpectedAskBootGeneration != pair.BootGeneration || len(p.AskCaptures) != 1 || !reflect.DeepEqual(p.AskCaptures[0].Resolution.Calls, pair.Calls) {
		t.Fatalf("reopened capture=%+v", p)
	}
	p.AskCaptures[0].Resolution.Calls[0].CallID = "mutated-snapshot"
	if got := reopened.Snapshot().Journal[params.ClientMutationID].Preconditions.AskCaptures[0].Resolution.Calls; !reflect.DeepEqual(got, pair.Calls) {
		t.Fatalf("capture aliases snapshot=%+v", got)
	}
	s.clearAskPending()
	replay, err := s.AcceptClientMutationSteer(params)
	if err != nil || replay.Receipt.Disposition != appwire.MutationDispositionReplayed || replay.Receipt.TurnID != first.Receipt.TurnID {
		t.Fatalf("replay=%+v err=%v", replay, err)
	}
}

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

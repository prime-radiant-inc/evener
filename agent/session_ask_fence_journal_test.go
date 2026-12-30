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

func appendAsk(s *Session, question string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.questions.AppendCall([]admission.AskQuestion{{Question: question, Options: []string{"yes", "no"}}}, []byte(`{"questions":[{}]}`), s.execution.turnID, "call-"+question)
	s.syncIdleBlockedLocked()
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
	_, pair := seedAskFence(t, s, "current")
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

func TestAskFenceDrainAndPromoteCarryCapturesAndUnfencedDominates(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"drain_fenced", "drain_mixed", "drain_extra_unfenced", "promote_fenced", "promote_unfenced"} {
		t.Run(mode, func(t *testing.T) {
			s := newDurableAdmissionAskSession(t, SessionConfig{})
			_, initial := seedAskFence(t, s, "current")
			enqueue := func(id string, fenced bool) {
				p := appwire.TurnQueueParams{ClientMutationID: id, Input: clientMutationInput(id, nil, nil)}
				if fenced {
					_, pair := s.PendingAskSnapshot()
					p.ExpectedAskRevision = &pair.Revision
					p.ExpectedAskBootGeneration = pair.BootGeneration
				}
				if _, err := s.AcceptClientMutationQueue(p); err != nil {
					t.Fatal(err)
				}
			}
			enqueue("source1", mode != "promote_unfenced")
			appendFenceAsk(t, s, "ask2", initial.Calls[0].TurnID)
			want := initial.Calls
			if mode == "drain_fenced" || mode == "drain_mixed" {
				enqueue("source2", mode == "drain_fenced")
				if mode == "drain_fenced" {
					_, pending := s.PendingAskSnapshot()
					want = pending.Calls
				}
			}
			appendFenceAsk(t, s, "ask3", initial.Calls[0].TurnID)
			var err error
			if mode == "promote_fenced" || mode == "promote_unfenced" {
				_, err = s.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: "replacement", Index: 0})
			} else {
				snapshot := s.clientMutations.Snapshot()
				p := appwire.TurnDrainAsSteerParams{ClientMutationID: "replacement", ExpectedQueueRevision: snapshot.QueueRevision}
				if mode == "drain_extra_unfenced" {
					p.Input = clientMutationInput("new unfenced input", nil, nil)
				}
				_, err = s.AcceptClientMutationDrainAsSteer(p)
			}
			if err != nil {
				t.Fatal(err)
			}
			reopened, err := newClientMutationStore(s.stateDir, s.ID())
			if err != nil {
				t.Fatal(err)
			}
			record := reopened.Snapshot().Journal["replacement"]
			fenced := mode == "drain_fenced" || mode == "promote_fenced"
			if fenced {
				captures := 1
				if mode == "drain_fenced" {
					captures = 2
				}
				if len(record.Preconditions.AskCaptures) != captures || !reflect.DeepEqual(record.Preconditions.AskResolution().Calls, want) {
					t.Fatalf("replacement lost captures %+v", record.Preconditions)
				}
			} else if len(record.Preconditions.AskCaptures) != 0 {
				t.Fatalf("unfenced source lost dominance %+v", record.Preconditions)
			}
			if !s.injectDrainedSteering() {
				t.Fatal("replacement not delivered")
			}
			if fenced {
				assertAskEvidence(t, s, "replacement", want, 0)
			} else {
				for _, turn := range s.history {
					if turn.ClientMutationID == "replacement" && turn.AskResolution != nil {
						t.Fatalf("unfenced replacement unexpectedly scoped %+v", turn)
					}
				}
			}
			assertPending := func(sess *Session) {
				_, got := sess.PendingAskSnapshot()
				switch mode {
				case "drain_fenced":
					assertFenceSurvivor(t, sess, "ask3")
				case "promote_fenced":
					if len(got.Calls) != 2 || got.Calls[0].CallID != "ask2" || got.Calls[1].CallID != "ask3" {
						t.Fatalf("promote survivors %+v", got)
					}
				default:
					if sess.askPendingCount() != 0 {
						t.Fatalf("unfenced input not whole-set %+v", got)
					}
				}
			}
			assertPending(s)
			assertPending(closeAndRestoreSession(t, s, s.stateDir))
		})
	}
}

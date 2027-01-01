package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/asktest"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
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

func TestAskFenceSnapshotMetadataUsesFullLiveArguments(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                string
		mutate              func(*schema.AskUserQuestion)
		multiple            bool
		complete, truncated bool
	}{
		{name: "complete", complete: true},
		{name: "description", mutate: func(q *schema.AskUserQuestion) { q.Options[0].Description = "decision description" }},
		{name: "recommended", mutate: func(q *schema.AskUserQuestion) { q.Options[0].Recommended = true }},
		{name: "multi_select", mutate: func(q *schema.AskUserQuestion) { q.MultiSelect = true }},
		{name: "why", mutate: func(q *schema.AskUserQuestion) { q.Why = "decision reason" }},
		{name: "if_unanswered", mutate: func(q *schema.AskUserQuestion) { q.IfUnanswered = "fallback" }},
		{name: "two_questions", multiple: true},
		{name: "question_cut", mutate: func(q *schema.AskUserQuestion) { q.Question = strings.Repeat("界", 201) }, truncated: true},
		{name: "label_cut", mutate: func(q *schema.AskUserQuestion) { q.Options[0].Label = strings.Repeat("界", 81) }, truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestSession(t)
			armLiveAskExecution(s)
			s.SetBootGeneration("snapshot-boot")
			q := schema.AskUserQuestion{Question: "question", Options: []schema.AskUserOption{{Label: "one"}, {Label: "two"}}}
			if tc.mutate != nil {
				tc.mutate(&q)
			}
			questions := []schema.AskUserQuestion{q}
			if tc.multiple {
				questions = append(questions, q)
			}
			args, err := json.Marshal(struct {
				Questions []schema.AskUserQuestion `json:"questions"`
			}{questions})
			if err != nil {
				t.Fatal(err)
			}
			var input map[string]any
			if err := json.Unmarshal(args, &input); err != nil {
				t.Fatal(err)
			}
			// Input requires description even when empty, unlike persisted state.
			for i, rawQuestion := range input["questions"].([]any) {
				for j, option := range rawQuestion.(map[string]any)["options"].([]any) {
					option.(map[string]any)["description"] = questions[i].Options[j].Description
				}
			}
			res := s.reg.ExecuteCall(context.WithValue(tripwireCtx(t), ctxToolCallID, "displayed-call"), s.env, agenttest.AskUserCall("displayed-call", input))
			if res.IsError {
				t.Fatalf("fixture invalid %+v", res)
			}
			excerpt, state := s.PendingAskSnapshot()
			if excerpt == nil || excerpt.Complete == nil || excerpt.Truncated == nil || *excerpt.Complete != tc.complete || *excerpt.Truncated != tc.truncated || excerpt.TurnID != "turn-live" || excerpt.CallID != "displayed-call" || excerpt.Count != len(questions) || state.BootGeneration != "snapshot-boot" || state.CompositeTotal != 1 || state.CalllessCount != 0 {
				t.Fatalf("excerpt=%+v state=%+v", excerpt, state)
			}
			*excerpt.Complete = !*excerpt.Complete
			*excerpt.Truncated = !*excerpt.Truncated
			excerpt.Options[0] = "mutated"
			state.Calls[0].CallID = "mutated"
			again, calls := s.PendingAskSnapshot()
			if *again.Complete != tc.complete || *again.Truncated != tc.truncated || again.Options[0] == "mutated" || calls.Calls[0].CallID != "displayed-call" {
				t.Fatal("snapshot aliases session")
			}
		})
	}
}

func TestAskFenceSnapshotExhaustiveAndDisplayedLegacyHasNoBorrowedIdentity(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.SetBootGeneration("current")
	composites := appwire.MaxPendingAskComposites + 1
	s.mu.Lock()
	s.questions.Replace([]admission.AskQuestion{{Question: "first legacy"}})
	s.syncIdleBlockedLocked()
	for i := range composites {
		s.execution.turnID = fmt.Sprintf("turn-%d", i)
		s.questions.AppendCall([]admission.AskQuestion{{Question: "named"}}, []byte(`{"questions":[{"question":"named"}]}`), s.execution.turnID, fmt.Sprintf("call-%d", i))
		s.syncIdleBlockedLocked()
	}
	s.mu.Unlock()
	excerpt, state := s.PendingAskSnapshot()
	if excerpt.TurnID != "" || excerpt.CallID != "" || excerpt.Complete != nil || excerpt.Truncated != nil || excerpt.Count != composites+1 || state.CompositeTotal != composites || len(state.Calls) != composites || state.CalllessCount != 1 || state.CallsTruncated {
		t.Fatalf("owner clamped or borrowed displayed identity excerpt=%+v state=%+v", excerpt, state)
	}
	capture, err := captureAskFence(excerpt, state, &state.Revision, state.BootGeneration)
	if err != nil || len(capture.Resolution.Calls) != composites || capture.Resolution.LegacyCount != 1 {
		t.Fatalf("capture=%+v error=%v", capture, err)
	}
}

func TestAskFenceChildBootDurableBeforeCreateAndResumeInput(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	requests := make(chan struct{}, 2)
	var root *Session
	providerInput := func(expected string) func(llm.Request) llm.Response {
		return func(req llm.Request) llm.Response {
			sub := root.getSub(req.SessionID)
			if sub == nil {
				t.Errorf("provider input has no adopted child runtime: %q", req.SessionID)
			} else {
				durable, err := os.ReadFile(schema.BootGenerationPath(root.stateDir, sub.sess.ID()))
				if err != nil || sub.sess.BootGeneration() != expected || strings.TrimSpace(string(durable)) != expected {
					t.Errorf("provider input generation=%q durable=%q error=%v, want %q", sub.sess.BootGeneration(), durable, err, expected)
				}
			}
			requests <- struct{}{}
			return agenttest.FinalResponse("child-result")
		}
	}
	client.Register(newFakeAdapter("openai", providerInput("1")))
	root = newSession(t, withClient(client), withConfig(SessionConfig{StateDir: t.TempDir(), MaxSubagentDepth: 1, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}}))
	result := root.createDelegate(context.Background(), delegateArgs{Task: "child-input", DelegationAllowance: new(0)})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	for cycle := range 2 {
		sub := root.getSub(result.ChildSessionID)
		if sub == nil {
			t.Fatal("missing child")
		}
		sub.mu.Lock()
		done := sub.done
		sub.mu.Unlock()
		select {
		case <-done:
		case <-tripwireCtx(t).Done():
			t.Fatal("child did not finish")
		}
		select {
		case <-requests:
		default:
			t.Fatal("provider input not reached")
		}
		generation := sub.sess.BootGeneration()
		durable, err := os.ReadFile(schema.BootGenerationPath(root.stateDir, sub.sess.ID()))
		if err != nil || generation != appwire.BootGeneration(uint64(cycle+1)) || strings.TrimSpace(string(durable)) != generation {
			t.Fatalf("cycle=%d generation=%q durable=%q err=%v", cycle, generation, durable, err)
		}
		if cycle == 0 {
			root.delegateController.mu.Lock()
			root.delegateController.maxRetainedTerminal = 1
			root.delegateController.mu.Unlock()
			if err := root.reclaimDelegateRuntimeCapacity(1); err != nil {
				t.Fatal(err)
			}
			if root.getSub(result.ChildSessionID) != nil {
				t.Fatal("runtime not reclaimed")
			}
			client.Register(newFakeAdapter("openai", providerInput("2")))
			outcome := (delegateRuntime{owner: root}).send(context.Background(), result.DelegateID, "followup-input", 0)
			if outcome.result.Err != nil {
				t.Fatal(outcome.result.Err)
			}
		}
	}
}

func seedAskFence(t *testing.T, s *Session, generation string) (context.Context, *appwire.PendingAskState) {
	t.Helper()
	ctx := seedDurableAdmissionAsk(t, s)
	s.SetBootGeneration(generation)
	_, pair := s.PendingAskSnapshot()
	return ctx, pair
}

func armLiveAskExecution(s *Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.execution.turnID = "turn-live"
}

// appendFenceAsk records a same-execution ask with the real transcript append
// door, then runs the real ask tool's live append. No provider scheduling is
// needed to place this specific admission-to-consumption interleaving.
func appendFenceAsk(t *testing.T, s *Session, callID, turnID string) {
	t.Helper()
	call := agenttest.AskUserCall(callID, agenttest.AskUserArgsValid())
	assistant := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}})
	assistant.TurnID = turnID
	result := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "ask_user", ToolCallID: callID, ToolState: asktest.CanonicalAskToolState(t, agenttest.AskUserArgsValid())}}}})
	result.TurnID = turnID
	for _, turn := range []schema.Turn{assistant, result} {
		if err := s.appendTurnAfterTranscriptWrite(turn, func() error {
			_, err := s.recordTranscriptLocked(turn, transcript.DoorDurable, transcript.PlaceInTurn(turnID))
			return err
		}, func() { s.history = append(s.history, turn) }); err != nil {
			t.Fatal(err)
		}
	}
	s.mu.Lock()
	previous := s.execution.turnID
	s.execution.turnID = turnID
	s.mu.Unlock()
	res := s.reg.ExecuteCall(context.WithValue(tripwireCtx(t), ctxToolCallID, callID), s.env, call)
	s.mu.Lock()
	s.execution.turnID = previous
	s.mu.Unlock()
	if res.IsError {
		t.Fatalf("append ask failed: %+v", res)
	}
}

func assertFenceSurvivor(t *testing.T, s *Session, callID string) {
	t.Helper()
	_, state := s.PendingAskSnapshot()
	if s.askPendingCount() != 1 || len(state.Calls) != 1 || state.Calls[0].CallID != callID {
		t.Fatalf("survivors=%+v questionCount=%d", state, s.askPendingCount())
	}
}

func assertAskEvidence(t *testing.T, s *Session, id string, calls []appwire.PendingAskCall, legacy int) schema.Turn {
	t.Helper()
	for _, turn := range s.history {
		if turn.ClientMutationID == id && turn.AskResolution != nil {
			if !reflect.DeepEqual(turn.AskResolution.Calls, calls) || turn.AskResolution.LegacyCount != legacy {
				t.Fatalf("resolving turn=%+v want calls=%+v legacy=%d", turn, calls, legacy)
			}
			return turn
		}
	}
	t.Fatalf("no resolving evidence for %s", id)
	return schema.Turn{}
}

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

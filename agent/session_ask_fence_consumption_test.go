package agent

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/asktest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestAskFenceRefusedAnswerStaysPendingAcrossRestore(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"queue", "steer"} {
		t.Run(mode, func(t *testing.T) {
			s := newDurableAdmissionAskSession(t, SessionConfig{})
			_, pair := seedAskFence(t, s, "current")
			appendFenceAsk(t, s, "second", pair.Calls[0].TurnID)
			queue := appwire.TurnQueueParams{ClientMutationID: "refused", Input: clientMutationInput("answer", nil, nil), ExpectedAskRevision: &pair.Revision, ExpectedAskBootGeneration: pair.BootGeneration}
			steer := appwire.TurnSteerParams{ClientMutationID: queue.ClientMutationID, Input: queue.Input, ExpectedAskRevision: queue.ExpectedAskRevision, ExpectedAskBootGeneration: queue.ExpectedAskBootGeneration}
			reject := func(sess *Session) {
				var err error
				if mode == "queue" {
					_, err = sess.AcceptClientMutationQueue(queue)
				} else {
					_, err = sess.AcceptClientMutationSteer(steer)
				}
				requireAskFenceError(t, err, appwire.ErrorAskFenceMismatch)
			}
			reject(s)
			restored := closeAndRestoreSession(t, s, s.stateDir)
			if _, got := restored.PendingAskSnapshot(); len(got.Calls) != 2 || got.CalllessCount != 0 {
				t.Fatalf("refusal resolved asks=%+v", got)
			}
			reject(restored)
			for _, turn := range restored.history {
				if turn.ClientMutationID == "refused" {
					t.Fatalf("refused answer became durable: %+v", turn)
				}
			}
			if len(restored.clientMutations.Snapshot().PendingExecutions) != 0 {
				t.Fatal("refusal replay created pending execution")
			}
		})
	}
}

func TestAskFenceAllResolvingFailureWritersKeepCapturedEvidence(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"recovered_before_append", "recovered_after_user_crash", "steer_append_failure", "steer_selection_failure"} {
		t.Run(mode, func(t *testing.T) {
			s := newDurableAdmissionAskSession(t, SessionConfig{})
			ctx, pair := seedAskFence(t, s, "current")
			id := "failing-answer"
			if mode == "recovered_before_append" || mode == "recovered_after_user_crash" {
				_, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: id, Input: clientMutationInput("answer", nil, nil), ExpectedAskRevision: &pair.Revision, ExpectedAskBootGeneration: pair.BootGeneration})
				if err != nil {
					t.Fatal(err)
				}
				appendFenceAsk(t, s, "later", pair.Calls[0].TurnID)
				failure := errors.New("injected pre-append failure")
				s.clientMutationPreAppendFailure = func(schema.Turn) error { return failure }
				crash := errors.New("crash after recovered user")
				if mode == "recovered_after_user_crash" {
					s.clientMutationFailureRecoveryFault = func(boundary string) error {
						if boundary == "after_user" {
							return crash
						}
						return nil
					}
				}
				_, ran, err := s.ProcessClientMutationStart(ctx, nil)
				if !ran || !errors.Is(err, failure) || (mode == "recovered_after_user_crash" && !errors.Is(err, crash)) {
					t.Fatalf("ran=%v error=%v", ran, err)
				}
			} else {
				var skills []string
				if mode == "steer_selection_failure" {
					skills = []string{"no-such-skill"}
				}
				_, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: id, Input: clientMutationInput("answer", nil, skills), ExpectedAskRevision: &pair.Revision, ExpectedAskBootGeneration: pair.BootGeneration})
				if err != nil {
					t.Fatal(err)
				}
				appendFenceAsk(t, s, "later", pair.Calls[0].TurnID)
				if mode == "steer_append_failure" {
					refusal := refuseSteerAppends(s, id)
					refusal.refuse.Store(true)
					_, ran, err := s.ProcessPendingUserInput(ctx, nil)
					if err == nil || !ran || refusal.refusals.Load() != 1 {
						t.Fatalf("ran=%v error=%v refusals=%d", ran, err, refusal.refusals.Load())
					}
				} else {
					_, ran, err := s.ProcessPendingUserInput(ctx, nil)
					if err != nil || ran {
						t.Fatalf("ran=%v error=%v", ran, err)
					}
				}
			}
			evidenceID := id
			if mode == "steer_append_failure" {
				// The generic carrier diagnostic has no ClientMutationID.
				evidenceID = ""
			}
			turn := assertAskEvidence(t, s, evidenceID, pair.Calls, 0)
			if mode == "steer_append_failure" || mode == "steer_selection_failure" {
				if turn.Kind != schema.TurnFailure || turn.Error == nil || !turn.Error.SteeringCarrier {
					t.Fatalf("wrong failure writer %+v", turn)
				}
			} else if turn.Kind != schema.TurnUserInput {
				t.Fatalf("wrong recovery writer %+v", turn)
			}
			assertFenceSurvivor(t, s, "later")
			assertFenceSurvivor(t, closeAndRestoreSession(t, s, s.stateDir), "later")
		})
	}
}

func TestAskFenceIncorporatedReplayDoesNotClearLaterAsk(t *testing.T) {
	t.Parallel()
	s := newDurableAdmissionAskSession(t, SessionConfig{})
	_, pair := seedAskFence(t, s, "current")
	_, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "replay-answer", Input: clientMutationInput("answer", nil, nil), ExpectedAskRevision: &pair.Revision, ExpectedAskBootGeneration: pair.BootGeneration})
	if err != nil {
		t.Fatal(err)
	}
	claimed := s.popQueueHead()
	ctx := withQueuedClientMutation(context.Background(), claimed)
	if err := s.acceptUserInput(ctx, claimed.Text, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	appendFenceAsk(t, s, "later", pair.Calls[0].TurnID)
	if err := s.acceptUserInput(ctx, claimed.Text, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	assertFenceSurvivor(t, s, "later")
	assertAskEvidence(t, s, "replay-answer", pair.Calls, 0)
	assertFenceSurvivor(t, closeAndRestoreSession(t, s, s.stateDir), "later")
}

func TestAskFenceScopedAnswerPreservesPostAdmissionAppend(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"queue", "steer_inline", "steer_carrier"} {
		t.Run(mode, func(t *testing.T) {
			s, adapter := newDurableAdmissionAskSessionWithAdapter(t, SessionConfig{})
			ctx, pair := seedAskFence(t, s, "boot-current")
			if mode == "queue" {
				_, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "scoped-answer", Input: clientMutationInput("answer-sentinel", nil, nil), ExpectedAskRevision: &pair.Revision, ExpectedAskBootGeneration: pair.BootGeneration})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				_, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "scoped-answer", Input: clientMutationInput("answer-sentinel", nil, nil), ExpectedAskRevision: &pair.Revision, ExpectedAskBootGeneration: pair.BootGeneration})
				if err != nil {
					t.Fatal(err)
				}
			}
			appendFenceAsk(t, s, "ask-after-admission", pair.Calls[0].TurnID)
			if _, appended := s.PendingAskSnapshot(); len(appended.Calls) != 2 || appended.CalllessCount != 0 {
				t.Fatalf("append scenario missing exact call identity: %+v", appended)
			}
			adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("done-sentinel") })
			if mode == "steer_inline" {
				if !s.injectDrainedSteering() {
					t.Fatal("steer not delivered")
				}
			} else if _, ran, err := s.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
				t.Fatalf("ran=%v error=%v", ran, err)
			}
			assertFenceSurvivor(t, s, "ask-after-admission")
			_, live := s.PendingAskSnapshot()
			liveCalls := live.Calls
			if liveCalls[0].TurnID != pair.Calls[0].TurnID {
				t.Fatalf("surviving ask changed execution identity: %+v", liveCalls)
			}
			restored := closeAndRestoreSession(t, s, s.stateDir)
			assertFenceSurvivor(t, restored, "ask-after-admission")
			_, restoredState := restored.PendingAskSnapshot()
			if !reflect.DeepEqual(restoredState.Calls, liveCalls) {
				t.Fatalf("restore changed surviving composite: live=%+v restored=%+v", liveCalls, restoredState.Calls)
			}
		})
	}
}

// These fixtures represent pre-canonical transcript asks, whose restored
// questions have no complete composite. Production live appends are named.
func TestAskFenceLegacyAndMixedCaptureResolvesOnlyAdmissionPopulation(t *testing.T) {
	t.Parallel()
	for _, mixed := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "mixed"}[mixed], func(t *testing.T) {
			s := newDurableAdmissionAskSession(t, SessionConfig{})
			round := asktest.FenceAskRound(t, "restored-ask", false, "legacy1", "legacy2")
			if mixed {
				named := asktest.FenceAskRound(t, "restored-ask", true, "named")
				for i := range round {
					round[i].Message.Content = append(round[i].Message.Content, named[i].Message.Content...)
				}
			}
			turns := append([]schema.Turn{{Kind: schema.TurnUserInput, TurnID: "restored-ask", Message: llm.User("seed")}}, round...)
			for _, turn := range turns {
				if err := s.appendTurnAfterTranscriptWrite(turn, func() error {
					_, err := s.recordTranscriptLocked(turn, transcript.DoorDurable, transcript.PlaceInTurn("restored-ask"))
					return err
				}, func() { s.history = append(s.history, turn) }); err != nil {
					t.Fatal(err)
				}
			}
			_, pending, found := admission.DeriveRestoredState(s.history, 0, nil)
			if !found {
				t.Fatal("legacy fixture not restored")
			}
			s.mu.Lock()
			s.questions.Replace(pending)
			s.syncIdleBlockedLocked()
			s.mu.Unlock()
			s.SetBootGeneration("current")
			_, pair := s.PendingAskSnapshot()
			named := 0
			if mixed {
				named = 1
			}
			if pair.CalllessCount != 2 || len(pair.Calls) != named {
				t.Fatalf("wrong restored population=%+v", pair)
			}
			if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "legacy-answer", Input: clientMutationInput("answer", nil, nil), ExpectedAskRevision: &pair.Revision, ExpectedAskBootGeneration: pair.BootGeneration}); err != nil {
				t.Fatal(err)
			}
			appendFenceAsk(t, s, "later", "restored-ask")
			claimed := s.popQueueHead()
			if err := s.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, nil, nil, false); err != nil {
				t.Fatal(err)
			}
			assertAskEvidence(t, s, "legacy-answer", pair.Calls, 2)
			assertFenceSurvivor(t, s, "later")
			assertFenceSurvivor(t, closeAndRestoreSession(t, s, s.stateDir), "later")
		})
	}
}

// The backward restore scan must keep asks posted after a durable answer.
func TestAskRestoreKeepsAsksPostedAfterADurableAnswer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(dir))
	appendRound := func(callID string) string {
		call := agenttest.AskUserCall(callID, agenttest.AskUserArgsValid())
		s.appendTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant,
			Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}})
		turnID := s.history[len(s.history)-1].TurnID
		s.appendTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool,
			Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
				Name: "ask_user", ToolCallID: call.ID, Content: "ack", ToolState: asktest.CanonicalAskToolState(t, agenttest.AskUserArgsValid())}}}})
		return turnID
	}

	earlyTurnID := appendRound("ask-call-early")
	answer := schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser,
		Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "answer to the early ask"}}})
	answer.AnswerToTurnIDs = []string{earlyTurnID}
	if err := s.appendTurnAfterTranscriptWrite(answer, func() error { return s.appendClientMutationTranscriptLocked(answer) },
		func() { s.history = append(s.history, answer) },
	); err != nil {
		t.Fatalf("append answer: %v", err)
	}
	appendRound("ask-call-late")

	restored := closeAndRestoreSession(t, s, s.stateDir)
	if !restored.HasPendingAsk() {
		t.Fatal("restore dropped the ask posted after the durable answer — the restore scan is recency-scoped and must keep it")
	}
	_, got := restored.PendingAskSnapshot()
	if got == nil || len(got.Calls) != 1 || got.Calls[0].CallID != "ask-call-late" {
		t.Fatalf("restored pending set = %+v, want exactly the late ask's call", got)
	}
}

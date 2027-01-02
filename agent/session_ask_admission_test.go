package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/envctx"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/asktest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func assertDurableAdmissionAskRestoresAwaiting(t *testing.T, sess *Session) {
	t.Helper()
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live ask pending count = %d, want 1", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("live state = %q, want %q", got, SessionAwaiting)
	}
	meta := sess.Meta()
	dir := sess.stateDir
	sess.Close()
	restored, err := RestoreSessionFromMeta(newAskRestoreClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, dir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	t.Cleanup(restored.Close)
	if got := restored.askPendingCount(); got != 1 {
		t.Fatalf("restored ask pending count = %d, want 1", got)
	}
	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state = %q, want %q", got, SessionAwaiting)
	}
}

func TestAskUser_DurableAdmissionMaxTurnsRefusalMatchesRestore(t *testing.T) {
	t.Parallel()
	sess := newDurableAdmissionAskSession(t, SessionConfig{MaxTurns: 1})
	ctx := seedDurableAdmissionAsk(t, sess)
	_, err := sess.ProcessInput(ctx, "answer the question", nil)
	var exhausted *budgetExhaustionError
	if !errors.As(err, &exhausted) || exhausted.Budget != exhaustedBudgetTurns {
		t.Fatalf("refused resolving input error = %v, want MaxTurns exhaustion", err)
	}
	assertDurableAdmissionAskRestoresAwaiting(t, sess)
}

func TestAskUser_DurableAdmissionEnvironmentPersistFailureMatchesRestore(t *testing.T) {
	t.Parallel()
	var branch atomic.Value
	branch.Store("before")
	sess := newDurableAdmissionAskSession(t, SessionConfig{
		testOnly: testConfig{envProbes: &envctx.Probes{
			Now:       func() time.Time { return time.Date(2026, 8, 6, 14, 0, 0, 0, time.UTC) },
			GitBranch: func(string) string { return branch.Load().(string) },
		}},
	})
	ctx := seedDurableAdmissionAsk(t, sess)
	branch.Store("after")
	failure := errors.New("environment transcript durability failure")
	attachEnvironmentSyncFailure(t, sess, failure, nil)
	if _, err := sess.ProcessInput(ctx, "answer the question", nil); !errors.Is(err, failure) {
		t.Fatalf("environment-refused resolving input error = %v, want %v", err, failure)
	}
	assertDurableAdmissionAskRestoresAwaiting(t, sess)
}

func TestAskUser_DurableAdmissionTranscriptAppendFailureMatchesRestore(t *testing.T) {
	t.Parallel()
	sess := newDurableAdmissionAskSession(t, SessionConfig{})
	ctx := seedDurableAdmissionAsk(t, sess)
	failure := errors.New("user transcript append zero-byte failure")
	fs := attachEnvironmentFailureFS(t, sess)
	fs.mu.Lock()
	fs.writeFailure = failure
	fs.transferBeforeWriteFailure = 0
	fs.mu.Unlock()
	if _, err := sess.ProcessInput(ctx, "answer the question", nil); !errors.Is(err, failure) {
		t.Fatalf("transcript-refused resolving input error = %v, want %v", err, failure)
	}
	assertDurableAdmissionAskRestoresAwaiting(t, sess)
}

func TestAskUser_DurableAdmissionClosedTranscriptMatchesRestore(t *testing.T) {
	t.Parallel()
	sess, adapter := newDurableAdmissionAskSessionWithAdapter(t, SessionConfig{})
	ctx := seedDurableAdmissionAsk(t, sess)
	if err := sess.closeAttachedTranscript(); err != nil {
		t.Fatalf("close attached transcript: %v", err)
	}
	if _, err := sess.ProcessInput(ctx, "answer the question", nil); !errors.Is(err, transcript.ErrWriterClosed) {
		t.Fatalf("closed-transcript admission error = %v, want ErrWriterClosed", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live ask pending count after closed transcript = %d, want 1", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("live state after closed transcript = %q, want %q", got, SessionAwaiting)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("model requests after closed transcript = %d, want initial ask only", got)
	}

	meta := sess.Meta()
	dir := sess.stateDir
	sess.Close()
	restored := restoreAskSession(t, meta, dir)
	if got := restored.askPendingCount(); got != 1 {
		t.Fatalf("restored ask pending count after closed transcript = %d, want 1", got)
	}
	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state after closed transcript = %q, want %q", got, SessionAwaiting)
	}
}

func TestAskUser_DurableAdmissionRetainedRecordIsAdopted(t *testing.T) {
	t.Parallel()
	sess := newDurableAdmissionAskSession(t, SessionConfig{})
	seedDurableAdmissionAsk(t, sess)
	fs := attachEnvironmentFailureFS(t, sess)
	syncFailure := errors.New("retained user transcript sync failure")
	rollbackFailure := errors.New("retained user transcript rollback failure")
	durabilityFailure := errors.New("retained user transcript barrier failure")
	remainingFailures := 2
	fs.mu.Lock()
	fs.failure = syncFailure
	fs.rollbackFailure = rollbackFailure
	fs.onFailure = func() {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		if remainingFailures == 0 {
			fs.failure = nil
			fs.onFailure = nil
			return
		}
		fs.failure = durabilityFailure
		remainingFailures--
	}
	fs.mu.Unlock()

	turn := schema.NewTurn(schema.TurnUserInput, llm.User("retained resolving input"))
	if err := sess.appendUserInputTurnRefusingPoison(turn); err != nil {
		t.Fatalf("retained direct admission error = %v, want the recorded line adopted", err)
	}
	sess.Close()
	kinds := transcriptTurnKinds(t, sess.TranscriptPath())
	userInputs := 0
	for _, kind := range kinds {
		if kind == schema.TurnUserInput {
			userInputs++
		}
	}
	if userInputs != 2 {
		t.Fatalf("durable user-input records = %d, want initial ask plus adopted retained input", userInputs)
	}
}

func prepareDurableAdmissionFailedStart(t *testing.T) (*Session, queuedInput) {
	sess, _, claimed := prepareDurableAdmissionFailedStartWithAdapter(t)
	return sess, claimed
}

func prepareDurableAdmissionFailedStartWithAdapter(t *testing.T) (*Session, *fakeAdapter, queuedInput) {
	t.Helper()
	sess, adapter := newDurableAdmissionAskSessionWithAdapter(t, SessionConfig{})
	seedDurableAdmissionAsk(t, sess)
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "failed-start-ask",
		Input:            []appwire.InputItem{{Type: "text", Text: "answer the question"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	return sess, adapter, claimed
}

func TestAskUser_RecoveredStartAdmissionClearsPendingAskLikeRestore(t *testing.T) {
	t.Parallel()
	sess, claimed := prepareDurableAdmissionFailedStart(t)
	failure := errors.New("deterministic pre-append failure")
	sess.clientMutationPreAppendFailure = func(schema.Turn) error { return failure }

	_, err := sess.ProcessInputKind(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		EntryUserInput,
	)
	if !errors.Is(err, failure) {
		t.Fatalf("recovered start error = %v, want %v", err, failure)
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("live askPendingCount after recovered user record = %d, want 0", got)
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("live state after recovered user record = %q, want %q", got, SessionIdle)
	}

	meta := sess.Meta()
	dir := sess.stateDir
	sess.Close()
	restored := restoreAskSession(t, meta, dir)
	if got := restored.askPendingCount(); got != 0 {
		t.Fatalf("restored askPendingCount after recovered user record = %d, want 0", got)
	}
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state after recovered user record = %q, want %q", got, SessionIdle)
	}
}

func TestAskUser_PartialRecoveredStartAfterUserMatchesRestore(t *testing.T) {
	t.Parallel()
	sess, claimed := prepareDurableAdmissionFailedStart(t)
	failure := errors.New("deterministic pre-append failure")
	crash := errors.New("simulated recovery interruption after user")
	sess.clientMutationPreAppendFailure = func(schema.Turn) error { return failure }
	sess.clientMutationFailureRecoveryFault = func(boundary string) error {
		if boundary == "after_user" {
			return crash
		}
		return nil
	}

	_, err := sess.ProcessInputKind(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		EntryUserInput,
	)
	if !errors.Is(err, failure) || !errors.Is(err, crash) {
		t.Fatalf("partial recovered start error = %v, want failure and crash", err)
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("live askPendingCount after recovered user record with later failure = %d, want 0", got)
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("live state after recovered user record with later failure = %q, want %q", got, SessionIdle)
	}

	meta := sess.Meta()
	dir := sess.stateDir
	sess.Close()
	restored := restoreAskSession(t, meta, dir)
	if got := restored.askPendingCount(); got != 0 {
		t.Fatalf("restored askPendingCount after partial recovery = %d, want 0", got)
	}
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state after partial recovery = %q, want %q", got, SessionIdle)
	}
}

func TestAskUser_RecoveredStartWithoutUserRecordKeepsPendingAsk(t *testing.T) {
	t.Parallel()
	sess, adapter, claimed := prepareDurableAdmissionFailedStartWithAdapter(t)
	failure := errors.New("deterministic pre-append failure")
	recovery := errors.New("simulated recovery interruption before user")
	sess.clientMutationPreAppendFailure = func(schema.Turn) error { return failure }
	sess.clientMutationFailureRecoveryFault = func(boundary string) error {
		if boundary == "before_user" {
			return recovery
		}
		return nil
	}

	_, err := sess.ProcessInputKind(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		EntryUserInput,
	)
	if !errors.Is(err, failure) || !errors.Is(err, recovery) {
		t.Fatalf("unrecorded recovered start error = %v, want failure and recovery", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("ask pending count after unrecorded recovery = %d, want 1", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state after unrecorded recovery = %q, want %q", got, SessionAwaiting)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("model requests after unrecorded recovery = %d, want initial ask only", got)
	}
}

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

func TestAskUser_AnswerLinkDurableAdmission(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"direct", "queued", "restore_after_failed_append"} {
		t.Run(mode, func(t *testing.T) {
			sess, adapter := newDurableAdmissionAskSessionWithAdapter(t, SessionConfig{})
			ctx := seedDurableAdmissionAsk(t, sess)
			adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "answer received") })
			questionID := ""
			for _, turn := range answerLinkRecords(t, sess) {
				if turn.Kind == schema.TurnToolResults {
					questionID = turn.TurnID
				}
			}
			if questionID == "" {
				t.Fatal("missing recorded question execution")
			}
			if mode == "restore_after_failed_append" {
				failure := errors.New("answer append failed before recording")
				fs := attachEnvironmentFailureFS(t, sess)
				fs.mu.Lock()
				fs.writeFailure = failure
				fs.transferBeforeWriteFailure = 0
				fs.mu.Unlock()
				if _, err := sess.ProcessInput(ctx, "failed answer", nil); !errors.Is(err, failure) {
					t.Fatalf("append error=%v", err)
				}
				if !sess.HasPendingAsk() {
					t.Fatal("failed append resolved question")
				}
				for _, turn := range answerLinkRecords(t, sess) {
					if len(answerLinkIDs(t, turn)) != 0 {
						t.Fatal("failed append published answer link")
					}
				}
				meta, dir := sess.Meta(), sess.stateDir
				sess.Close()
				client := llm.NewClient()
				client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "answer received") }))
				restored, err := RestoreSessionFromMeta(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, dir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(restored.Close)
				sess = restored
			}
			var claimed queuedInput
			if mode == "queued" {
				params := appwire.TurnStartParams{ClientMutationID: "answer-link", Input: []appwire.InputItem{{Type: "text", Text: "accepted answer"}}}
				if _, err := sess.AcceptClientMutationStart(params); err != nil {
					t.Fatal(err)
				}
				var ok bool
				var err error
				claimed, ok, err = sess.claimClientMutationStart()
				if err != nil || !ok {
					t.Fatalf("claim=%v err=%v", ok, err)
				}
				ctx = withQueuedClientMutation(ctx, claimed)
				if ids := sess.pendingAskTurnIDs(); !reflect.DeepEqual(ids, []string{questionID}) {
					t.Fatalf("claim changed pending question identity: %v", ids)
				}
			}
			if mode == "queued" {
				if err := sess.acceptUserInput(ctx, "accepted answer", nil, nil, false); err != nil {
					t.Fatal(err)
				}
				// The durable incorporated-record guard must adopt the same answer on
				// recovery, not append a second record or rediscover a cleared question.
				if err := sess.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), "accepted answer", nil, nil, false); err != nil {
					t.Fatal(err)
				}
			} else if _, err := sess.ProcessInput(ctx, "accepted answer", nil); err != nil {
				t.Fatal(err)
			}
			if sess.HasPendingAsk() {
				t.Fatal("accepted answer left question pending")
			}
			answers := 0
			for _, turn := range answerLinkRecords(t, sess) {
				if turn.Kind != schema.TurnUserInput || turn.Message.Text() != "accepted answer" {
					continue
				}
				answers++
				if got := answerLinkIDs(t, turn); !reflect.DeepEqual(got, []string{questionID}) {
					t.Fatalf("answer link=%v want pending execution %s", got, questionID)
				}
			}
			if answers != 1 {
				t.Fatalf("accepted answer records=%d want 1", answers)
			}
		})
	}
}

func TestAskUser_AnswerLinkSuccessiveQuestions(t *testing.T) {
	t.Parallel()
	sess, adapter := newDurableAdmissionAskSessionWithAdapter(t, SessionConfig{})
	ctx := seedDurableAdmissionAsk(t, sess)
	adapter.appendSteps(func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(agenttest.AskUserCall("ask2", agenttest.AskUserArgsValid()))
	})
	adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "finished") })
	adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "unrelated finished") })
	for _, input := range []string{"first answer", "second answer", "unrelated input"} {
		if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
			t.Fatal(err)
		}
	}
	previousQuestion := ""
	answers := 0
	for _, turn := range answerLinkRecords(t, sess) {
		if turn.Kind == schema.TurnToolResults {
			for _, part := range turn.Message.Content {
				if part.ToolResult != nil && part.ToolResult.Name == "ask_user" {
					previousQuestion = turn.TurnID
				}
			}
		}
		if turn.Kind != schema.TurnUserInput {
			continue
		}
		switch turn.Message.Text() {
		case "first answer", "second answer":
			answers++
			if previousQuestion == "" || !reflect.DeepEqual(turn.AnswerToTurnIDs, []string{previousQuestion}) || turn.TurnID == previousQuestion {
				t.Fatalf("answer=%s execution=%s link=%v pending=%s", turn.Message.Text(), turn.TurnID, turn.AnswerToTurnIDs, previousQuestion)
			}
		case "unrelated input":
			if len(turn.AnswerToTurnIDs) != 0 {
				t.Fatalf("unrelated work inherited link: %v", turn.AnswerToTurnIDs)
			}
		}
	}
	if answers != 2 {
		t.Fatalf("linked answers=%d", answers)
	}
}

func TestAskUser_AnswerLinkSteeringAdmission(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"inline", "carrier", "carrier_restore_retry", "human_note"} {
		t.Run(mode, func(t *testing.T) {
			sess, adapter := newDurableAdmissionAskSessionWithAdapter(t, SessionConfig{})
			ctx := seedDurableAdmissionAsk(t, sess)
			questionIDs := sess.pendingAskTurnIDs()
			if len(questionIDs) != 1 {
				t.Fatalf("pending question identities=%v", questionIDs)
			}
			adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "steering received") })
			if mode == "human_note" {
				if _, err := sess.SetHumanNote("steer-link", "a note, not an answer"); err != nil {
					t.Fatal(err)
				}
			} else if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "steer-link", Input: clientMutationInput("accepted steering answer", nil, nil)}); err != nil {
				t.Fatal(err)
			}
			if mode == "carrier_restore_retry" {
				fs := attachEnvironmentFailureFS(t, sess)
				fs.mu.Lock()
				fs.writeFailure = errors.New("steering append failed")
				fs.transferBeforeWriteFailure = 0
				fs.mu.Unlock()
				if _, _, err := sess.ProcessPendingUserInput(ctx, nil); err == nil {
					t.Fatal("carrier append failure was not reported")
				}
				for _, turn := range answerLinkRecords(t, sess) {
					if len(turn.AnswerToTurnIDs) != 0 {
						t.Fatal("failed carrier published answer evidence")
					}
				}
				meta, dir := sess.Meta(), sess.stateDir
				sess.Close()
				client := llm.NewClient()
				client.Register(newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "retry received") }))
				restored, err := RestoreSessionFromMeta(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, dir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(restored.Close)
				sess = restored
			}
			if mode == "inline" || mode == "human_note" {
				if !sess.injectDrainedSteering() {
					t.Fatal("accepted steer was not recorded")
				}
			} else if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
				t.Fatalf("carrier ran=%v error=%v", ran, err)
			}
			count := 0
			for _, turn := range answerLinkRecords(t, sess) {
				if turn.Kind != schema.TurnSteering || turn.ClientMutationID != "steer-link" {
					continue
				}
				count++
				want := questionIDs
				if mode == "human_note" {
					want = nil
				}
				if !reflect.DeepEqual(turn.AnswerToTurnIDs, want) {
					t.Fatalf("saved steering links=%v want=%v", turn.AnswerToTurnIDs, want)
				}
			}
			if count != 1 {
				t.Fatalf("saved steering records=%d want 1", count)
			}
			if mode == "human_note" && !sess.HasPendingAsk() {
				t.Fatal("human note answered pending question")
			}
		})
	}
}

func TestAskUser_AnswerLinkJournalCopyIsolation(t *testing.T) {
	t.Parallel()
	sess := newDurableAdmissionAskSession(t, SessionConfig{})
	seedDurableAdmissionAsk(t, sess)
	want := sess.pendingAskTurnIDs()
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "copy-link", Input: clientMutationInput("answer", nil, nil)}); err != nil {
		t.Fatal(err)
	}
	claim, err := sess.claimSteeringCarrierInput()
	if err != nil || !claim.SteeringCarrier {
		t.Fatalf("claim=%+v err=%v", claim, err)
	}
	snapshot := sess.clientMutations.Snapshot()
	if !reflect.DeepEqual(snapshot.Journal["copy-link"].AnswerToTurnIDs, want) || len(want) == 0 {
		t.Fatalf("claim lost question IDs: %+v", snapshot.Journal["copy-link"])
	}
	snapshot.Journal["copy-link"].AnswerToTurnIDs[0] = "unrelated"
	if got := sess.clientMutations.Snapshot().Journal["copy-link"].AnswerToTurnIDs; !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot mutation changed committed journal: got=%v want=%v", got, want)
	}
}

// Several calls in one execution share a turn link. The wire observation
// must identify each resolved call by the pair on its projected ask row.
func TestAskResolutionProjectsCallLevelEvidence(t *testing.T) {
	t.Parallel()
	s, adapter := newDurableAdmissionAskSessionWithAdapter(t, SessionConfig{})
	ctx, first := seedAskFence(t, s, "current")
	appendFenceAsk(t, s, "ask2", first.Calls[0].TurnID)
	_, pair := s.PendingAskSnapshot()
	if len(pair.Calls) != 2 || pair.Calls[0].CallID != "ask1" || pair.Calls[1].CallID != "ask2" {
		t.Fatalf("pending calls = %+v", pair.Calls)
	}
	if pair.Calls[0].TurnID != pair.Calls[1].TurnID {
		t.Fatalf("calls are not siblings of one execution: %+v", pair.Calls)
	}
	adapter.appendSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("done-sentinel") })
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "both-answer", Input: clientMutationInput("Postgres", nil, nil),
		ExpectedAskRevision: &pair.Revision, ExpectedAskBootGeneration: pair.BootGeneration,
	}); err != nil {
		t.Fatal(err)
	}
	if _, ran, err := s.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
		t.Fatalf("ran=%v error=%v", ran, err)
	}
	turn := assertAskEvidence(t, s, "both-answer", pair.Calls, 0)
	if !reflect.DeepEqual(turn.AnswerToTurnIDs, []string{pair.Calls[0].TurnID}) {
		t.Fatalf("answer link = %v, want the single execution turn", turn.AnswerToTurnIDs)
	}

	items, _ := apptranscript.ProjectEntryParts(turn.TurnID, 0, turn, nil, nil, nil)
	if len(items) != 1 {
		t.Fatalf("answer projected %d items", len(items))
	}
	raw, err := json.Marshal(items[0])
	if err != nil {
		t.Fatal(err)
	}
	var projected struct {
		Observation map[string]json.RawMessage `json:"observation"`
	}
	if err := json.Unmarshal(raw, &projected); err != nil {
		t.Fatal(err)
	}
	encoded, ok := projected.Observation["resolvedAskCalls"]
	if !ok {
		t.Fatalf("answer observation carries no call-level resolution: %s", raw)
	}
	var got []appwire.PendingAskCall
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, pair.Calls) {
		t.Fatalf("resolvedAskCalls = %+v, want the admitted calls in order %+v", got, pair.Calls)
	}

	// Matching just the call ID would accept a row from the wrong turn.
	projectedAskCalls := map[appwire.PendingAskCall]bool{}
	for _, entry := range answerLinkRecords(t, s) {
		if entry.Kind != schema.TurnAssistant {
			continue
		}
		askItems, _ := apptranscript.ProjectEntryParts(entry.TurnID, 0, entry, nil, nil, nil)
		for _, item := range askItems {
			if item.ToolName == "ask_user" {
				projectedAskCalls[appwire.PendingAskCall{TurnID: item.TurnID, CallID: item.CallID}] = true
			}
		}
	}
	for _, call := range got {
		if !projectedAskCalls[call] {
			t.Fatalf("resolved call %+v matches no projected ask row (rows=%v)", call, projectedAskCalls)
		}
	}
}

func TestAskFenceInlineEvidenceRetainsCallsButExcludesActiveExecutionLink(t *testing.T) {
	t.Parallel()
	s := newDurableAdmissionAskSession(t, SessionConfig{})
	s.beginExecution("inline-self")
	s.mu.Lock()
	execution := s.execution.turnID
	s.mu.Unlock()
	appendFenceAsk(t, s, "same-execution-ask", execution)
	s.SetBootGeneration("current")
	_, pair := s.PendingAskSnapshot()
	_, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "inline-answer", Input: clientMutationInput("answer", nil, nil), ExpectedAskRevision: &pair.Revision, ExpectedAskBootGeneration: pair.BootGeneration})
	if err != nil {
		t.Fatal(err)
	}
	appendFenceAsk(t, s, "same-execution-later", execution)
	if !s.injectDrainedSteering() {
		t.Fatal("no inline delivery")
	}
	turn := assertAskEvidence(t, s, "inline-answer", pair.Calls, 0)
	if len(turn.AnswerToTurnIDs) != 0 {
		t.Fatalf("active execution self-link=%v", turn.AnswerToTurnIDs)
	}
	items, _ := apptranscript.ProjectEntryParts(execution, 0, turn, nil, nil, nil)
	if len(items) != 1 || items[0].Observation != nil {
		t.Fatalf("empty answer links manufactured an observation edge: %+v", items)
	}
	s.completeExecution(schema.TurnCompleted)
	assertFenceSurvivor(t, s, "same-execution-later")
	assertFenceSurvivor(t, closeAndRestoreSession(t, s, s.stateDir), "same-execution-later")
}

func newDurableAdmissionAskSessionWithAdapter(t *testing.T, cfg SessionConfig) (*Session, *fakeAdapter) {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
	})
	c.Register(adapter)
	cfg.StateDir = dir
	cfg.testOnly = sharingHostProbe(cfg.testOnly)
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess, adapter
}

func newDurableAdmissionAskSession(t *testing.T, cfg SessionConfig) *Session {
	sess, _ := newDurableAdmissionAskSessionWithAdapter(t, cfg)
	return sess
}

func seedDurableAdmissionAsk(t *testing.T, sess *Session) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("initial ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("initial ask pending count = %d, want 1", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("initial state = %q, want %q", got, SessionAwaiting)
	}
	return ctx
}

func answerLinkRecords(t *testing.T, sess *Session) []schema.Turn {
	t.Helper()
	data, err := os.ReadFile(sess.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	var turns []schema.Turn
	for line := range bytes.SplitSeq(data, []byte("\n")) {
		var kind struct {
			Kind string `json:"kind"`
		}
		if len(line) == 0 {
			continue
		}
		if err := json.Unmarshal(line, &kind); err != nil {
			t.Fatal(err)
		}
		if kind.Kind != "entry" {
			continue
		}
		entry, err := transcript.DecodeEntry(line)
		if err != nil {
			t.Fatal(err)
		}
		turns = append(turns, entry.Turn)
	}
	return turns
}

func answerLinkIDs(t *testing.T, turn schema.Turn) []string {
	t.Helper()
	raw, err := json.Marshal(turn)
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		AnswerToTurnIDs []string `json:"answer_to_turn_ids"`
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	return record.AnswerToTurnIDs
}

// TestAskAnswerStartAdmittedWhileAskTurnUnwinds covers the window where the
// ask boundary is published while the turn that posted the question still
// holds the durable active-turn slot. The answer must be admitted, and a second
// reply to the same question refused until the first one ran.
func TestAskAnswerStartAdmittedWhileAskTurnUnwinds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
	}))
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{StateDir: dir}))
	t.Cleanup(sess.Close)

	start, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "ask-turn",
		Input:            []appwire.InputItem{{Type: "text", Text: "ask me"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart(ask-turn): %v", err)
	}

	var (
		boundaryOnce sync.Once
		answer       appwire.TurnStartResponse
		answerErr    error
		secondErr    error
	)
	activeAtBoundary := ""
	sess.cfg.testOnly.afterCommunicateBoundary = func(s *Session) {
		boundaryOnce.Do(func() {
			activeAtBoundary = s.clientMutations.Snapshot().ActiveTurnID
			answer, answerErr = s.AcceptClientMutationStart(appwire.TurnStartParams{
				ClientMutationID: "answer-turn",
				Input:            []appwire.InputItem{{Type: "text", Text: "Postgres"}},
			})
			_, secondErr = s.AcceptClientMutationStart(appwire.TurnStartParams{
				ClientMutationID: "second-answer-turn",
				Input:            []appwire.InputItem{{Type: "text", Text: "[answers]\n1. [Database] → \"SQLite\""}},
			})
		})
	}
	if _, ran, err := sess.ProcessClientMutationStart(tripwireCtx(t), nil); err != nil || !ran {
		t.Fatalf("ProcessClientMutationStart(ask-turn): ran=%v err=%v", ran, err)
	}
	if activeAtBoundary != start.Turn.ID {
		t.Fatalf("ActiveTurnID at the ask boundary = %q, want the parked turn %q", activeAtBoundary, start.Turn.ID)
	}
	if answerErr != nil {
		t.Fatalf("turn/start answering the pending ask at the awaiting boundary = %v, want accepted", answerErr)
	}
	if !isClientMutationConflict(secondErr) {
		t.Fatalf("second concurrent answer = %v, want a conflict", secondErr)
	}
	if answer.Turn.ID == "" || answer.Turn.ID == start.Turn.ID {
		t.Fatalf("answer turn = %+v, want a new turn distinct from %q", answer.Turn, start.Turn.ID)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID after the ask turn settled = %q, want empty before the answer is claimed", got)
	}
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "late-second-answer-turn",
		Input:            []appwire.InputItem{{Type: "text", Text: "[answers]\n1. [Database] → \"SQLite\""}},
	}); !isClientMutationConflict(err) {
		t.Fatalf("second answer after the ask turn cleared the slot = %v, want a conflict", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim accepted answer: ok=%v err=%v", ok, err)
	}
	if claimed.ClientMutationID != "answer-turn" || claimed.StableTurnID != answer.Turn.ID {
		t.Fatalf("claim = %#v, want the accepted answer %q", claimed, answer.Turn.ID)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != answer.Turn.ID {
		t.Fatalf("ActiveTurnID after the answer claim = %q, want the answer turn %q", got, answer.Turn.ID)
	}
}

// A goal-continuation turn is named by mintRunningTurnID with no
// PendingExecutions row. Its answer must still be admitted at the awaiting
// boundary while the minted turn holds the durable active slot.
func TestAskAnswerStartAdmittedDuringMintedContinuationUnwind(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	f := newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(ask)
	})
	dir := t.TempDir()
	sess := newSession(t, withAdapter(f), withDir(dir), withConfig(SessionConfig{StateDir: dir}))
	sess.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {})
	sess.getOrCreateGoalStore().Set("keep going", time.Now())

	var (
		boundaryOnce sync.Once
		mintedID     string
		answer       appwire.TurnStartResponse
		answerErr    error
	)
	var activeAtBoundary string
	sess.cfg.testOnly.afterCommunicateBoundary = func(s *Session) {
		boundaryOnce.Do(func() {
			activeAtBoundary = s.clientMutations.Snapshot().ActiveTurnID
			answer, answerErr = s.AcceptClientMutationStart(appwire.TurnStartParams{
				ClientMutationID: "continuation-answer",
				Input:            []appwire.InputItem{{Type: "text", Text: "yes"}},
			})
			mintedID = s.clientMutations.Snapshot().ActiveTurnID
		})
	}
	if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind(EntryContinuation): %v", err)
	}
	if activeAtBoundary == "" {
		t.Fatal("minted continuation turn has no active slot before the answer")
	}
	if mintedID != activeAtBoundary {
		t.Fatalf("ActiveTurnID after accepting the answer = %q, want the minted turn %q kept until settlement", mintedID, activeAtBoundary)
	}
	if answerErr != nil {
		t.Fatalf("turn/start answering a minted continuation ask = %v, want accepted", answerErr)
	}
	if answer.Turn.ID == "" {
		t.Fatal("answer turn id is empty")
	}
	if answer.Turn.ID == activeAtBoundary {
		t.Fatalf("answer turn id = %q, want a new turn distinct from the minted turn", answer.Turn.ID)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID after the continuation settled = %q, want empty before the answer is claimed", got)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim accepted answer: ok=%v err=%v", ok, err)
	}
	if claimed.ClientMutationID != "continuation-answer" || claimed.StableTurnID != answer.Turn.ID {
		t.Fatalf("claim = %#v, want the accepted answer %q", claimed, answer.Turn.ID)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != answer.Turn.ID {
		t.Fatalf("ActiveTurnID after the answer claim = %q, want the answer turn %q", got, answer.Turn.ID)
	}
}

// The old ask stays pending until the admitted answer turn records its input.
// A follow-up arriving in that window waits, and must not steal the answer
// turn's slot.
func TestAskAnswerStartKeepsItsSlotFromAFollowUpWhileItClearsTheOldAsk(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{StateDir: dir}))
	answer, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "answer-turn",
		Input:            []appwire.InputItem{{Type: "text", Text: "Postgres"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart(answer-turn): %v", err)
	}
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending := snapshot.PendingExecutions["answer-turn"]
		pending.ExecutionState = "claimed"
		snapshot.PendingExecutions["answer-turn"] = pending
		return nil
	}); err != nil {
		t.Fatalf("mark answer turn claimed: %v", err)
	}
	sess.beginExecution(answer.Turn.ID)
	sess.mu.Lock()
	sess.questions.Replace([]admission.AskQuestion{{TurnID: "turn_old", CallID: "ask-old", Question: "Old question?"}})
	sess.syncIdleBlockedLocked()
	sess.mu.Unlock()

	_, err = sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "follow-up",
		Input:            []appwire.InputItem{{Type: "text", Text: "follow up"}},
	})
	if err != nil {
		t.Fatalf("follow-up during the answer turn's ask-clear window: %v", err)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != answer.Turn.ID {
		t.Fatalf("ActiveTurnID = %q, want the answer turn %q unchanged", got, answer.Turn.ID)
	}
}

// TestAwaitAnswerStartAdmittedWhileAwaitingTurnUnwinds covers the
// communicate(next="send_and_await_answer") pause, which carries no ask_user
// question. Its free-form reply must be admitted while the paused turn still
// holds the active slot. Nothing marks a second message as a reply too, so it
// waits behind the first.
func TestAwaitAnswerStartAdmittedWhileAwaitingTurnUnwinds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	adapter := newFakeAdapter("openai", awaitAnswerCall("await"))
	sess := newSession(t, withAdapter(adapter), withDir(dir), withConfig(SessionConfig{StateDir: dir}))
	t.Cleanup(sess.Close)
	installCommunicateStopHook(sess, func() string { return `{}` })

	start, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "await-turn",
		Input:            []appwire.InputItem{{Type: "text", Text: "ask and wait"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart(await-turn): %v", err)
	}

	var (
		boundaryOnce sync.Once
		answer       appwire.TurnStartResponse
		answerErr    error
		secondErr    error
	)
	var activeAtBoundary string
	sess.cfg.testOnly.afterCommunicateBoundary = func(s *Session) {
		boundaryOnce.Do(func() {
			awaiting, turnID := s.AwaitingAnswerState()
			if !awaiting || turnID == "" {
				t.Errorf("AwaitingAnswerState() = (%v, %q), want awaiting with a turn id", awaiting, turnID)
			}
			activeAtBoundary = s.clientMutations.Snapshot().ActiveTurnID
			if activeAtBoundary != start.Turn.ID {
				t.Errorf("ActiveTurnID at the awaited boundary = %q, want the paused turn %q", activeAtBoundary, start.Turn.ID)
			}
			answer, answerErr = s.AcceptClientMutationStart(appwire.TurnStartParams{
				ClientMutationID: "await-answer",
				Input:            []appwire.InputItem{{Type: "text", Text: "Postgres"}},
			})
			_, secondErr = s.AcceptClientMutationStart(appwire.TurnStartParams{
				ClientMutationID: "second-await-answer",
				Input:            []appwire.InputItem{{Type: "text", Text: "SQLite"}},
			})
		})
	}
	if _, ran, err := sess.ProcessClientMutationStart(tripwireCtx(t), nil); err != nil || !ran {
		t.Fatalf("ProcessClientMutationStart(await-turn): ran=%v err=%v", ran, err)
	}
	if answerErr != nil {
		t.Fatalf("turn/start answering the awaited reply at its boundary = %v, want accepted", answerErr)
	}
	if secondErr != nil {
		t.Fatalf("a message behind the awaited answer: %v", secondErr)
	}
	if answer.Turn.ID == "" || answer.Turn.ID == start.Turn.ID {
		t.Fatalf("answer turn = %+v, want a new turn distinct from %q", answer.Turn, start.Turn.ID)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID after the awaited turn settled = %q, want empty before the answer is claimed", got)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim accepted answer: ok=%v err=%v", ok, err)
	}
	if claimed.ClientMutationID != "await-answer" || claimed.StableTurnID != answer.Turn.ID {
		t.Fatalf("claim = %#v, want the accepted answer %q", claimed, answer.Turn.ID)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != answer.Turn.ID {
		t.Fatalf("ActiveTurnID after the answer claim = %q, want the answer turn %q", got, answer.Turn.ID)
	}
}

// A restored question without a recorded turn id cannot prove it belongs to
// the running answer turn, so a follow-up must not take over that turn's slot.
func TestAskAnswerStartKeepsItsSlotFromAFollowUpWithCalllessRestoredAsk(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{StateDir: dir}))
	t.Cleanup(sess.Close)
	answer, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "answer-turn",
		Input:            []appwire.InputItem{{Type: "text", Text: "Postgres"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart(answer-turn): %v", err)
	}
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending := snapshot.PendingExecutions["answer-turn"]
		pending.ExecutionState = "claimed"
		snapshot.PendingExecutions["answer-turn"] = pending
		return nil
	}); err != nil {
		t.Fatalf("mark answer turn claimed: %v", err)
	}
	sess.beginExecution(answer.Turn.ID)
	sess.mu.Lock()
	sess.questions.Replace([]admission.AskQuestion{{CallID: "legacy-ask", Question: "Old question?"}})
	sess.syncIdleBlockedLocked()
	sess.mu.Unlock()

	_, err = sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "follow-up",
		Input:            []appwire.InputItem{{Type: "text", Text: "follow up"}},
	})
	if err != nil {
		t.Fatalf("follow-up with a callless restored ask: %v", err)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != answer.Turn.ID {
		t.Fatalf("ActiveTurnID = %q, want the answer turn %q unchanged", got, answer.Turn.ID)
	}
}

// A queued turn parked on a question keeps its durable slot until it settles;
// the accepted answer takes the slot only when the normal claim path names it.
func TestAskAnswerStartKeepsQueuedTurnSlotUntilSettled(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{StateDir: dir}))
	t.Cleanup(sess.Close)
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "queued-turn",
		Input:            []appwire.InputItem{{Type: "text", Text: "ask me from the queue"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	queued := sess.popQueueHead()
	if queued.ClientMutationID != "queued-turn" || queued.StableTurnID == "" {
		t.Fatalf("popQueueHead = %#v, want the queued turn", queued)
	}
	sess.beginExecution(queued.StableTurnID)
	sess.mu.Lock()
	sess.questions.Replace([]admission.AskQuestion{{TurnID: queued.StableTurnID, CallID: "queue-ask", Question: "Continue?"}})
	sess.syncIdleBlockedLocked()
	sess.mu.Unlock()

	answer, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "queued-answer",
		Input:            []appwire.InputItem{{Type: "text", Text: "yes"}},
	})
	if err != nil {
		t.Fatalf("answer the queued turn's question: %v", err)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != queued.StableTurnID {
		t.Fatalf("ActiveTurnID = %q, want the queued turn %q until it settles", got, queued.StableTurnID)
	}
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "second-queued-answer",
		Input:            []appwire.InputItem{{Type: "text", Text: "[answers]\n1. [Continue] → \"no\""}},
	}); !isClientMutationConflict(err) {
		t.Fatalf("second answer during the queued turn unwind = %v, want a conflict", err)
	}
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending := snapshot.PendingExecutions["queued-turn"]
		pending.ExecutionState = "incorporated"
		snapshot.PendingExecutions["queued-turn"] = pending
		return nil
	}); err != nil {
		t.Fatalf("mark queued turn incorporated: %v", err)
	}
	if _, err := sess.completeClientMutationTurnWithState("queued-turn", "completed"); err != nil {
		t.Fatalf("settle queued turn: %v", err)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID after queued turn settles = %q, want empty before the answer is claimed", got)
	}
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "late-second-queued-answer",
		Input:            []appwire.InputItem{{Type: "text", Text: "[answers]\n1. [Continue] → \"no\""}},
	}); !isClientMutationConflict(err) {
		t.Fatalf("second answer after the queued turn cleared the slot = %v, want a conflict", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim accepted answer after queued turn settles: ok=%v err=%v", ok, err)
	}
	if claimed.ClientMutationID != "queued-answer" || claimed.StableTurnID != answer.Turn.ID {
		t.Fatalf("claimed = %#v, want the accepted answer %q", claimed, answer.Turn.ID)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != answer.Turn.ID {
		t.Fatalf("ActiveTurnID after answer claim = %q, want the answer turn %q", got, answer.Turn.ID)
	}
}

// A crash between accepting an answer beside a queued turn and that turn's
// settlement must resume the incorporated queued turn first, so its row is not
// stranded behind the answer's claim.
func TestAskAnswerStartRestoresQueuedTurnBeforeAcceptedAnswer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "queued-turn",
		Input:            []appwire.InputItem{{Type: "text", Text: "ask me from the queue"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	queued := sess.popQueueHead()
	if err := sess.acceptUserInput(
		withQueuedClientMutation(context.Background(), queued),
		queued.Text,
		nil,
		nil,
		false,
	); err != nil {
		t.Fatalf("acceptUserInput: %v", err)
	}
	sess.beginExecution(queued.StableTurnID)
	sess.mu.Lock()
	sess.questions.Replace([]admission.AskQuestion{{TurnID: queued.StableTurnID, CallID: "queue-ask", Question: "Continue?"}})
	sess.syncIdleBlockedLocked()
	sess.mu.Unlock()
	answer, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "queued-answer",
		Input:            []appwire.InputItem{{Type: "text", Text: "yes"}},
	})
	if err != nil {
		t.Fatalf("answer the queued turn's question: %v", err)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != queued.StableTurnID {
		t.Fatalf("ActiveTurnID = %q, want the queued turn %q before restore", got, queued.StableTurnID)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	resumed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim after restore: ok=%v err=%v", ok, err)
	}
	if resumed.ClientMutationID != "queued-turn" || resumed.StableTurnID != queued.StableTurnID {
		t.Fatalf("first claim after restore = %#v, want the incorporated queued turn", resumed)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != queued.StableTurnID {
		t.Fatalf("ActiveTurnID after recovery claim = %q, want the queued turn %q", got, queued.StableTurnID)
	}
	if _, err := restored.completeClientMutationTurnWithState("queued-turn", "completed"); err != nil {
		t.Fatalf("settle recovered queued turn: %v", err)
	}
	next, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim accepted answer after queued turn settles: ok=%v err=%v", ok, err)
	}
	if next.ClientMutationID != "queued-answer" || next.StableTurnID != answer.Turn.ID {
		t.Fatalf("claim after settlement = %#v, want the accepted answer %q", next, answer.Turn.ID)
	}
}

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
	_, err = admission.CaptureAskFence(&appwire.PendingQuestion{Count: 1}, pair, &pair.Revision, pair.BootGeneration)
	requireAskFenceError(t, err, appwire.ErrorAskFenceMismatch)
	armLiveAskExecution(s)
	appendAsk(s, "legacy-test")
	s.mu.Lock()
	s.questions.Replace(append(s.questions.Questions(), admission.AskQuestion{Question: "legacy"}, admission.AskQuestion{Question: "partial-id", TurnID: "only-one-id"}))
	s.mu.Unlock()
	question, state := s.PendingAskSnapshot()
	capture, err := admission.CaptureAskFence(question, state, &state.Revision, state.BootGeneration)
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
	capture, err := admission.CaptureAskFence(excerpt, state, &state.Revision, state.BootGeneration)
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

// failedReplySession is an ask session whose provider permanently refuses the
// model calls refuse selects (numbered from 0) and whose notification wakes are
// queued for the test to serve, the way the serve loop's input channel does.
type failedReplySession struct {
	*Session
	client *llm.Client
	wakes  atomic.Int32
	calls  atomic.Int32
}

func newFailedReplySession(t *testing.T, refuse func(call int) error) *failedReplySession {
	t.Helper()
	steps := []func(llm.Request) llm.Response{func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
	}}
	for range 2 {
		steps = append(steps, func(llm.Request) llm.Response { return agenttest.FinalResponse("noted") })
	}
	adapter := newFakeAdapter("openai", steps...)
	client := llm.NewClient()
	client.Register(adapter)
	f := &failedReplySession{client: client}
	client.Use(llm.MiddlewareFunc{
		Stream: func(ctx context.Context, req llm.Request, next llm.StreamFunc) (llm.Stream, error) {
			if err := refuse(int(f.calls.Add(1)) - 1); err != nil {
				return nil, err
			}
			return next(ctx, req)
		},
	})
	dir := t.TempDir()
	// The clock stands still, so no backoff timer adds a wake of its own.
	f.Session = newSession(t, withClient(client), withDir(dir), withClock(agenttest.NewFakeClock()), withConfig(SessionConfig{StateDir: dir}))
	f.SetNotifyFunc(func() { f.wakes.Add(1) })
	driveAsk(t, f.Session)
	return f
}

// restart leaves f to the next daemon, as a process killed now does.
func (f *failedReplySession) restart(t *testing.T) {
	t.Helper()
	dir, id := filepath.Join(t.TempDir(), "killed"), f.ID()
	copyCrashImage(t, f.stateDir, dir)
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	f.Session, err = RestoreSessionFromMetaWithConfig(f.client, withTestSessionNamer(f.client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{StateDir: dir, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Close)
	f.SetNotifyFunc(func() { f.wakes.Add(1) })
}

// finishJob ends a background job and serves the wake it sends.
func (f *failedReplySession) finishJob(t *testing.T, jobID string) {
	t.Helper()
	enqueueCompletedJobNotification(t, f.Session, jobID)
	f.notify()
	f.serveWake(t)
}

// serveWake runs the notification input one queued wake starts.
func (f *failedReplySession) serveWake(t *testing.T) error {
	t.Helper()
	if f.wakes.Load() == 0 {
		t.Fatal("no notification wake is queued")
	}
	f.wakes.Store(0)
	_, err := f.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification)
	return err
}

func refusedByProvider() error {
	return llm.ErrorFromHTTPStatus("openai", 400, "refused", nil, nil)
}

// A completion whose wake the open question refused reaches the model once
// after the reply's turn fails.
func TestFailedReplyResendsNotificationWakeRefusedByAsk(t *testing.T) {
	t.Parallel()
	for _, jobs := range [][]string{{"job_a"}, {"job_a", "job_b"}} {
		t.Run(fmt.Sprintf("%d jobs", len(jobs)), func(t *testing.T) {
			t.Parallel()
			f := newFailedReplySession(t, func(call int) error {
				if call == 1 {
					return refusedByProvider()
				}
				return nil
			})
			for _, id := range jobs {
				f.finishJob(t, id)
			}
			if got := f.calls.Load(); got != 1 {
				t.Fatalf("model calls while the question is open = %d, want 1", got)
			}
			if _, err := f.ProcessInput(tripwireCtx(t), "Postgres", nil); err == nil {
				t.Fatal("the reply's turn did not fail (test setup broken)")
			}
			if err := f.serveWake(t); err != nil {
				t.Fatalf("notification turn: %v", err)
			}
			if got := f.calls.Load(); got != 3 {
				t.Errorf("model calls = %d, want 3", got)
			}
			for _, id := range jobs {
				if n := countHistoryNeedle(f.Session, fmt.Sprintf(`job_id=%q`, id)); n != 1 {
					t.Errorf("%s appears in the transcript %d times, want 1", id, n)
				}
				if n := notificationDeliveredCount(t, f.jobManager, id); n != 1 {
					t.Errorf("%s recorded delivered %d times, want 1", id, n)
				}
			}
			if f.wakes.Load() != 0 || f.peekNotifications() != 0 {
				t.Errorf("after delivery: wakes = %d, owed = %d, want none", f.wakes.Load(), f.peekNotifications())
			}
		})
	}
}

// A provider that refuses every request is asked once for the notices, and a
// later failed turn asks no more.
func TestFailedNotificationTurnSendsNoFurtherWake(t *testing.T) {
	t.Parallel()
	f := newFailedReplySession(t, func(call int) error {
		if call >= 1 {
			return refusedByProvider()
		}
		return nil
	})
	f.finishJob(t, "job_a")
	if _, err := f.ProcessInput(tripwireCtx(t), "Postgres", nil); err == nil {
		t.Fatal("the reply's turn did not fail (test setup broken)")
	}
	if err := f.serveWake(t); err == nil {
		t.Fatal("the notification turn did not fail (test setup broken)")
	}
	if got := f.wakes.Load(); got != 0 {
		t.Fatalf("wakes after the failed notification turn = %d, want 0", got)
	}
	if _, err := f.ProcessInput(tripwireCtx(t), "again", nil); err == nil {
		t.Fatal("the later turn did not fail (test setup broken)")
	}
	if got := f.wakes.Load(); got != 0 {
		t.Fatalf("wakes after a later failed turn = %d, want 0", got)
	}
}

// A delegate's report whose wake the open question refused is held in the
// transcript, not in the notification queue; the failed reply resends its wake
// too.
func TestFailedReplyResendsDelegateAttentionWakeRefusedByAsk(t *testing.T) {
	t.Parallel()
	f := newFailedReplySession(t, func(call int) error {
		if call == 1 {
			return refusedByProvider()
		}
		return nil
	})
	armOneRootAttention(t, f.Session, "dlg_a", "delegate:dlg_a/delivery/1")
	if err := f.serveWake(t); err != nil {
		t.Fatalf("refused wake: %v", err)
	}
	if _, err := f.ProcessInput(tripwireCtx(t), "Postgres", nil); err == nil {
		t.Fatal("the reply's turn did not fail (test setup broken)")
	}
	if err := f.serveWake(t); err != nil {
		t.Fatalf("notification turn: %v", err)
	}
	if f.hasPendingRootDelegateAttention() {
		t.Error("the delegate's report is still pending")
	}
	if got := f.calls.Load(); got != 3 {
		t.Errorf("model calls = %d, want 3", got)
	}
}

// A reply whose turn is cancelled starts nothing: the notice stays owed to the
// next input.
func TestCancelledReplySendsNoNotificationWake(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(tripwireCtx(t))
	defer cancel()
	f := newFailedReplySession(t, func(call int) error {
		if call == 1 {
			cancel()
			return context.Canceled
		}
		return nil
	})
	f.finishJob(t, "job_a")
	if _, err := f.ProcessInput(ctx, "Postgres", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("reply error = %v, want a cancellation", err)
	}
	if got := f.wakes.Load(); got != 0 {
		t.Fatalf("wakes after a cancelled turn = %d, want 0", got)
	}
	if got := f.peekNotifications(); got != 1 {
		t.Fatalf("owed notifications = %d, want 1", got)
	}
}

// A reply that a hook kept from the model holds back the notice whose wake the
// question refused, because the model would read that reply in the notice's turn.
// The session rests, and the notice goes out with the next input, or behind it
// when that one fails. A reply the model did read holds nothing back.
func TestReplyAHookStoppedResendsTheRefusedWakeOnlyIfTheModelReadIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		hook            plugin.HookEvent
		held, nextFails bool
	}{
		{name: "kept from the model", hook: plugin.HookUserPromptSubmit, held: true},
		{name: "kept from the model, and the next input fails", hook: plugin.HookUserPromptSubmit, held: true, nextFails: true},
		{name: "stopped behind the model's answer", hook: plugin.HookStop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFailedReplySession(t, func(call int) error {
				if call == 1 && tc.nextFails {
					return refusedByProvider()
				}
				return nil
			})
			f.finishJob(t, "job_a")
			f.hookRunner = stoppingHook(tc.hook)
			if _, err := f.ProcessInput(tripwireCtx(t), "Postgres", nil); err != nil {
				t.Fatalf("the stopped reply: %v", err)
			}
			f.hookRunner = nil
			if tc.held {
				if calls, wakes := f.calls.Load(), f.wakes.Load(); calls != 1 || wakes != 0 {
					t.Fatalf("behind the stopped reply: %d model calls and %d wakes, want 1 and none", calls, wakes)
				}
				if state := f.WireState(); state != string(SessionIdle) {
					t.Errorf("state = %q while nothing moves the session, want it at rest", state)
				}
				if _, err := f.ProcessInput(tripwireCtx(t), "go on", nil); (err != nil) != tc.nextFails {
					t.Fatalf("the next input ended with %v", err)
				}
			}
			if !tc.held || tc.nextFails {
				if err := f.serveWake(t); err != nil {
					t.Fatalf("notification turn: %v", err)
				}
			}
			if n := notificationDeliveredCount(t, f.jobManager, "job_a"); n != 1 {
				t.Errorf("the notice was delivered %d times, want once", n)
			}
			if f.wakes.Load() != 0 || f.peekNotifications() != 0 {
				t.Errorf("after delivery: wakes = %d, owed = %d, want none", f.wakes.Load(), f.peekNotifications())
			}
		})
	}
}

// stoppingHook runs a hook that ends the input at event.
func stoppingHook(event plugin.HookEvent) *hooks.Runner {
	runner := hooks.NewRunner(nil, "")
	runner.Add(event, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `printf '%s' '{"continue":false,"stopReason":"enough"}'`,
	})
	return runner
}

// A prompt that a hook kept from the model is not read because a job ends behind
// it: the job's notice waits for the person's next input, also over a restart.
func TestAJobThatEndsBehindAStoppedPromptWaitsForTheNextInput(t *testing.T) {
	t.Parallel()
	for name, restart := range map[string]bool{"in the same daemon": false, "after a restart": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFailedReplySession(t, func(int) error { return nil })
			f.hookRunner = stoppingHook(plugin.HookUserPromptSubmit)
			if _, err := f.ProcessInput(tripwireCtx(t), "Postgres", nil); err != nil {
				t.Fatalf("the stopped prompt: %v", err)
			}
			f.hookRunner = nil
			if restart {
				f.restart(t)
			}
			f.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {})
			f.finishJob(t, "job_a")
			if calls, wakes := f.calls.Load(), f.wakes.Load(); calls != 1 || wakes != 0 {
				t.Fatalf("behind the stopped prompt: %d model calls and %d wakes, want 1 and none", calls, wakes)
			}
			if state := f.WireState(); state != string(SessionIdle) {
				t.Errorf("state = %q while nothing moves the session, want it at rest", state)
			}
			if _, err := f.ProcessInput(tripwireCtx(t), "go on", nil); err != nil {
				t.Fatalf("the next input: %v", err)
			}
			if f.wakes.Load() != 0 {
				if err := f.serveWake(t); err != nil {
					t.Fatalf("notification turn: %v", err)
				}
			}
			if n := notificationDeliveredCount(t, f.jobManager, "job_a"); n != 1 {
				t.Errorf("the notice was delivered %d times, want once", n)
			}
			if f.wakes.Load() != 0 || f.peekNotifications() != 0 {
				t.Errorf("after delivery: wakes = %d, owed = %d, want none", f.wakes.Load(), f.peekNotifications())
			}
		})
	}
}

// A job ended behind a stopped prompt, and the turn of the next input fails before
// it tells the notice. The session wakes once for it, also when the daemon was
// started again meanwhile.
func TestANoticeBehindAStoppedPromptGoesOutWhenTheNextInputFails(t *testing.T) {
	t.Parallel()
	for name, restart := range map[string]bool{"in the same daemon": false, "after a restart": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFailedReplySession(t, func(call int) error {
				if call == 1 {
					return refusedByProvider()
				}
				return nil
			})
			f.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {})
			f.hookRunner = stoppingHook(plugin.HookUserPromptSubmit)
			if _, err := f.ProcessInput(tripwireCtx(t), "Postgres", nil); err != nil {
				t.Fatalf("the stopped prompt: %v", err)
			}
			f.hookRunner = nil
			f.finishJob(t, "job_a")
			if restart {
				f.restart(t)
				f.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {})
			}
			if calls, wakes := f.calls.Load(), f.wakes.Load(); calls != 1 || wakes != 0 {
				t.Fatalf("behind the stopped prompt: %d model calls and %d wakes, want 1 and none", calls, wakes)
			}
			if _, err := f.ProcessInput(tripwireCtx(t), "go on", nil); err == nil {
				t.Fatal("setup: the turn of the next input did not fail")
			}
			if wakes := f.wakes.Load(); wakes != 1 {
				t.Fatalf("the session woke %d times behind the failed turn, want once", wakes)
			}
			if err := f.serveWake(t); err != nil {
				t.Fatalf("notification turn: %v", err)
			}
			if n := notificationDeliveredCount(t, f.jobManager, "job_a"); n != 1 {
				t.Errorf("the notice was delivered %d times, want once", n)
			}
			if f.wakes.Load() != 0 || f.peekNotifications() != 0 {
				t.Errorf("after delivery: wakes = %d, owed = %d, want none", f.wakes.Load(), f.peekNotifications())
			}
		})
	}
}

// TestAskUser_SteeringCarrierClaimAnswersAskFailsClosedForUnknownProvenance
// covers RoboRev #1905 round 1's Low:
// steeringCarrierClaimAnswersAsk read a MISSING client-mutation journal
// record the same as a present-but-kindless one and answered true either
// way, so a carrier claim whose journal entry was lost (or not yet visible)
// would fail open and wrongly clear a still-unanswered ask. A carrier
// identity's journal record must exist by construction (SetHumanNote/
// AcceptClientMutationSteer write it before the entry is ever queued), so an
// unknown id here is exactly the case with no evidence the steer answers
// anything -- it must fail closed.
func TestAskUser_SteeringCarrierClaimAnswersAskFailsClosedForUnknownProvenance(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{StateDir: dir}))
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	identity := queuedClientMutationIdentity{ClientMutationID: "never-written", SteeringCarrier: true}
	if got := sess.steeringCarrierClaimAnswersAsk(identity); got {
		t.Fatal("steeringCarrierClaimAnswersAsk = true for a carrier identity with no journal record, want false (fail closed)")
	}
}

// TestAskUser_AcceptSteeringCarrierInputTagsSteeringCarrierOnAppendFailureForAnAnsweringSteer
// covers RoboRev #1905 round 1's Medium (session_ask_test.go:1464 in the
// panel's numbering): neither TurnFailure tagging shape had a behavioral
// test exercising the real drain path. This one drives an ANSWERING steer's
// carrier through the real ProcessPendingUserInput/processOneInput entry
// point (so the entry clear itself runs, exactly as
// TestAskUser_HumanNoteDuringPendingAskDoesNotResolveIt drives the human-note
// sibling) with its transcript append forced to fail
// (acceptSteeringCarrierInput's carrierSteerUndelivered case), and asserts
// the persisted TurnFailure carries SteeringCarrier=true alongside the live
// askPendingCount the entry clear already resolved.
func TestAskUser_AcceptSteeringCarrierInputTagsSteeringCarrierOnAppendFailureForAnAnsweringSteer(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, _ := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-carrier pending count = %d, want 1 (test setup broken)", got)
	}

	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "carrier-tag-1",
		Input:            clientMutationInput("please hold", nil, nil),
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	refusal := refuseSteerAppends(sess, "carrier-tag-1")
	refusal.refuse.Store(true)
	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); err == nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v, want the injected append failure", ran, err)
	}
	if got := refusal.refusals.Load(); got != 1 {
		t.Fatalf("steer append attempts = %d, want 1", got)
	}

	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("live pending count after an answering carrier's failed append = %d, want 0 (the entry clear already resolved it)", got)
	}
	last := sess.history[len(sess.history)-1]
	if last.Kind != schema.TurnFailure || last.Error == nil || !last.Error.SteeringCarrier {
		t.Fatalf("last turn = %+v, want a TurnFailure tagged SteeringCarrier", last)
	}
}

// TestProcessPendingUserInputReportsRanFalseWhenACarrierDrainsTwoFailedSteers
// pins the reachable shape of RoboRev #3437's concern: ProcessPendingUserInput
// claims one steering carrier, and that carrier's own drain retires EVERY
// queued bad-skill steer (both shown below), so the drain ladder has no second
// carrier left to claim and the claimed carrier's stand-down is reported once
// as ran=false.
func TestProcessPendingUserInputReportsRanFalseWhenACarrierDrainsTwoFailedSteers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{StateDir: dir}))

	ctx := tripwireCtx(t)
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	for _, id := range []string{"carrier-two-1", "carrier-two-2"} {
		if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
			ClientMutationID: id,
			Input:            clientMutationInput("please hold", nil, []string{"no-such-skill"}),
		}); err != nil {
			t.Fatalf("AcceptClientMutationSteer(%s): %v", id, err)
		}
	}
	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); ran || err != nil {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v, want ran=false err=nil", ran, err)
	}
	failures := 0
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnFailure {
			failures++
		}
	}
	if failures != 2 {
		t.Fatalf("TurnFailure turns = %d, want 2 (one claimed carrier drained both failed steers)", failures)
	}
}

// TestSteeringCarrierStoodDownRemembersEveryTurn pins RoboRev #3437's fix: the
// stand-down marker is a set keyed by turn id, so a later carrier's stand-down
// cannot erase an earlier one. A single slot would drop turn_a and make
// ProcessPendingUserInput report ran=true for a carrier that never started.
func TestSteeringCarrierStoodDownRemembersEveryTurn(t *testing.T) {
	t.Parallel()
	s := &Session{}
	s.markSteeringCarrierStoodDown("turn_a")
	s.markSteeringCarrierStoodDown("turn_b")
	if !s.steeringCarrierStoodDown("turn_a") {
		t.Fatal("a later stand-down erased turn_a: ProcessPendingUserInput would report ran=true for a carrier that never ran")
	}
	if !s.steeringCarrierStoodDown("turn_b") {
		t.Fatal("turn_b's stand-down is not remembered")
	}
	if s.steeringCarrierStoodDown("turn_c") {
		t.Fatal("turn_c never stood down but reads as stood down")
	}
	s.resetSteeringCarrierStoodDown()
	if s.steeringCarrierStoodDown("turn_a") || s.steeringCarrierStoodDown("turn_b") {
		t.Fatal("resetSteeringCarrierStoodDown left a marker behind")
	}
}

// TestAskUser_RecordFailedSteeringSelectionTagsSteeringCarrierForAnAnsweringSteer
// is the append-failure test's selection-failure sibling: an ANSWERING
// steer's carrier claim whose own skill selection fails to prepare
// (recordFailedSteeringSelection) must also persist SteeringCarrier=true.
// Driven through the real ProcessPendingUserInput entry point, like the
// append-failure test above, so the entry clear itself runs.
func TestAskUser_RecordFailedSteeringSelectionTagsSteeringCarrierForAnAnsweringSteer(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, _ := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-carrier pending count = %d, want 1 (test setup broken)", got)
	}

	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "carrier-skill-tag-1",
		Input:            clientMutationInput("please hold", nil, []string{"no-such-skill"}),
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	// errSteeringCarrierStoodDown is swallowed by processOneInput's own
	// dispatch -- a graceful stand-down, not a visible failure -- but the
	// carrier ran no model turn, so ProcessPendingUserInput must report
	// ran=false (issue #185 item 3).
	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); ran || err != nil {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v, want ran=false err=nil", ran, err)
	}

	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("live pending count after an answering carrier's failed skill selection = %d, want 0 (the entry clear already resolved it)", got)
	}
	last := sess.history[len(sess.history)-1]
	if last.Kind != schema.TurnFailure || last.Error == nil || !last.Error.SteeringCarrier {
		t.Fatalf("last turn = %+v, want a TurnFailure tagged SteeringCarrier", last)
	}
}

// TestAskUser_AcceptSteeringCarrierInputDoesNotTagSteeringCarrierOnAppendFailureForAHumanNote
// is the append-failure test's human-note sibling: a human-note carrier's
// entry clear is skipped (steeringCarrierClaimAnswersAsk), so its own
// append failure must persist SteeringCarrier=false and leave the live
// pending ask untouched.
func TestAskUser_AcceptSteeringCarrierInputDoesNotTagSteeringCarrierOnAppendFailureForAHumanNote(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, _ := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-carrier pending count = %d, want 1 (test setup broken)", got)
	}

	if _, err := sess.SetHumanNote("note-tag-1", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	turnID, ok := sess.claimSteeringCarrierTurn()
	if !ok {
		t.Fatalf("claimSteeringCarrierTurn refused a queued note")
	}
	refusal := refuseSteerAppends(sess, "note-tag-1")
	refusal.refuse.Store(true)
	if err := sess.acceptSteeringCarrierInput(ctx, queuedClientMutationIdentity{ClientMutationID: "note-tag-1", StableTurnID: turnID, SteeringCarrier: true}); err == nil {
		t.Fatal("acceptSteeringCarrierInput succeeded, want the injected append failure")
	}

	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live pending count after a human-note carrier's failed append = %d, want 1 (a note update never answers the ask)", got)
	}
	last := sess.history[len(sess.history)-1]
	if last.Kind != schema.TurnFailure || last.Error == nil || last.Error.SteeringCarrier {
		t.Fatalf("last turn = %+v, want a TurnFailure NOT tagged SteeringCarrier", last)
	}
}

// TestAskUser_RecordFailedSteeringSelectionDoesNotTagSteeringCarrierForAHumanNoteClaim
// is the selection-failure test's human-note sibling: SetHumanNote's own RPC
// never attaches a skill selection (addPendingSteering posts only a text
// InputItem), so this drives recordFailedSteeringSelection directly with a
// synthetic human-note-kinded message over a REAL journal record (SetHumanNote
// is still the one path that stamps SteeringKindHumanNote) to exercise the
// shared predicate itself, matching TestAskUser_RecordFailedSteeringSelectionDoesNotTagAHumanNoteClaim's
// setup but asserting the persisted tag and live count directly instead of
// through a restore.
func TestAskUser_RecordFailedSteeringSelectionDoesNotTagSteeringCarrierForAHumanNoteClaim(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, _ := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	driveAsk(t, sess)

	if _, err := sess.SetHumanNote("note-skill-tag-1", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	sess.setSteeringCarrierClaimDrain("note-skill-tag-1")
	msg := steeringMessage{
		ClientMutationID: "note-skill-tag-1",
		Kind:             events.SteeringKindHumanNote,
		Text:             "human updated their whiteboard: watch the ingest path",
	}
	if !sess.recordFailedSteeringSelection(msg, errors.New(`skill "no-such-skill" not found`)) {
		t.Fatal("recordFailedSteeringSelection reported the record itself failed to append")
	}
	sess.setSteeringCarrierClaimDrain("")

	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live pending count after the tagged failure = %d, want 1 (unaffected either way; the tag governs restore)", got)
	}
	last := sess.history[len(sess.history)-1]
	if last.Kind != schema.TurnFailure || last.Error == nil || last.Error.SteeringCarrier {
		t.Fatalf("last turn = %+v, want a TurnFailure NOT tagged SteeringCarrier", last)
	}
}

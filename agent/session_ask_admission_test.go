package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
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
	"primeradiant.com/evener/agent/internal/mutationstore"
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

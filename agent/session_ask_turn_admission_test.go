package agent

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// TestAskAnswerStartAdmittedWhileAskTurnUnwinds covers the window where the
// ask boundary is published while the turn that posted the question still
// holds the durable active-turn slot. The answer must be admitted instead of
// losing to a "turn is already active" conflict.
func TestAskAnswerStartAdmittedWhileAskTurnUnwinds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(askUserCall("ask1", askUserArgsValid()))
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

	var answer appwire.TurnStartResponse
	var answerErr error
	var secondErr error
	sess.cfg.testOnly.afterCommunicateBoundary = func(s *Session) {
		s.cfg.testOnly.afterCommunicateBoundary = nil
		answer, answerErr = s.AcceptClientMutationStart(appwire.TurnStartParams{
			ClientMutationID: "answer-turn",
			Input:            []appwire.InputItem{{Type: "text", Text: "Postgres"}},
		})
		_, secondErr = s.AcceptClientMutationStart(appwire.TurnStartParams{
			ClientMutationID: "second-answer-turn",
			Input:            []appwire.InputItem{{Type: "text", Text: "SQLite"}},
		})
	}
	if _, ran, err := sess.ProcessClientMutationStart(tripwireCtx(t), nil); err != nil || !ran {
		t.Fatalf("ProcessClientMutationStart(ask-turn): ran=%v err=%v", ran, err)
	}
	if answerErr != nil {
		t.Fatalf("turn/start answering the pending ask at the awaiting boundary = %v, want accepted", answerErr)
	}
	if !isClientMutationConflict(secondErr) {
		t.Fatalf("second concurrent answer = %v, want Conflict(\"turn is already active\")", secondErr)
	}
	if answer.Turn.ID == "" || answer.Turn.ID == start.Turn.ID {
		t.Fatalf("answer turn = %+v, want a new turn distinct from %q", answer.Turn, start.Turn.ID)
	}
	snapshot := sess.clientMutations.snapshot()
	if got := snapshot.ActiveTurnID; got != answer.Turn.ID {
		t.Fatalf("ActiveTurnID after the ask turn unwound = %q, want the answer turn %q", got, answer.Turn.ID)
	}
}

// A goal-continuation turn is named by mintRunningTurnID with no
// PendingExecutions row. Its answer must still be admitted at the awaiting
// boundary while the minted turn holds the durable active slot.
func TestAskAnswerStartAdmittedDuringMintedContinuationUnwind(t *testing.T) {
	t.Parallel()
	ask := askUserCall("ask1", askUserArgsValid())
	f := newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(ask)
	})
	dir := t.TempDir()
	sess := newSession(t, withAdapter(f), withDir(dir), withConfig(SessionConfig{StateDir: dir}))
	sess.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {})
	sess.getOrCreateGoalStore().Set("keep going", time.Now())

	var mintedID string
	var answer appwire.TurnStartResponse
	var answerErr error
	sess.cfg.testOnly.afterCommunicateBoundary = func(s *Session) {
		s.cfg.testOnly.afterCommunicateBoundary = nil
		mintedID = s.clientMutations.snapshot().ActiveTurnID
		answer, answerErr = s.AcceptClientMutationStart(appwire.TurnStartParams{
			ClientMutationID: "continuation-answer",
			Input:            []appwire.InputItem{{Type: "text", Text: "yes"}},
		})
	}
	if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind(EntryContinuation): %v", err)
	}
	if mintedID == "" {
		t.Fatal("minted continuation turn has no active slot before the answer")
	}
	if answerErr != nil {
		t.Fatalf("turn/start answering a minted continuation ask = %v, want accepted", answerErr)
	}
	if answer.Turn.ID == "" {
		t.Fatal("answer turn id is empty")
	}
	if answer.Turn.ID == mintedID {
		t.Fatalf("answer turn id = %q, want a new turn distinct from the minted turn", answer.Turn.ID)
	}
	if got := sess.clientMutations.snapshot().ActiveTurnID; got != answer.Turn.ID {
		t.Fatalf("ActiveTurnID = %q, want the answer turn %q", got, answer.Turn.ID)
	}
}

// A legacy recovered turn runs under a fresh execution id while the durable
// active slot keeps its recorded turn_<n> id. Its ask answer must still take
// over the slot.
func TestAskAnswerStartAdmittedForLegacyRecoveredTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{StateDir: dir}))
	const legacyID = "turn_7"
	sess.beginExecution(legacyID)
	sess.mu.Lock()
	executionID := sess.execution.turnID
	if executionID == legacyID {
		t.Fatalf("legacy execution id = %q, want a fresh id distinct from %q", executionID, legacyID)
	}
	sess.setAskPendingLocked([]askQuestion{{TurnID: executionID, CallID: "ask1", Question: "Continue?"}})
	sess.mu.Unlock()
	if err := sess.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
		snapshot.ActiveTurnID = legacyID
		snapshot.PendingExecutions["legacy-start"] = appwire.PendingMutation{
			ClientMutationID: "legacy-start",
			TurnID:           legacyID,
			ExecutionState:   "claimed",
		}
		return nil
	}); err != nil {
		t.Fatalf("seed legacy active turn: %v", err)
	}

	answer, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "legacy-answer",
		Input:            []appwire.InputItem{{Type: "text", Text: "yes"}},
	})
	if err != nil {
		t.Fatalf("turn/start answering the legacy recovered ask = %v, want accepted", err)
	}
	if got := sess.clientMutations.snapshot().ActiveTurnID; got != answer.Turn.ID {
		t.Fatalf("ActiveTurnID = %q, want the answer turn %q", got, answer.Turn.ID)
	}
}

// The old ask stays pending until the admitted answer turn records its input.
// A follow-up arriving in that window must conflict rather than steal the
// answer turn's slot.
func TestAskAnswerStartRejectsFollowUpWhileAnswerTurnClearsOldAsk(t *testing.T) {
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
	if err := sess.clientMutations.mutate(func(snapshot *clientMutationSnapshot) error {
		pending := snapshot.PendingExecutions["answer-turn"]
		pending.ExecutionState = "claimed"
		snapshot.PendingExecutions["answer-turn"] = pending
		return nil
	}); err != nil {
		t.Fatalf("mark answer turn claimed: %v", err)
	}
	sess.beginExecution(answer.Turn.ID)
	sess.mu.Lock()
	sess.setAskPendingLocked([]askQuestion{{TurnID: "turn_old", CallID: "ask-old", Question: "Old question?"}})
	sess.mu.Unlock()

	_, err = sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "follow-up",
		Input:            []appwire.InputItem{{Type: "text", Text: "follow up"}},
	})
	if !isClientMutationConflict(err) {
		t.Fatalf("follow-up during the answer turn's ask-clear window = %v, want Conflict(\"turn is already active\")", err)
	}
	if got := sess.clientMutations.snapshot().ActiveTurnID; got != answer.Turn.ID {
		t.Fatalf("ActiveTurnID = %q, want the answer turn %q unchanged", got, answer.Turn.ID)
	}
}

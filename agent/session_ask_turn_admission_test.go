package agent

import (
	"context"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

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

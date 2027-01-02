package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/sessiontest"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// restoreExecutionSession restores s's session from its state directory into
// a new session, as a restarted daemon would.
func restoreExecutionSession(t *testing.T, stateDir, id string) *Session {
	t.Helper()
	return restoreExecutionSessionWith(t, stateDir, id, &agenttest.ExecutionAdapter{})
}

func restoreExecutionSessionWith(t *testing.T, stateDir, id string, adapter *agenttest.ExecutionAdapter) *Session {
	t.Helper()
	return restoreExecutionSessionOn(t, stateDir, id, adapter, nil)
}

// restoreExecutionSessionOn is restoreExecutionSessionWith for a restore that
// attached may give another disk before it records anything.
func restoreExecutionSessionOn(t *testing.T, stateDir, id string, adapter llm.ProviderAdapter, attached func(*Session)) *Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(stateDir, id)
	if err != nil {
		t.Fatal(err)
	}
	client := llm.NewClient()
	client.Register(adapter)
	restored, err := RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		StateDir:       stateDir,
		LLMRetryPolicy: &llm.RetryPolicy{MaxRetries: 2},
		LLMSleep:       func(context.Context, time.Duration) error { return nil },
		testOnly:       testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true, restoredTranscriptAttached: attached},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	return restored
}

func completionsOf(turns []schema.Turn, turnID string) []schema.TurnCompletionStatus {
	var out []schema.TurnCompletionStatus
	for _, turn := range turns {
		if turn.Kind == schema.TurnCompletion && turn.TurnID == turnID {
			out = append(out, turn.Completion.Status)
		}
	}
	return out
}

// crashFailedStart drives a live client-mutation start through admission and
// its failed pre-append turn, then crashes at recoveryPoint so the start and
// its open execution are left for restore recovery. It returns the session
// and the accepted turn's id.
func crashFailedStart(t *testing.T, dir, clientMutationID, inputText, recoveryPoint string) (*Session, string) {
	t.Helper()
	sess := newQueuePersistTestSession(t, dir)
	started, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: clientMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: inputText}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	failure := errors.New("deterministic pre-append failure")
	crash := errors.New("simulated crash")
	sess.clientMutationPreAppendFailure = func(schema.Turn) error { return failure }
	sess.clientMutationFailureRecoveryFault = func(point string) error {
		if point == recoveryPoint {
			return crash
		}
		return nil
	}
	if err := sess.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, false); !errors.Is(err, crash) {
		t.Fatalf("acceptUserInput = %v, want the simulated crash", err)
	}
	return sess, started.Turn.ID
}

// A crash leaves an execution with entries and no completion. Resume records
// it interrupted, once: a second restore finds it complete.
func TestResumeClosesAnExecutionACrashLeftOpen(t *testing.T) {
	s, _ := newExecutionSession(t)
	if _, err := s.ProcessInput(context.Background(), "first", nil); err != nil {
		t.Fatal(err)
	}
	stateDir, id, path := s.stateDir, s.ID(), s.TranscriptPath()
	s.Close()
	w, _, err := transcript.OpenWriterForSession(path, id)
	if err != nil {
		t.Fatal(err)
	}
	w.BeginExecution("t_crashed", false)
	if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("lost to a crash")), transcript.RecordOptions{Door: transcript.DoorDurable, Place: transcript.PlaceSession}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	restored := restoreExecutionSession(t, stateDir, id)
	turns := transcriptTurnsOf(t, restored)
	if got := completionsOf(turns, "t_crashed"); len(got) != 1 || got[0] != schema.TurnInterrupted {
		t.Fatalf("crashed turn completions = %v, want one interrupted", got)
	}
	restored.Close()
	again := restoreExecutionSession(t, stateDir, id)
	turnsAfterSecondRestore := transcriptTurnsOf(t, again)
	if got := completionsOf(turnsAfterSecondRestore, "t_crashed"); len(got) != 1 {
		t.Fatalf("a second restore wrote more completions: %v", got)
	}
	for _, turn := range turnsAfterSecondRestore {
		if turn.Kind == schema.TurnCompletion && turn.TurnID != "t_crashed" && len(completionsOf(turnsAfterSecondRestore, turn.TurnID)) != 1 {
			t.Fatalf("turn %q gained a completion on restore", turn.TurnID)
		}
	}
}

// A turn recovery runs again under its old ID reopens it: the new span starts
// with a reopen marker and never restamps the turn's TurnKind.
func TestAnExecutionRunAgainUnderItsIDReopens(t *testing.T) {
	s, _ := newExecutionSession(t)
	s.mu.Lock()
	s.recordedExecutions = map[string]bool{"turn_m7": true}
	s.mu.Unlock()
	s.beginExecution("turn_m7")
	s.attentionMu.Lock()
	_, err := s.recordTranscriptLocked(schema.NewTurn(schema.TurnUserInput, llm.User("again")), transcript.DoorDurable, transcript.PlaceSession)
	s.attentionMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	s.completeExecution(schema.TurnCompleted)
	turns := transcriptTurnsOf(t, s)
	span := turns[len(turns)-3:]
	if span[0].Kind != schema.TurnReopen || span[0].TurnID != "turn_m7" {
		t.Fatalf("span opens with %s in %q, want the reopen marker", span[0].Kind, span[0].TurnID)
	}
	for _, turn := range span {
		if turn.TurnID != "turn_m7" || turn.TurnKind != "" {
			t.Fatalf("reopened span entry %s = (%q, %q)", turn.Kind, turn.TurnID, turn.TurnKind)
		}
	}
	if span[2].Kind != schema.TurnCompletion {
		t.Fatalf("span ends with %s", span[2].Kind)
	}
}

// Resume leaves open the turns pending client work will run again, and
// closes every other open execution, in a stable order.
func TestResumeLeavesOpenTheTurnsPendingWorkWillRunAgain(t *testing.T) {
	executions := map[string]bool{"turn_m1": true, "t_b": true, "t_a": true, "turn_m2": false}
	closed := closeCrashedExecutionTargets(executions, map[string]bool{"turn_m1": true})
	if len(closed) != 2 || closed[0] != "t_a" || closed[1] != "t_b" {
		t.Fatalf("resume would close %v, want [t_a t_b]", closed)
	}
}

// A crash can land after a failed client start's entries are recorded and
// before its execution's completion is (the own-branch record's own snapshot
// commit is what the crash cuts off; the record itself gates the completion
// now, so the process dies with no completion in the file, exactly as it
// really would). Recovery at restore then has nothing to append, but the
// execution it owns is still open: it completes it, failed, rather than
// leaving it for a later restart to call interrupted.
func TestRecoveredFailedStartCompletesItsOpenExecution(t *testing.T) {
	dir := t.TempDir()
	sess, turnID := crashFailedStart(t, dir, "start-crashed-before-completion", "fails, then the process dies", "after_failure")
	id := sess.ID()
	sess.Close()
	if last := transcriptTurnsOf(t, sess); last[len(last)-1].Kind != schema.TurnFailure || last[len(last)-1].TurnID != turnID {
		t.Fatalf("setup: the transcript ends with %s in %q, want its own uncompleted FAILURE entry", last[len(last)-1].Kind, last[len(last)-1].TurnID)
	}

	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{})
	defer restored.Close()
	if got := completionsOf(transcriptTurnsOf(t, restored), turnID); len(got) != 1 || got[0] != schema.TurnFailed {
		t.Fatalf("completions of the recovered turn = %v, want one failed", got)
	}
}

// Restore leaves an open execution to the pending work that owns it. When
// recovery then retires that work without running it (an accepted Stop
// finalizes the turn interrupted), the execution is closed interrupted.
func TestRestoreClosesAnOpenExecutionItsPendingWorkAbandoned(t *testing.T) {
	s, _ := newExecutionSession(t)
	s.mu.Lock()
	s.openPendingExecutions = map[string]bool{"turn_m9": true}
	s.mu.Unlock()
	if !s.closeAbandonedExecutions(func(err error) { t.Error(err) }) {
		t.Fatal("nothing was recorded")
	}
	if got := completionsOf(transcriptTurnsOf(t, s), "turn_m9"); len(got) != 1 || got[0] != schema.TurnInterrupted {
		t.Fatalf("completions = %v, want one interrupted", got)
	}
	if s.closeAbandonedExecutions(func(err error) { t.Error(err) }) {
		t.Fatal("a second pass closed the turn again")
	}
}

// recoverClientMutationFailures must not lose the open-pending marker when
// the failure it tries to record for an already-recorded (not "own")
// execution fails to record: takeOpenPendingExecution consumes the marker
// before the record runs, and a record failure here leaves nothing else that
// will ever complete the turn -- closeAbandonedExecutions can only close what
// is still in openPendingExecutions.
func TestRecoverClientMutationFailuresKeepsTheMarkerWhenTheRecordFails(t *testing.T) {
	dir := t.TempDir()
	sess, turnID := crashFailedStart(t, dir, "start-marker-loss", "fails, then the process dies", "after_failure")
	sess.clientMutationFailureRecoveryFault = nil

	// A restart's closeCrashedExecutions would find the turn open (both
	// entries recorded, no completion) and pending client work, and mark it
	// exactly this way.
	sess.mu.Lock()
	sess.openPendingExecutions = map[string]bool{turnID: true}
	sess.mu.Unlock()

	// The next attempt to record the failure (recoverClientMutationFailures,
	// as restore runs it) fails at the store's own commit. Both items are
	// already recorded, so "own" is false, and wasOpen && err == nil is the
	// only outcome that ever completes the turn.
	sess.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return errors.New("store commit failure") }
	if err := sess.recoverClientMutationFailures(false); err == nil {
		t.Fatal("recovery reported success despite the store commit failing")
	}
	sess.clientMutations.Faults.BeforeEffectSnapshotRename = nil

	sess.mu.Lock()
	stillOpen := sess.openPendingExecutions[turnID]
	sess.mu.Unlock()
	if !stillOpen {
		t.Fatal("the open-pending marker was consumed although the failure was never recorded; closeAbandonedExecutions can never close this turn now")
	}
}

// recoverClientMutationFailures's wasOpen branch must not lose the
// open-pending marker when recordClientMutationFailure itself succeeds but
// the completion entry it then writes fails: the marker is the only thing
// that ever lets this turn close, and taking it before the completion
// actually lands leaves nothing to retry -- a later restart would then close
// the turn interrupted instead of failed.
func TestRecoverClientMutationFailuresKeepsTheMarkerWhenTheCompletionWriteFails(t *testing.T) {
	dir := t.TempDir()
	sess, turnID := crashFailedStart(t, dir, "start-marker-loss-completion", "fails, then the process dies", "after_failure")
	sess.clientMutationFailureRecoveryFault = nil

	// A restart's closeCrashedExecutions would find the turn open (both
	// entries recorded, no completion) and pending client work, and mark it
	// exactly this way.
	sess.mu.Lock()
	sess.openPendingExecutions = map[string]bool{turnID: true}
	sess.mu.Unlock()

	// A real restart reopens the transcript through a brand-new process, so
	// its writer starts with no running execution recorded on it (nothing has
	// called BeginExecution on that fresh handle yet). This process's writer
	// still carries the crashed "own" pass's BeginExecution(turn_m1) on its
	// shared append tail (append_tail.go pins the tail by the file's real
	// identity across writer handles), so it has to be closed and reopened
	// -- releasing that tail -- to reach the same idle state a restart would.
	if err := sess.attachedTranscript().Close(); err != nil {
		t.Fatal(err)
	}
	// This time the client-mutation store commit succeeds -- both entries are
	// already recorded, so recordClientMutationFailure has nothing left to do
	// and returns nil, reaching the wasOpen && err == nil case -- but the
	// completion entry's own write fails.
	refuseEntries(t, sess, schema.TurnCompletion)
	if err := sess.recoverClientMutationFailures(false); err == nil {
		t.Fatal("recovery reported success despite the completion write failing")
	}

	sess.mu.Lock()
	stillOpen := sess.openPendingExecutions[turnID]
	sess.mu.Unlock()
	if !stillOpen {
		t.Fatal("the open-pending marker was consumed although the completion was never recorded; closeAbandonedExecutions can never close this turn now")
	}
}

// recoverClientMutationFailures's wasOpen branch must chase durability for a
// RETAINED (recorded-but-unsynced) recovered completion the same way
// completeExecution does, not just adopt it and never retry: without that,
// a served session's recovered-turn completion could stay undurable forever
// with nothing ever failing it closed.
func TestRecoverClientMutationFailuresRetriesADurabilityDebtOnTheRecoveredCompletion(t *testing.T) {
	dir := t.TempDir()
	sess, turnID := crashFailedStart(t, dir, "start-retained-completion", "fails, then the process dies", "after_failure")
	sess.clientMutationFailureRecoveryFault = nil

	sess.mu.Lock()
	sess.openPendingExecutions = map[string]bool{turnID: true}
	sess.mu.Unlock()

	// Fresh idle tail, as a real restart would have (see the comment on the
	// sibling test above).
	if err := sess.attachedTranscript().Close(); err != nil {
		t.Fatal(err)
	}
	clk := agenttest.NewFakeClock()
	sess.clock = clk
	served := serveFailClosedSession(sess)
	// The completion's own fsync and rollback fail (retained), and the
	// barrier never succeeds either: durability can never be established.
	attachRetainedBarrierWrite(t, sess, schema.TurnCompletion, durabilityRetryAttempts+1)
	baseline := clk.BlockedCount()
	if err := sess.recoverClientMutationFailures(false); err != nil {
		t.Fatalf("recoverClientMutationFailures = %v, want nil: a retained record is adopted, not an error", err)
	}
	driveDurabilityRetries(clk, baseline, durabilityRetryAttempts)
	sess.sendersWG.Wait() // the retry goroutine fails closed (or not) before this returns
	if refusal := sess.failedClosedRefusal(); refusal == nil {
		t.Fatal("the recovered turn's undurable completion never failed the served session closed")
	}
	served.settle(t, sess)
}

// A crash can land after a failed client start's USER_INPUT entry is recorded
// and before its TURN_FAILURE entry is: recordClientMutationFailure's error
// gates the own branch's completion, so the process dies with the file ending
// at the USER_INPUT entry, no completion, exactly as it really would.
// Recovery at restart then owns the execution itself (own == true:
// items.Failure is still false) and completes it failed -- but
// closeCrashedExecutions already left the crash-left-open marker behind for
// it (open, and pending client work at that point). The "own" branch must
// consume that marker too, or closeAbandonedExecutions, which runs right
// after, adds a second, contradictory completion to a turn recovery already
// completed failed.
func TestRecoveredFailedStartAfterUserEntryGetsExactlyOneCompletion(t *testing.T) {
	dir := t.TempDir()
	sess, turnID := crashFailedStart(t, dir, "start-crashed-before-failure-entry", "fails before its failure entry, then the process dies", "before_failure")
	id := sess.ID()
	sess.Close()
	if last := transcriptTurnsOf(t, sess); last[len(last)-1].Kind != schema.TurnUserInput || last[len(last)-1].TurnID != turnID {
		t.Fatalf("setup: the transcript ends with %s in %q, want its own uncompleted USER_INPUT entry", last[len(last)-1].Kind, last[len(last)-1].TurnID)
	}

	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{})
	defer restored.Close()
	if got := completionsOf(transcriptTurnsOf(t, restored), turnID); len(got) != 1 || got[0] != schema.TurnFailed {
		t.Fatalf("completions of the recovered turn = %v, want exactly one failed", got)
	}
}

// The "own" branch of recoverClientMutationFailures must not complete the
// execution when recordClientMutationFailure itself fails before it records
// the FAILURE entry: a first recovery attempt that dies between the USER_INPUT
// entry and the FAILURE entry must leave the execution open, so a second
// recovery attempt -- the next restore, reading the same still-pending
// journal state -- is the only one that ever records a completion. Gating
// completeExecution on the recording actually having succeeded is what makes
// that true; completing unconditionally records a completion the first attempt
// never earned, and the second attempt then adds a second, contradictory one.
func TestRecoverClientMutationFailuresOwnBranchCompletesOnlyOnce(t *testing.T) {
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	clientMutationID := "start-fails-before-failure-entry"
	started, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: clientMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "recovery itself dies before its own FAILURE entry"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := sess.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if err := sess.beginClientMutationFailure(clientMutationID, errors.New("deterministic failure")); err != nil {
		t.Fatal(err)
	}

	recordFailure := errors.New("recovery dies before its own FAILURE entry")
	sess.clientMutationFailureRecoveryFault = func(point string) error {
		if point == "before_failure" {
			return recordFailure
		}
		return nil
	}
	if err := sess.recoverClientMutationFailures(false); !errors.Is(err, recordFailure) {
		t.Fatalf("first recovery attempt = %v, want the injected record failure", err)
	}
	if got := completionsOf(transcriptTurnsOf(t, sess), started.Turn.ID); len(got) != 0 {
		t.Fatalf("completions after the failed recovery attempt = %v, want none: nothing yet earned a completion", got)
	}

	// The process dies right there: close as a crash would leave it, with
	// nothing more written. The next restore reads the same on-disk state --
	// still pending, still missing its FAILURE entry -- through the real
	// resume path, which runs recoverClientMutationFailures itself with no
	// fault armed, so this time recording succeeds.
	sess.Close()
	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{})
	defer restored.Close()
	if got := completionsOf(transcriptTurnsOf(t, restored), started.Turn.ID); len(got) != 1 || got[0] != schema.TurnFailed {
		t.Fatalf("completions after the restore = %v, want exactly one failed", got)
	}
}

// crashImageAt returns the directory that receives a copy of s's state as it
// stands the moment the first entry matching cut is in the transcript: what a
// daemon killed right there leaves behind.
func crashImageAt(t *testing.T, s *Session, cut func(schema.Turn) bool) string {
	t.Helper()
	image := filepath.Join(t.TempDir(), "crashed")
	taken := false
	s.SetTranscriptRecordedFunc(func(rec transcript.Record) {
		if !taken && cut(rec.Turn) {
			taken = true
			copyCrashImage(t, s.stateDir, image)
		}
	})
	return image
}

// recordedMessage matches the COMMUNICATE entry of one call.
func recordedMessage(callID string) func(schema.Turn) bool {
	return func(turn schema.Turn) bool {
		return turn.Kind == schema.TurnCommunicate && turn.Communicate.CallID == callID
	}
}

func recordedKind(kind schema.TurnKind) func(schema.Turn) bool {
	return func(turn schema.Turn) bool { return turn.Kind == kind }
}

func sayCall(id, content, next string) llm.ToolCallData {
	return communicateCallArgs(id, map[string]any{"content": content, "next": next})
}

// countingAdapter answers every model call and counts them.
func countingAdapter(calls *int) *agenttest.ExecutionAdapter {
	adapter := &agenttest.ExecutionAdapter{}
	for range 4 {
		adapter.Script(func(context.Context) (llm.Response, error) {
			*calls++
			return agenttest.CommunicateResponse(true, "the next answer"), nil
		})
	}
	return adapter
}

// toolRound is a model round that makes calls.
func toolRound(calls ...llm.ToolCallData) func(context.Context) (llm.Response, error) {
	return func(context.Context) (llm.Response, error) { return agenttest.ToolCallResponse(calls...), nil }
}

// firstInputTurn is the turn that recorded the transcript's first user input.
func firstInputTurn(t *testing.T, turns []schema.Turn) string {
	t.Helper()
	i := slices.IndexFunc(turns, func(turn schema.Turn) bool { return turn.Kind == schema.TurnUserInput })
	if i < 0 {
		t.Fatal("no user input recorded")
	}
	return turns[i].TurnID
}

// spanKinds is the kinds of the entries recorded in turnID, in order.
func spanKinds(turns []schema.Turn, turnID string) []schema.TurnKind {
	var kinds []schema.TurnKind
	for _, turn := range turns {
		if turn.TurnID == turnID {
			kinds = append(kinds, turn.Kind)
		}
	}
	return kinds
}

// A turn whose final answer is in the transcript is over, wherever the crash
// fell after it. Resume records what the crash cut off, asks the model for
// nothing, and leaves the message settled; the next message runs as a turn of
// its own, after a model history that says the answer was delivered.
func TestResumeFinishesATurnWhoseAnswerIsRecorded(t *testing.T) {
	bareReply := func(context.Context) (llm.Response, error) {
		return llm.Response{Message: llm.Assistant("the answer"), Finish: llm.FinishReason{Reason: llm.FinishReasonStop}}, nil
	}
	end, more, ask := schema.CommunicateNextSendAndEndTurn, schema.CommunicateNextSendAndContinue, schema.CommunicateNextSendAndAwaitAnswer
	for name, tc := range map[string]struct {
		round func(context.Context) (llm.Response, error)
		cut   func(schema.Turn) bool
		// delivered is the verdict the model reads for each delivered message's
		// call; unknown is the calls whose outcome the crash took.
		delivered map[string]bool
		unknown   []string
		state     SessionState
		// send runs the input; the default is a client's start.
		send func(*testing.T, *Session)
	}{
		"before the tool results": {
			round: toolRound(sayCall("c1", "the answer", end)), cut: recordedMessage("c1"),
			delivered: map[string]bool{"c1": true}, state: SessionIdle,
		},
		"before the completion": {
			round: toolRound(sayCall("c1", "the answer", end)), cut: recordedKind(schema.TurnToolResults),
			delivered: map[string]bool{"c1": true}, state: SessionIdle,
		},
		"after the completion": {
			round: toolRound(sayCall("c1", "the answer", end)), cut: recordedKind(schema.TurnCompletion),
			delivered: map[string]bool{"c1": true}, state: SessionIdle,
		},
		"after the completion, its message never settled": {
			round: toolRound(sayCall("c1", "the answer", end)), cut: recordedKind(schema.TurnCompletion),
			delivered: map[string]bool{"c1": true}, state: SessionIdle,
			send: func(t *testing.T, s *Session) {
				acceptStart(t, s, "cm-answered")
				store := s.clientMutations
				store.Faults.BeforeEffectSnapshotRename = func() error {
					if store.Committed().PendingExecutions["cm-answered"].ExecutionState == "incorporated" {
						return syscall.ENOSPC
					}
					return nil
				}
			},
		},
		"the answer to a queued message": {
			round: toolRound(sayCall("c1", "the answer", end)), cut: recordedMessage("c1"),
			delivered: map[string]bool{"c1": true}, state: SessionIdle,
			send: func(t *testing.T, s *Session) {
				if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "cm-answered", Input: clientMutationInput("answer me", nil, nil)}); err != nil {
					t.Fatal(err)
				}
			},
		},
		"the answer to input no client owns": {
			round: toolRound(sayCall("c1", "the answer", end)), cut: recordedMessage("c1"),
			delivered: map[string]bool{"c1": true}, state: SessionIdle,
			send: func(t *testing.T, s *Session) {
				if _, err := s.ProcessInput(context.Background(), "answer me", nil); err != nil {
					t.Fatal(err)
				}
			},
		},
		"an answer that waits for the user": {
			round: toolRound(sayCall("c1", "which one?", ask)), cut: recordedMessage("c1"),
			delivered: map[string]bool{"c1": true}, state: SessionAwaiting,
		},
		"an answer beside a posted question": {
			round: toolRound(sayCall("c1", "the answer", end), agenttest.AskUserCall("c2", agenttest.AskUserArgsValid())), cut: recordedKind(schema.TurnToolResults),
			delivered: map[string]bool{"c1": true}, state: SessionAwaiting,
		},
		"progress and answer in one round": {
			round: toolRound(sayCall("c1", "nearly there", more), sayCall("c2", "the answer", end)), cut: recordedMessage("c2"),
			delivered: map[string]bool{"c1": true, "c2": true}, state: SessionIdle,
		},
		"a second answer recorded": {
			round: toolRound(sayCall("c1", "the answer", end), sayCall("c2", "another", end)), cut: recordedMessage("c2"),
			delivered: map[string]bool{"c1": true, "c2": false}, state: SessionIdle,
		},
		"a second answer never made": {
			round: toolRound(sayCall("c1", "the answer", end), sayCall("c2", "another", end)), cut: recordedMessage("c1"),
			delivered: map[string]bool{"c1": true}, unknown: []string{"c2"}, state: SessionIdle,
		},
		"a reply without a tool call": {
			round: bareReply, cut: recordedKind(schema.TurnAssistant), state: SessionIdle,
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, adapter := newExecutionSession(t)
			image := crashImageAt(t, s, tc.cut)
			adapter.Script(tc.round)
			if tc.send != nil {
				tc.send(t, s)
			} else {
				acceptStart(t, s, "cm-answered")
			}
			if err := runAcceptedInput(s); err != nil && !errors.Is(err, syscall.ENOSPC) {
				t.Fatal(err)
			}
			id := s.ID()
			s.Close()

			calls := 0
			restored := restoreExecutionSessionWith(t, image, id, countingAdapter(&calls))
			if err := runAcceptedInput(restored); err != nil {
				t.Fatal(err)
			}
			if calls != 0 {
				t.Errorf("resume called the model %d times for an answered turn", calls)
			}
			if got := restored.State(); got != tc.state {
				t.Errorf("state after resume = %q, want %q", got, tc.state)
			}
			turns := transcriptTurnsOf(t, restored)
			turnID := firstInputTurn(t, turns)
			_, spans := sessiontest.EntriesByTurn(turns)
			sessiontest.RequireExecution(t, spans[turnID], schema.TurnCompleted)
			kinds := spanKinds(turns, turnID)
			if slices.Contains(kinds, schema.TurnReopen) {
				t.Errorf("the answered turn was reopened: %v", kinds)
			}
			requireToolOutcomes(t, turns, tc.delivered, tc.unknown)
			answers := 0
			for _, turn := range turns {
				for callID := range tc.delivered {
					if verdict := apptranscript.CommunicateTerminalAccepted(turn, callID); verdict != nil && *verdict {
						answers++
					}
				}
			}
			if want := min(len(tc.delivered), 1); answers != want {
				t.Errorf("the answered turn holds %d accepted answers, want %d", answers, want)
			}
			restored.mu.Lock()
			history := slices.Clone(restored.history)
			restored.mu.Unlock()
			requireToolOutcomes(t, history, tc.delivered, tc.unknown)

			acceptStart(t, restored, "cm-next")
			if err := runAcceptedInput(restored); err != nil {
				t.Fatal(err)
			}
			if calls != 1 {
				t.Errorf("the next message made %d model calls, want 1", calls)
			}
			restored.Close()
			again := transcriptTurnsOf(t, restoreExecutionSession(t, image, id))
			if got := spanKinds(again, turnID); !slices.Equal(got, kinds) {
				t.Errorf("a second resume changed the answered turn from %v to %v", kinds, got)
			}
		})
	}
}

// requirePairedToolCalls checks what a provider checks: a request's tool results
// stand right behind the message that made their calls, one for each call.
func requirePairedToolCalls(t *testing.T, messages []llm.Message) {
	t.Helper()
	open := map[string]bool{}
	for i, message := range append(slices.Clone(messages), llm.Message{}) {
		results := false
		for _, part := range message.Content {
			if part.ToolResult == nil {
				continue
			}
			results = true
			if !open[part.ToolResult.ToolCallID] {
				t.Errorf("message %d answers %s, which the message before it did not call", i, part.ToolResult.ToolCallID)
			}
			delete(open, part.ToolResult.ToolCallID)
		}
		if results {
			continue
		}
		if len(open) != 0 {
			t.Errorf("message %d follows calls with no result: %v", i, open)
		}
		open = map[string]bool{}
		for _, call := range conversation.AssistantToolCalls(message) {
			open[call.ID] = true
		}
	}
}

// A daemon can die at any point of the recovery that finishes an answered turn,
// and a disk can refuse the recovery's entries while the session goes on. The
// next restore finishes the turn: it ends once, never runs again, and leaves a
// history the provider takes.
func TestResumeFinishesAnAnsweredTurnAnEarlierResumeLeftOpen(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		// refused is the first entry the recovery could not record.
		refused schema.TurnKind
		// later is whether another message ran before the next restore.
		later bool
	}{
		"before its tool results":                    {refused: schema.TurnToolResults},
		"before its tool results, a message later":   {refused: schema.TurnToolResults, later: true},
		"before its completion":                      {refused: schema.TurnCompletion},
		"before its completion, and a message later": {refused: schema.TurnCompletion, later: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, adapter := newExecutionSession(t)
			image := crashImageAt(t, s, recordedMessage("c1"))
			adapter.Script(toolRound(sayCall("c1", "the answer", schema.CommunicateNextSendAndEndTurn)))
			acceptStart(t, s, "cm-answered")
			if err := runAcceptedInput(s); err != nil {
				t.Fatal(err)
			}
			id := s.ID()
			s.Close()

			model, asked := &agenttest.ModelTrackingAdapter{Provider: "openai", Respond: func(llm.Request) (llm.Response, error) {
				return agenttest.CommunicateResponse(true, "done"), nil
			}}, 0
			run := func(s *Session, messages ...string) {
				t.Helper()
				for _, message := range messages {
					acceptStart(t, s, message)
				}
				if err := runAcceptedInput(s); err != nil {
					t.Fatal(err)
				}
				asked += len(messages)
				if got := len(model.Requests()); got != asked {
					t.Errorf("%d model calls, want %d: one for each later message", got, asked)
				}
			}
			resumed := restoreExecutionSessionOn(t, image, id, model, func(s *Session) {
				refuseEntries(t, s, tc.refused)
			})
			answered := firstInputTurn(t, transcriptTurnsOf(t, resumed))
			if ends := completionsOf(transcriptTurnsOf(t, resumed), answered); len(ends) != 0 {
				t.Fatalf("setup: the refused recovery left the completions %v", ends)
			}
			if owed := resumed.clientMutations.Snapshot(); len(owed.PendingExecutions) != 0 || len(owed.InputQueue) != 0 || owed.ActiveTurnID != "" {
				t.Errorf("the refused recovery left pending %v, queue %v, active turn %q, want nothing owed", owed.PendingExecutions, owed.InputQueue, owed.ActiveTurnID)
			}
			refuseEntries(t, resumed, "") // the disk takes every entry again
			if tc.later {
				run(resumed, "cm-later")
			}

			for range 2 {
				killed := filepath.Join(t.TempDir(), "killed")
				copyCrashImage(t, resumed.stateDir, killed)
				resumed.Close()
				resumed = restoreExecutionSessionOn(t, killed, id, model, nil)
				run(resumed)
				turns := transcriptTurnsOf(t, resumed)
				if ends := completionsOf(turns, answered); !slices.Equal(ends, []schema.TurnCompletionStatus{schema.TurnCompleted}) {
					t.Errorf("completions of the answered turn = %v, want one completed", ends)
				}
				if kinds := spanKinds(turns, answered); slices.Contains(kinds, schema.TurnReopen) {
					t.Errorf("the answered turn was reopened: %v", kinds)
				}
			}
			run(resumed, "cm-next")
			for _, request := range model.Requests() {
				requirePairedToolCalls(t, request.Messages)
			}
		})
	}
}

// stopRunningTurn accepts a Stop of the running turn, as a daemon does: the
// Stop cancels the turn and settles only once it has unwound.
func stopRunningTurn(t *testing.T, s *Session, cancel func(), ended <-chan struct{}) {
	fenced, done := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { <-done })
	go func() {
		defer close(done)
		if _, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "cm-stop"}, func() {
			cancel()
			close(fenced)
			<-ended
		}); err != nil {
			t.Error(err)
		}
	}()
	<-fenced
}

// Input accepted after the answer is not part of it: a steer runs as its own
// turn, and a Stop still ends the turn it names, which nothing runs again.
func TestResumeKeepsInputAcceptedAfterTheAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		// accept takes the input in; cancel ends the running turn's context, and
		// ended is closed once the turn has unwound.
		accept func(t *testing.T, s *Session, cancel func(), ended <-chan struct{})
		// cut is the entry behind the input the crash falls after; nil is right
		// after the input, inside the answer's round.
		cut    func(schema.Turn) bool
		status schema.TurnCompletionStatus
		calls  int
	}{
		"a steer": {
			accept: func(t *testing.T, s *Session, _ func(), _ <-chan struct{}) {
				if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
					ClientMutationID: "cm-steer", Input: clientMutationInput("and then?", nil, nil),
				}); err != nil {
					t.Error(err)
				}
			},
			status: schema.TurnCompleted, calls: 1,
		},
		"a Stop": {accept: stopRunningTurn, status: schema.TurnInterrupted},
		// The message is settled before the stopped turn records its end.
		"a Stop that settled the message": {
			accept: stopRunningTurn,
			cut:    func(turn schema.Turn) bool { return turn.SteeringKind == events.SteeringKindInterrupted },
			status: schema.TurnInterrupted,
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, adapter := newExecutionSession(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ended := make(chan struct{})
			image := filepath.Join(t.TempDir(), "crashed")
			if tc.cut != nil {
				image = crashImageAt(t, s, tc.cut)
			}
			// A call behind the answer holds its round open.
			s.registerTool("crash_point", "Hold the round open after the answer.", map[string]any{"type": "object"}, func(context.Context, any) (any, error) {
				tc.accept(t, s, cancel, ended)
				if tc.cut == nil {
					copyCrashImage(t, s.stateDir, image)
				}
				return "ok", nil
			})
			adapter.Script(toolRound(
				sayCall("c1", "the answer", schema.CommunicateNextSendAndEndTurn),
				llm.ToolCallData{ID: "c2", Name: "crash_point", Arguments: []byte(`{}`), Type: "function"},
			))
			acceptStart(t, s, "cm-answered")
			_, _, _ = s.ProcessClientMutationStart(ctx, nil) // the Stop cuts it short
			close(ended)
			id := s.ID()
			s.Close()

			calls := 0
			restored := restoreExecutionSessionWith(t, image, id, countingAdapter(&calls))
			if err := runAcceptedInput(restored); err != nil {
				t.Fatal(err)
			}
			if calls != tc.calls {
				t.Errorf("resume made %d model calls, want %d", calls, tc.calls)
			}
			turns := transcriptTurnsOf(t, restored)
			answered := firstInputTurn(t, turns)
			if got := completionsOf(turns, answered); len(got) != 1 || got[0] != tc.status {
				t.Errorf("completions of the answered turn = %v, want one %s", got, tc.status)
			}
			if kinds := spanKinds(turns, answered); slices.Contains(kinds, schema.TurnReopen) {
				t.Errorf("the answered turn was reopened: %v", kinds)
			}
			for _, turn := range turns {
				if turn.ClientMutationID == "cm-steer" && turn.TurnID == answered {
					t.Error("the steer was recorded inside the answered turn")
				}
			}
			if s := restored.clientMutations.Snapshot(); len(s.PendingExecutions) != 0 || s.InterruptFence != nil {
				t.Errorf("work left after resume = %+v, fence %+v", s.PendingExecutions, s.InterruptFence)
			}
		})
	}
}

// A turn that has not settled an answer runs again under its own name: its
// last message left it working, a question asked beside the answer was never
// posted, or a Stop hook had not decided on the answer yet and may have sent
// the turn on.
func TestResumeRunsAgainATurnWithNoSettledAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		next     string
		beside   []llm.ToolCallData
		stopHook bool
		cut      func(schema.Turn) bool
	}{
		"an answer beside a question not yet posted":   {next: schema.CommunicateNextSendAndEndTurn, beside: []llm.ToolCallData{agenttest.AskUserCall("c2", agenttest.AskUserArgsValid())}, cut: recordedMessage("c1")},
		"a progress message":                           {next: schema.CommunicateNextSendAndContinue, cut: recordedMessage("c1")},
		"an answer a Stop hook was about to see":       {next: schema.CommunicateNextSendAndEndTurn, stopHook: true, cut: recordedMessage("c1")},
		"an answer a Stop hook had not yet decided on": {next: schema.CommunicateNextSendAndEndTurn, stopHook: true, cut: recordedKind(schema.TurnToolResults)},
	} {
		t.Run(name, func(t *testing.T) {
			var plugins []string
			if tc.stopHook {
				plugins = append(plugins, hookPluginDirForEvent(t, string(plugin.HookStop), "true"))
			}
			s, adapter := newExecutionSession(t, plugins...)
			image := crashImageAt(t, s, tc.cut)
			adapter.Script(toolRound(append([]llm.ToolCallData{sayCall("c1", "a message", tc.next)}, tc.beside...)...))
			acceptStart(t, s, "cm-open")
			if err := runAcceptedInput(s); err != nil {
				t.Fatal(err)
			}
			id := s.ID()
			s.Close()

			// The second resume follows a crash right behind the next tool
			// results the first one records.
			for resume := range 2 {
				calls := 0
				restored := restoreExecutionSessionWith(t, image, id, countingAdapter(&calls))
				image = crashImageAt(t, restored, recordedKind(schema.TurnToolResults))
				if err := runAcceptedInput(restored); err != nil {
					t.Fatal(err)
				}
				if calls != 1 {
					t.Errorf("resume %d made %d model calls, want 1", resume, calls)
				}
				turns := transcriptTurnsOf(t, restored)
				open := firstInputTurn(t, turns)
				if kinds := spanKinds(turns, open); !slices.Contains(kinds, schema.TurnReopen) {
					t.Errorf("resume %d did not reopen the open turn: %v", resume, kinds)
				}
				if got := completionsOf(turns, open); len(got) != 1 || got[0] != schema.TurnCompleted {
					t.Errorf("completions of the open turn after resume %d = %v, want one completed", resume, got)
				}
				// The model reads that the message was delivered, and nobody that
				// the turn ended with it.
				requireToolOutcomes(t, turns, map[string]bool{"c1": true}, nil)
				for _, turn := range turns {
					if verdict := apptranscript.CommunicateTerminalAccepted(turn, "c1"); verdict != nil {
						t.Errorf("resume %d gave the message of a turn that ran on the verdict %v", resume, *verdict)
					}
				}
				restored.Close()
			}
		})
	}
}

// requireToolOutcomes checks that turns hold exactly one result for each call:
// the communicate verdict of each delivered call, and an error for each call
// whose outcome is unknown.
func requireToolOutcomes(t *testing.T, turns []schema.Turn, delivered map[string]bool, unknown []string) {
	t.Helper()
	results := map[string][]*llm.ToolResultData{}
	for _, turn := range turns {
		if turn.Kind != schema.TurnToolResults {
			continue
		}
		for _, part := range turn.Message.Content {
			if part.ToolResult != nil {
				results[part.ToolResult.ToolCallID] = append(results[part.ToolResult.ToolCallID], part.ToolResult)
			}
		}
	}
	for id, accepted := range delivered {
		got := results[id]
		if len(got) != 1 || got[0].IsError {
			t.Errorf("results of %s = %+v, want one success", id, got)
			continue
		}
		if state, ok := schema.DecodeCommunicateToolState(got[0].ToolState); !ok || state.Accepted == nil || *state.Accepted != accepted {
			t.Errorf("verdict of %s = %s, want accepted %v", id, got[0].ToolState, accepted)
		}
	}
	for _, id := range unknown {
		if got := results[id]; len(got) != 1 || !got[0].IsError {
			t.Errorf("results of %s = %+v, want one error", id, got)
		}
	}
}

// executionSessionConfig is the shared base configuration for a scripted live
// execution session; callers add the state directory or plugin directories
// their journey needs.
func executionSessionConfig() SessionConfig {
	return SessionConfig{
		MaxSubagentDepth: 1,
		LLMRetryPolicy:   &llm.RetryPolicy{MaxRetries: 2},
		LLMSleep:         func(context.Context, time.Duration) error { return nil },
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}
}

func newExecutionSession(t *testing.T, pluginDirs ...string) (*Session, *agenttest.ExecutionAdapter) {
	t.Helper()
	adapter := &agenttest.ExecutionAdapter{}
	client := llm.NewClient()
	client.Register(adapter)
	cfg := executionSessionConfig()
	cfg.StateDir = t.TempDir()
	cfg.PluginDirs = pluginDirs
	s := newSession(t, withClient(client), withConfig(cfg))
	return s, adapter
}

func transcriptTurnsOf(t *testing.T, s *Session) []schema.Turn {
	t.Helper()
	var turns []schema.Turn
	for _, entry := range transcriptEntries(t, s) {
		turns = append(turns, entry.Turn)
	}
	return turns
}

func projectTranscriptFile(t *testing.T, path string) []appwire.Turn {
	t.Helper()
	reg := apptranscript.NewToolCallRegistry()
	proj, err := apptranscript.ItemTurnProjectionFromFile(path, transcript.DefaultMaxLineBytes, func(turn schema.Turn, turnID string, entryIndex int) []appwire.ThreadItem {
		items, _ := apptranscript.ProjectTurnParts(turnID, entryIndex, turn, reg, nil, nil)
		return items
	})
	if err != nil {
		t.Fatal(err)
	}
	return proj.Turns
}

func TestUserInputRunsAsOneExecutionTurn(t *testing.T) {
	s, _ := newExecutionSession(t)
	if _, err := s.ProcessInput(context.Background(), "hello", nil); err != nil {
		t.Fatal(err)
	}
	order, byTurn := sessiontest.EntriesByTurn(transcriptTurnsOf(t, s))
	var execution string
	for _, id := range order {
		if byTurn[id][0].TurnKind == schema.TurnSpanExecution {
			execution = id
		}
	}
	if !strings.HasPrefix(execution, "t_") {
		t.Fatalf("turns %v hold no t_ execution", order)
	}
	span := byTurn[execution]
	sessiontest.RequireExecution(t, span, schema.TurnCompleted)
	sawInput := false
	for _, entry := range span {
		sawInput = sawInput || entry.Kind == schema.TurnUserInput
	}
	if !sawInput {
		t.Fatal("the user input is not in the execution turn")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, turn := range s.history {
		if turn.Kind.TranscriptOnly() {
			t.Fatalf("a %s entry entered history", turn.Kind)
		}
	}
}

func TestIdleAnnouncementsShareOneGapTurn(t *testing.T) {
	s, _ := newExecutionSession(t)
	if _, err := s.ProcessInput(context.Background(), "first", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SetModel("", "gpt-5.4"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetModel("", "gpt-5.2"); err != nil {
		t.Fatal(err)
	}
	turns := transcriptTurnsOf(t, s)
	first, second := turns[len(turns)-2], turns[len(turns)-1]
	if first.Kind != schema.TurnModelSwitch || second.Kind != schema.TurnModelSwitch {
		t.Fatalf("last entries = %s, %s", first.Kind, second.Kind)
	}
	if first.TurnKind != schema.TurnSpanGap || second.TurnID != first.TurnID || second.TurnKind != "" {
		t.Fatalf("model switches = (%q %q), (%q %q); want one gap turn", first.TurnID, first.TurnKind, second.TurnID, second.TurnKind)
	}
}

func TestExecutionTurnIDKeepsOnlyReservedSpellings(t *testing.T) {
	if got := executionTurnID("turn_m7"); got != "turn_m7" {
		t.Fatalf("turn_m7 -> %q", got)
	}
	for _, name := range []string{"", "turn_11", "q_1_x"} {
		if got := executionTurnID(name); !strings.HasPrefix(got, "t_") {
			t.Fatalf("%q -> %q, want a fresh t_ id", name, got)
		}
	}
}

// A session with no state directory has no transcript writer at all
// (attachTranscript installs a nil *transcript.Writer for it, same as a
// writer that failed to open). beginExecution and completeExecution must
// treat that exactly like any other nil-safe transcript call: processing
// input still runs the model and delivers its answer.
func TestProcessInputWithNoTranscriptDoesNotPanic(t *testing.T) {
	adapter := &agenttest.ExecutionAdapter{}
	client := llm.NewClient()
	client.Register(adapter)
	s := newSession(t, withClient(client), withConfig(executionSessionConfig()))
	if s.TranscriptPath() != "" {
		t.Fatalf("TranscriptPath() = %q, want empty for a no-state-dir session", s.TranscriptPath())
	}
	if _, err := s.ProcessInput(context.Background(), "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
}

// recordNotice refuses to record a notice whose payload does not match
// schema.NoticeInfo.Validate()'s own contract: the read side drops a
// mismatch silently, so the write side must never persist one in the first
// place. A valid notice still records as a NOTICE entry.
func TestRecordNoticeRefusesAMismatchedPayload(t *testing.T) {
	s, _ := newExecutionSession(t)
	evs := drainEvents(s)
	s.recordNotice(schema.NoticeInfo{Kind: schema.NoticeGoalEnded}) // no payload
	// NOTICE entries are transcript-only (never enter s.history), so read the
	// file directly to confirm the invalid one was never written.
	for _, entry := range decodeTranscriptEntries(t, afero.NewOsFs(), s.TranscriptPath()) {
		if entry.Turn.Kind == schema.TurnNotice {
			t.Fatal("an invalid notice was recorded")
		}
	}
	s.recordNotice(schema.NoticeInfo{Kind: schema.NoticeGoalEnded, GoalEnded: &schema.GoalEndedNotice{Status: "complete"}})
	found := false
	for _, entry := range decodeTranscriptEntries(t, afero.NewOsFs(), s.TranscriptPath()) {
		if entry.Turn.Kind == schema.TurnNotice {
			found = true
		}
	}
	if !found {
		t.Fatal("a valid notice was not recorded")
	}
	s.Close()
	warned := false
	for _, ev := range evs() {
		if ev.Kind == events.EventWarning {
			if data, ok := ev.Data.(events.WarningData); ok && strings.Contains(data.Message, "invalid notice") {
				warned = true
			}
		}
	}
	if !warned {
		t.Fatal("no warning was emitted for the invalid notice")
	}
}

// Attention reaches a session from delivery goroutines at any time. While an
// execution runs it joins that turn; once the turn's completion is recorded it
// takes a delivery turn of its own, even when it was sent while the
// completion was being recorded. The choice is made inside the append lock.
func TestAsyncAttentionJoinsTheRunningTurnAndNeverACompletedOne(t *testing.T) {
	s, adapter := newExecutionSession(t)
	inCall := make(chan struct{})
	release := make(chan struct{})
	adapter.Script(func(context.Context) (llm.Response, error) {
		close(inCall)
		<-release
		return agenttest.CommunicateResponse(true, "done"), nil
	})

	var lateDone sync.WaitGroup
	completing := make(chan struct{})
	s.attachedTranscript().OnRecorded(func(rec transcript.Record) {
		if rec.Turn.Kind == schema.TurnCompletion {
			close(completing)
		}
	})

	processed := make(chan error, 1)
	go func() {
		_, err := s.ProcessInput(context.Background(), "work", nil)
		processed <- err
	}()
	<-inCall
	if _, err := s.appendDelegateNotificationDurably("delegate:during", "arrived mid-turn"); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-completing
	// Sent while the completion was being recorded: the append lock orders it
	// after the completion.
	lateDone.Go(func() {
		if _, err := s.appendDelegateNotificationDurably("delegate:late", "arrived at the turn's end"); err != nil {
			t.Error(err)
		}
	})
	if err := <-processed; err != nil {
		t.Fatal(err)
	}
	lateDone.Wait()

	var execution string
	byAttention := map[string]schema.Turn{}
	for _, turn := range transcriptTurnsOf(t, s) {
		if turn.Kind == schema.TurnUserInput {
			execution = turn.TurnID
		}
		if turn.AttentionID != "" {
			byAttention[turn.AttentionID] = turn
		}
	}
	if during := byAttention["delegate:during"]; during.TurnID != execution || during.TurnKind != "" {
		t.Fatalf("mid-turn attention = %q (%q), want the running turn %q", during.TurnID, during.TurnKind, execution)
	}
	if late := byAttention["delegate:late"]; late.TurnID == execution || late.TurnKind != schema.TurnSpanDelivery {
		t.Fatalf("late attention = %q (%q), want a delivery turn of its own", late.TurnID, late.TurnKind)
	}
}

// A transcript written before persisted identity, resumed by this build: its
// lines are never rewritten, today's projection of them is unchanged, and
// every entry the resumed session appends carries identity.
func TestALegacyTranscriptResumesUnchanged(t *testing.T) {
	s, _ := newExecutionSession(t)
	stateDir, id, path := s.stateDir, s.ID(), s.TranscriptPath()
	// Record the original turns verbatim, without assigning execution identity.
	w := s.attachedTranscript()
	for _, turn := range []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("a legacy question")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("a legacy answer")),
		schema.NewTurn(schema.TurnHookCompleted, llm.User("a legacy hook")),
	} {
		if _, err := w.Record(turn, transcript.RecordOptions{Place: transcript.PlaceVerbatim}); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	legacy, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	legacyTurns := projectTranscriptFile(t, path)

	restored := restoreExecutionSession(t, stateDir, id)
	if _, err := restored.ProcessInput(context.Background(), "a new question", nil); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(after, legacy) {
		t.Fatal("resuming rewrote the legacy lines")
	}
	if got := projectTranscriptFile(t, path)[:len(legacyTurns)]; !reflect.DeepEqual(got, legacyTurns) {
		t.Fatal("the projection of the legacy turns changed")
	}
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), path, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) <= 3 {
		t.Fatalf("resumed transcript has %d entries, want new entries after the three legacy turns", len(entries))
	}
	for _, entry := range entries[:3] {
		if entry.Turn.Format == schema.TurnFormatIdentity || entry.Turn.TurnID != "" {
			t.Fatalf("legacy entry has execution identity: %s %+v", entry.Turn.Kind, entry.Turn)
		}
	}
	for _, entry := range entries[3:] {
		if entry.Turn.Format != schema.TurnFormatIdentity || entry.Turn.TurnID == "" {
			t.Fatalf("a resumed entry lacks identity: %s %+v", entry.Turn.Kind, entry.Turn)
		}
	}
}

// A client turn the process died running is reclaimed on restore: it is left
// open, runs again under its reserved id, reopens, and ends with one
// completion — never an interrupted one.
func TestAReclaimedTurnReopensAndCompletesOnce(t *testing.T) {
	s, _ := newExecutionSession(t)
	s.SetClientMutationStartWakeFunc(func() {})
	started, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "reclaimed-start", ExpectedInstanceID: s.ID(),
		Input: []appwire.InputItem{{Type: "text", Text: "interrupted by a crash"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := s.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	// The turn starts and records its input; then the process dies.
	s.beginExecution(claimed.StableTurnID)
	if err := s.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, true); err != nil {
		t.Fatal(err)
	}
	stateDir, id := s.stateDir, s.ID()
	s.Close()

	restored := restoreExecutionSession(t, stateDir, id)
	turnID := started.Turn.ID
	if got := completionsOf(transcriptTurnsOf(t, restored), turnID); len(got) != 0 {
		t.Fatalf("restore closed the turn it reclaims: %v", got)
	}
	restored.SetClientMutationStartWakeFunc(func() {})
	if _, _, err := restored.ProcessClientMutationStart(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	turns := transcriptTurnsOf(t, restored)
	if got := completionsOf(turns, turnID); len(got) != 1 || got[0] != schema.TurnCompleted {
		t.Fatalf("completions of the reclaimed turn = %v, want one completed", got)
	}
	reopens, kinds := 0, 0
	for _, turn := range turns {
		if turn.TurnID != turnID {
			continue
		}
		if turn.Kind == schema.TurnReopen {
			reopens++
		}
		if turn.TurnKind != "" {
			kinds++
		}
	}
	if reopens != 1 || kinds != 1 {
		t.Fatalf("reclaimed turn has %d reopen markers and %d TurnKind stamps, want 1 and 1", reopens, kinds)
	}
}

// diskRun is a served session whose transcript stands on a disk that can fill
// up, and whose model answers whatever round no test scripted.
type diskRun struct {
	*Session
	adapter *agenttest.ExecutionAdapter
	clk     *agenttest.FakeClock
	served  *servedEvents
	wakes   *wakeCounter
	full    atomic.Bool
	// asked counts the model calls no test scripted.
	asked int
}

func newDiskRun(t *testing.T) *diskRun {
	t.Helper()
	clk := agenttest.NewFakeClock()
	return newDiskRunWithClock(t, clk, clk)
}

func newDiskRunWithClock(t *testing.T, clk *agenttest.FakeClock, sessionClock clock.Clock) *diskRun {
	t.Helper()
	s, adapter := newFailClosedSessionWithClock(t, nil, sessionClock)
	r := &diskRun{Session: s, adapter: adapter, clk: clk, served: serveFailClosedSession(s), wakes: countWakes(s)}
	useTranscriptDisk(t, s, fullDiskFs{Fs: afero.NewOsFs(), full: &r.full})
	return r
}

// A durability retry sleeps independently of the disk retry's AfterFunc.
// Observe that specific sleep after it is armed; unrelated session timers
// cannot satisfy this handshake.
type diskSleepClock struct {
	*agenttest.FakeClock
	armed chan struct{}
}

func (c *diskSleepClock) Sleep(d time.Duration) {
	wake := c.After(d)
	c.armed <- struct{}{}
	<-wake
}

// answers scripts n rounds that each answer and end the turn.
func (r *diskRun) answers(n int) {
	for range n {
		r.adapter.Script(func(context.Context) (llm.Response, error) {
			r.asked++
			return agenttest.CommunicateResponse(true, "the answer"), nil
		})
	}
}

// fillBehind fills the disk once an entry matching last is recorded.
func (r *diskRun) fillBehind(last func(schema.Turn) bool) {
	r.SetTranscriptRecordedFunc(func(rec transcript.Record) {
		if last(rec.Turn) {
			r.full.Store(true)
		}
	})
}

// retry lets the session's next retry of its disk run.
func (r *diskRun) retry() {
	r.clk.Advance(backoff.MaxDelay)
	r.clk.Drain()
}

// heal gives the disk back, for good.
func (r *diskRun) heal() {
	r.SetTranscriptRecordedFunc(nil)
	r.wakes.sent.Store(0)
	r.asked = 0
	r.full.Store(false)
	r.retry()
}

// requireStopped checks that the disk stopped the session.
func (r *diskRun) requireStopped(t *testing.T) {
	t.Helper()
	if r.failedClosedRefusal() == nil {
		t.Fatal("setup: the full disk did not stop the session")
	}
}

// requireWentOn checks the turn that ran the message id: the message was
// recorded once, the turn reopened once and completed once, the client was shown
// exactly the messages history holds, and the model reads one result for every
// call.
func (r *diskRun) requireWentOn(t *testing.T, id string) []schema.Turn {
	t.Helper()
	r.mu.Lock()
	var messages []llm.Message
	for _, turn := range r.history {
		messages = append(messages, turn.Message)
	}
	r.mu.Unlock()
	requireOneAnswerPerCall(t, messages)
	requireNothingOwed(t, r.Session)

	var shown, recorded []string
	for _, ev := range r.served.settle(t, r.Session) {
		if data, ok := ev.Data.(events.CommunicateData); ok {
			shown = append(shown, data.Message)
		}
	}
	turns := transcriptTurnsOf(t, r.Session)
	if ran := messageTurns(t, r.Session, id); !slices.Equal(ran, []string{id}) {
		t.Errorf("the message is recorded as %v, want it once", ran)
	}
	reopened := 0
	for _, turn := range turns {
		switch turn.Kind {
		case schema.TurnReopen:
			reopened++
		case schema.TurnCommunicate:
			recorded = append(recorded, turn.Communicate.Message)
		}
	}
	if reopened != 1 {
		t.Errorf("the turn was reopened %d times, want once", reopened)
	}
	if !slices.Equal(shown, recorded) {
		t.Errorf("the client was shown %q, history holds %q", shown, recorded)
	}
	return turns
}

// A turn the disk cut short goes on by itself once the disk takes entries
// again, however long that takes: no client says another word, the message and
// every output of the turn are there once, and the model is asked only for what
// it had not said yet.
func TestATurnTheDiskCutShortGoesOnByItself(t *testing.T) {
	progress := toolRound(sayCall("c1", "working", schema.CommunicateNextSendAndContinue))
	for name, tc := range map[string]struct {
		last      func(schema.Turn) bool
		delivered map[string]bool
		unknown   []string
		// asks counts the model calls left for the turn once the disk is back.
		asks int
	}{
		"behind its message":                 {last: recordedKind(schema.TurnUserInput), delivered: map[string]bool{"c1": true}, asks: 1},
		"behind the model's reply":           {last: recordedKind(schema.TurnAssistant), unknown: []string{"c1"}, asks: 1},
		"behind a message to the person":     {last: recordedMessage("c1"), delivered: map[string]bool{"c1": true}},
		"behind the results of a tool round": {last: recordedKind(schema.TurnToolResults), delivered: map[string]bool{"c1": true}},
	} {
		for origin, accept := range map[string]func(*testing.T, *Session, string){"started": acceptStart, "queued": acceptQueued} {
			for outage, retries := range map[string]int{"a short outage": 0, "a long outage": 5} {
				t.Run(name+"/"+origin+"/"+outage, func(t *testing.T) {
					r := newDiskRun(t)
					r.fillBehind(tc.last)
					r.adapter.Script(progress)
					r.answers(3)
					accept(t, r.Session, "work")
					_ = runAcceptedInput(r.Session)
					r.requireStopped(t)
					r.asked = 0
					for range retries {
						r.retry()
						if err := runAcceptedInput(r.Session); !errors.Is(err, ErrTranscriptFailedClosed) {
							t.Fatalf("input on a full disk = %v, want the fail-closed refusal", err)
						}
					}
					if r.asked != 0 {
						t.Fatalf("%d model calls on a full disk", r.asked)
					}

					r.heal()
					if r.wakes.sent.Load() == 0 {
						t.Fatal("the disk takes entries again, but nothing woke the turn")
					}
					if err := runAcceptedInput(r.Session); err != nil {
						t.Fatalf("the turn did not go on: %v", err)
					}
					if r.asked != tc.asks {
						t.Errorf("%d model calls once the disk was back, want %d", r.asked, tc.asks)
					}
					requireToolOutcomes(t, r.requireWentOn(t, "work"), tc.delivered, tc.unknown)
				})
			}
		}
	}
}

// A writer the disk broke in the middle of an entry, or whose entry it took but
// could not sync, cuts the turn short the same way, and what the file holds is
// not written again.
func TestATurnABrokenEntryCutShortGoesOnByItself(t *testing.T) {
	for name, tc := range map[string]struct {
		asks      int
		breakDisk func(*testing.T, *diskRun) (syncs func())
	}{
		"torn": {asks: 1, breakDisk: func(t *testing.T, r *diskRun) func() {
			tearToolResults(t, r.Session)
			return nil
		}},
		"unsynced": {breakDisk: func(t *testing.T, r *diskRun) func() {
			var broken atomic.Bool
			useTranscriptDisk(t, r.Session, fullDiskFs{Fs: unsyncableFs{Fs: afero.NewOsFs(), broken: &broken}, full: &r.full})
			r.fillBehind(func(turn schema.Turn) bool {
				if turn.Kind == schema.TurnAssistant {
					broken.Store(true)
				}
				return recordedMessage("c1")(turn)
			})
			return func() { broken.Store(false) }
		}},
	} {
		t.Run(name, func(t *testing.T) {
			clk := &diskSleepClock{FakeClock: agenttest.NewFakeClock(), armed: make(chan struct{}, 1)}
			r := newDiskRunWithClock(t, clk.FakeClock, clk)
			syncs := tc.breakDisk(t, r)
			r.adapter.Script(toolRound(sayCall("c1", "working", schema.CommunicateNextSendAndContinue)))
			r.answers(3)
			acceptStart(t, r.Session, "work")
			_ = runAcceptedInput(r.Session)
			r.requireStopped(t)
			if syncs != nil {
				<-clk.armed
			}
			r.heal()
			if syncs != nil {
				r.requireStopped(t)
				// The first durability retry still found the broken sync. Wait
				// for its next sleep before healing and advancing again.
				<-clk.armed
				syncs()
				r.retry()
				r.sendersWG.Wait()
			}
			if err := runAcceptedInput(r.Session); err != nil {
				t.Fatalf("the turn did not go on: %v", err)
			}
			if r.asked != tc.asks {
				t.Errorf("%d model calls once the disk was back, want %d", r.asked, tc.asks)
			}
			requireToolOutcomes(t, r.requireWentOn(t, "work"), map[string]bool{"c1": true}, nil)
		})
	}
}

// recordedCall matches the model's reply that holds the call id.
func recordedCall(id string) func(schema.Turn) bool {
	return func(turn schema.Turn) bool {
		return turn.Kind == schema.TurnAssistant && slices.ContainsFunc(conversation.AssistantToolCalls(turn.Message), func(call llm.ToolCallData) bool { return call.ID == id })
	}
}

// effectTool registers a tool that counts its runs, and returns the call of it
// under id.
func (r *diskRun) effectTool(run func(context.Context) (any, error)) (runs map[string]int, call func(id string) llm.ToolCallData) {
	runs = map[string]int{}
	r.registerTool("effect", "Count executions by call ID.", map[string]any{"type": "object"}, func(ctx context.Context, args any) (any, error) {
		id, _ := args.(map[string]any)["id"].(string)
		runs[id]++
		return run(ctx)
	})
	return runs, func(id string) llm.ToolCallData {
		return llm.ToolCallData{ID: id, Name: "effect", Arguments: []byte(`{"id":"` + id + `"}`), Type: "function"}
	}
}

func effectDone(context.Context) (any, error) { return "done", nil }

// No tool of a turn the disk cut short runs twice, however long the disk refuses
// entries: a result the disk refused is recorded when the disk is back, a tool
// whose call it refused runs only then, and where nothing kept the result, the
// model reads that the outcome is unknown.
func TestAToolIsNotRunAgainBecauseTheDiskCutItsTurnShort(t *testing.T) {
	for name, tc := range map[string]struct {
		last             func(schema.Turn) bool
		outage           int
		ran              int // how many of the two rounds' tools ran before the disk was back
		stopped, restart bool
	}{
		"the results of the last one were refused":                          {last: recordedCall("c2"), ran: 2},
		"the results of the last one were refused for long":                 {last: recordedCall("c2"), ran: 2, outage: 20},
		"the results of the last one were refused, and the daemon restarts": {last: recordedCall("c2"), ran: 2, restart: true},
		"the call of the last one was refused for long":                     {last: recordedKind(schema.TurnToolResults), ran: 1, outage: 20},
		"the stop cut the last one short":                                   {last: recordedCall("c2"), ran: 2, stopped: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDiskRun(t)
			r.fillBehind(tc.last)
			ran := 0
			runs, call := r.effectTool(func(ctx context.Context) (any, error) {
				ran++
				if tc.stopped && ran == 2 {
					_ = r.failClosed(errors.New("injected stop"))
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return "done", nil
			})
			r.adapter.Script(toolRound(call("c1")), toolRound(call("c2")))
			r.answers(3)
			acceptStart(t, r.Session, "work")
			_ = runAcceptedInput(r.Session)
			r.requireStopped(t)
			for range tc.outage {
				r.retry()
				if err := runAcceptedInput(r.Session); !errors.Is(err, ErrTranscriptFailedClosed) {
					t.Fatalf("input on a full disk = %v, want the fail-closed refusal", err)
				}
			}
			if ran != tc.ran {
				t.Fatalf("%d tools ran before the disk was back, want %d", ran, tc.ran)
			}

			var turns []schema.Turn
			if tc.restart {
				r.served.settle(t, r.Session)
				restored := restoreExecutionSessionWith(t, r.stateDir, r.ID(), &agenttest.ExecutionAdapter{})
				if err := runAcceptedInput(restored); err != nil {
					t.Fatal(err)
				}
				messageTurns(t, restored, "work")
				turns = transcriptTurnsOf(t, restored)
			} else {
				r.heal()
				if err := runAcceptedInput(r.Session); err != nil {
					t.Fatalf("the turn did not go on: %v", err)
				}
				turns = r.requireWentOn(t, "work")
			}
			if runs["c1"] != 1 || runs["c2"] != 1 {
				t.Errorf("the tools ran %v times, want once each", runs)
			}
			for _, id := range []string{"c1", "c2"} {
				if at := resultsOf(turns, id); len(at) != 1 {
					t.Fatalf("%d results of %s, want 1", len(at), id)
				}
			}
			if tc.restart || tc.stopped {
				requireToolOutcomes(t, turns, nil, []string{"c2"})
			}
		})
	}
}

// A reply the disk refused is kept for its own turn alone, and only until
// something else decides how that turn goes on: what the person says meanwhile
// reaches the model before any more of its work, a Stop ends the turn, and a
// daemon that restarts asks the model again.
func TestAReplyTheDiskRefusedIsGivenUp(t *testing.T) {
	for name, tc := range map[string]struct {
		meanwhile func(*testing.T, *diskRun)
		restart   bool
		asks      int
	}{
		"for a newer instruction": {asks: 1, meanwhile: func(t *testing.T, r *diskRun) {
			if _, err := r.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "steer", Input: clientMutationInput("steer", nil, nil)}); err != nil {
				t.Fatal(err)
			}
		}},
		"at a Stop": {meanwhile: func(t *testing.T, r *diskRun) {
			if _, err := r.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
				t.Fatal(err)
			}
		}},
		"when the daemon restarts": {asks: 1, restart: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newDiskRun(t)
			r.fillBehind(recordedKind(schema.TurnUserInput))
			runs, call := r.effectTool(effectDone)
			r.adapter.Script(toolRound(call("c1")))
			r.answers(3)
			acceptStart(t, r.Session, "work")
			_ = runAcceptedInput(r.Session)
			r.requireStopped(t)
			if cut := r.failedClosed.cutTurn.Load(); cut == nil || cut.reply.Load() == nil {
				t.Fatal("setup: the turn kept no reply")
			}
			if tc.meanwhile != nil {
				tc.meanwhile(t, r)
			}
			asked := &r.asked
			s := r.Session
			if tc.restart {
				r.served.settle(t, r.Session)
				asked = new(int)
				s = restoreExecutionSessionWith(t, r.stateDir, r.ID(), countingAdapter(asked))
			} else {
				r.heal()
			}
			if err := runAcceptedInput(s); err != nil {
				t.Fatal(err)
			}
			if *asked != tc.asks {
				t.Errorf("%d model calls once the disk was back, want %d", *asked, tc.asks)
			}
			if len(runs) != 0 {
				t.Errorf("the tools of the reply ran: %v", runs)
			}
			if cut := s.failedClosed.cutTurn.Load(); cut != nil && cut.reply.Load() != nil {
				t.Error("the reply is still kept")
			}
		})
	}
}

// A Stop ends a turn that waits to go on, whether the disk is back by then or
// not: the turn closes interrupted, once, and the model is not asked for it.
func TestAStopEndsATurnTheDiskCutShort(t *testing.T) {
	for name, healFirst := range map[string]bool{"while the disk refuses entries": false, "when the disk is back": true} {
		for origin, accept := range map[string]func(*testing.T, *Session, string){"started": acceptStart, "queued": acceptQueued} {
			t.Run(name+"/"+origin, func(t *testing.T) {
				r := newDiskRun(t)
				r.fillBehind(recordedKind(schema.TurnUserInput))
				r.answers(3)
				accept(t, r.Session, "work")
				_ = runAcceptedInput(r.Session)
				r.requireStopped(t)
				r.asked = 0
				if healFirst {
					r.heal()
				}
				if _, err := r.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
					t.Fatalf("the Stop was refused: %v", err)
				}
				if !healFirst {
					r.heal()
				}
				if err := runAcceptedInput(r.Session); err != nil {
					t.Fatal(err)
				}
				if r.asked != 0 {
					t.Errorf("%d model calls for a stopped turn", r.asked)
				}
				turns := transcriptTurnsOf(t, r.Session)
				if got := completionsOf(turns, firstInputTurn(t, turns)); !slices.Equal(got, []schema.TurnCompletionStatus{schema.TurnInterrupted}) {
					t.Errorf("completions of the stopped turn = %v, want one interrupted", got)
				}
				acceptStart(t, r.Session, "next")
				if err := runAcceptedInput(r.Session); err != nil {
					t.Fatalf("the next message did not run: %v", err)
				}
				requireNothingOwed(t, r.Session)
				r.served.settle(t, r.Session)
				if ran := messageTurns(t, r.Session, "next"); len(ran) != 1 {
					t.Errorf("the next message ran as %v, want once", ran)
				}
			})
		}
	}
}

// What the person says while a turn waits for the disk is not lost behind it: a
// steer joins the turn before the model is asked again, and messages run after
// it in the order they were accepted.
func TestInputSentWhileATurnWaitsForTheDiskFollowsIt(t *testing.T) {
	for origin, accept := range map[string]func(*testing.T, *Session, string){"started": acceptStart, "queued": acceptQueued} {
		t.Run(origin, func(t *testing.T) {
			r := newDiskRun(t)
			r.fillBehind(recordedKind(schema.TurnUserInput))
			r.answers(5)
			accept(t, r.Session, "work")
			_ = runAcceptedInput(r.Session)
			r.requireStopped(t)
			acceptQueued(t, r.Session, "second")
			acceptStart(t, r.Session, "third")
			if _, err := r.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "steer", Input: clientMutationInput("steer", nil, nil)}); err != nil {
				t.Fatal(err)
			}
			r.heal()
			if err := runAcceptedInput(r.Session); err != nil {
				t.Fatal(err)
			}
			requireNothingOwed(t, r.Session)
			r.served.settle(t, r.Session)
			if ran := messageTurns(t, r.Session, "work", "second", "third"); !slices.Equal(ran, []string{"work", "second", "third"}) {
				t.Errorf("the messages ran in the order %v", ran)
			}
			turns := transcriptTurnsOf(t, r.Session)
			work := firstInputTurn(t, turns)
			steer := slices.IndexFunc(turns, func(turn schema.Turn) bool { return turn.ClientMutationID == "steer" })
			if steer < 0 || turns[steer].TurnID != work {
				t.Fatalf("the steer is entry %d, want it in the turn that waited", steer)
			}
			if !slices.ContainsFunc(turns[steer:], func(turn schema.Turn) bool { return turn.TurnID == work && turn.Kind == schema.TurnAssistant }) {
				t.Error("the model was not asked again once the turn had the steer")
			}
		})
	}
}

// The rounds a turn ran before the disk cut it short count against its budget:
// it gets no more of them than a turn the disk left alone, and ends the same way.
func TestATurnTheDiskCutShortKeepsItsRoundBudget(t *testing.T) {
	const budget = 3
	run := func(t *testing.T, roundsBeforeCut int) (rounds int, ends []schema.TurnCompletionStatus) {
		r := newDiskRun(t)
		r.cfg.MaxToolRoundsPerInput = budget
		results := 0
		r.fillBehind(func(turn schema.Turn) bool {
			if turn.Kind == schema.TurnToolResults {
				results++
			}
			return roundsBeforeCut > 0 && results == roundsBeforeCut
		})
		for i := range 2 * budget {
			r.adapter.Script(toolRound(sayCall("c"+string(rune('a'+i)), "working", schema.CommunicateNextSendAndContinue)))
		}
		acceptStart(t, r.Session, "work")
		_ = runAcceptedInput(r.Session)
		if roundsBeforeCut > 0 {
			r.requireStopped(t)
			r.heal()
			_ = runAcceptedInput(r.Session)
		}
		requireNothingOwed(t, r.Session)
		r.served.settle(t, r.Session)
		turns := transcriptTurnsOf(t, r.Session)
		for _, turn := range turns {
			if turn.Kind == schema.TurnAssistant && len(conversation.AssistantToolCalls(turn.Message)) > 0 {
				rounds++
			}
		}
		return rounds, completionsOf(turns, firstInputTurn(t, turns))
	}
	wantRounds, wantEnds := run(t, 0)
	if wantRounds != budget {
		t.Fatalf("setup: an undisturbed turn ran %d rounds on a budget of %d", wantRounds, budget)
	}
	for _, cut := range []int{1, 2} {
		if rounds, ends := run(t, cut); rounds != wantRounds || !slices.Equal(ends, wantEnds) {
			t.Errorf("cut after %d rounds: %d rounds and completions %v, want %d and %v", cut, rounds, ends, wantRounds, wantEnds)
		}
	}
}

// A goal goes on after the disk cut one of its turns short: the disk is not the
// person, so nothing says they interrupted it and nothing blocks the goal.
func TestAGoalGoesOnAfterTheDiskCutItsTurnShort(t *testing.T) {
	r := newDiskRun(t)
	var kicks atomic.Int32
	r.SetKickFunc(func(string) { kicks.Add(1) })
	r.adapter.Script(
		func(ctx context.Context) (llm.Response, error) {
			if _, err := r.SetGoal(ctx, "finish the task"); err != nil {
				t.Error(err)
			}
			return agenttest.CommunicateResponse(true, "started"), nil
		},
		func(context.Context) (llm.Response, error) {
			r.full.Store(true)
			return agenttest.CommunicateResponse(true, "never recorded"), nil
		},
	)
	_, _ = r.ProcessInput(context.Background(), "work", nil)
	r.requireStopped(t)
	kicks.Store(0)
	r.heal()
	if status, _, _ := r.GoalStatus(); status != string(goal.StatusActive) {
		t.Errorf("the goal is %q once the disk is back, want it active", status)
	}
	if got := kicks.Load(); got != 1 {
		t.Errorf("%d goal continuations once the disk is back, want 1", got)
	}
	r.served.settle(t, r.Session)
	for _, turn := range transcriptTurnsOf(t, r.Session) {
		if turn.SteeringKind == events.SteeringKindInterrupted {
			t.Error("history says the person interrupted the turn")
		}
	}
}

// resultsOf is the place in turns of every entry that holds a result of callID.
func resultsOf(turns []schema.Turn, callID string) (at []int) {
	for i, turn := range turns {
		for _, part := range turn.Message.Content {
			if part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				at = append(at, i)
			}
		}
	}
	return at
}

// The results of a tool round the disk refused are in history once, in the turn
// that ran the round and ahead of whatever followed it, whenever the disk takes
// entries again.
func TestRefusedResultsAreRecordedOnceBehindTheirCalls(t *testing.T) {
	for name, tc := range map[string]struct{ served, backForNextRound bool }{
		"the disk is back for the next round": {served: true, backForNextRound: true},
		"the disk stopped the session":        {served: true},
		"the disk is back for the next input": {},
	} {
		t.Run(name, func(t *testing.T) {
			clk := agenttest.NewFakeClock()
			s, adapter := newFailClosedSessionWithClock(t, nil, clk)
			if tc.served {
				serveFailClosedSession(s)
			}
			var full atomic.Bool
			useTranscriptDisk(t, s, fullDiskFs{Fs: afero.NewOsFs(), full: &full})
			s.SetTranscriptRecordedFunc(func(rec transcript.Record) {
				if recordedMessage("c1")(rec.Turn) {
					full.Store(true)
				}
			})
			adapter.Script(toolRound(sayCall("c1", "working", schema.CommunicateNextSendAndContinue)))
			adapter.Script(func(context.Context) (llm.Response, error) {
				if tc.backForNextRound {
					full.Store(false)
				}
				return agenttest.CommunicateResponse(true, "the answer"), nil
			})
			_, _ = s.ProcessInput(context.Background(), "work", nil)
			if at := resultsOf(transcriptTurnsOf(t, s), "c1"); !tc.backForNextRound && len(at) != 0 {
				t.Fatal("setup: the full disk took the results")
			}
			full.Store(false)
			clk.Advance(backoff.MaxDelay)
			clk.Drain()
			if _, err := s.ProcessInput(context.Background(), "next", nil); err != nil {
				t.Fatalf("the next input did not run: %v", err)
			}

			turns := transcriptTurnsOf(t, s)
			at := resultsOf(turns, "c1")
			if len(at) != 1 {
				t.Fatalf("%d entries hold the results, want 1", len(at))
			}
			requireToolOutcomes(t, turns, map[string]bool{"c1": true}, nil)
			for i := at[0] - 1; ; i-- {
				if turns[at[0]].TurnID != turns[i].TurnID {
					t.Fatal("the results are recorded in another turn than their call")
				}
				if turns[i].Kind == schema.TurnAssistant {
					break
				}
				if turns[i].Kind != schema.TurnCommunicate {
					t.Fatalf("a %s entry precedes the results it followed", turns[i].Kind)
				}
			}
		})
	}
}

// A compaction carries the results the disk refused past its markers like any
// recorded ones, whether they were refused before it began or while it ran.
func TestACompactionCarriesRefusedResults(t *testing.T) {
	for name, whileFolding := range map[string]bool{"refused before": false, "refused meanwhile": true} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			var refuse func()
			c := llm.NewClient()
			c.Register(&fakeAdapter{name: "openai"})
			c.Register(&agenttest.ScriptedAdapter{Provider: "summarizer", Responder: func(llm.Request) llm.Response {
				if refuse != nil {
					refuse()
				}
				return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
			}})
			s, err := NewSession(c, WithCheapModel(NewOpenAIProfile("gpt-5.2"), "summarizer/model"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var full atomic.Bool
			useTranscriptDisk(t, s, fullDiskFs{Fs: afero.NewOsFs(), full: &full})
			seedNumberedSessionHistory(t, s, 12) // more than a compaction preserves

			refuse = func() {
				refuse = nil
				input := schema.NewTurn(schema.TurnUserInput, llm.User("run it"))
				s.recordTurn(input, input)
				call := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "shell", Arguments: []byte(`{}`)}},
				}})
				s.recordTurn(call, call)
				results := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "shell", Content: "the output"}},
				}})
				full.Store(true)
				if s.recordToolResults(transcript.DoorBuffered, results, results) == nil {
					t.Error("setup: the full disk took the results")
				}
				full.Store(false)
			}
			if !whileFolding {
				refuse()
			}
			if err := s.Compact(context.Background()); err != nil {
				t.Fatal(err)
			}

			data, err := transcriptview.ReadTranscriptFull(context.Background(), s.TranscriptPath(), "")
			if err != nil {
				t.Fatal(err)
			}
			originals := 0
			for _, entry := range data.Entries {
				if entry.Turn.OriginalOrdinal == nil {
					originals += len(resultsOf([]schema.Turn{entry.Turn}, "c1"))
				}
			}
			if originals != 1 {
				t.Errorf("%d original entries hold the results, want 1", originals)
			}
			resumed := ResumeHistory(data.Entries)
			if at := resultsOf(resumed, "c1"); len(at) != 1 || resumed[at[0]].Message.Content[0].ToolResult.IsError {
				t.Errorf("the history a restart reads holds the results at %v, want them once", at)
			}
			if at := resultsOf(currentHistory(t, s), "c1"); len(at) != 1 {
				t.Errorf("the live history holds the results %d times, want once", len(at))
			}
		})
	}
}

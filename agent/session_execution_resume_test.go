package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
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
	return restoreExecutionSessionWith(t, stateDir, id, &executionAdapter{})
}

func restoreExecutionSessionWith(t *testing.T, stateDir, id string, adapter *executionAdapter) *Session {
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
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	started, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "start-crashed-before-completion",
		Input:            []appwire.InputItem{{Type: "text", Text: "fails, then the process dies"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	failure := errors.New("deterministic pre-append failure")
	crash := errors.New("simulated crash after the failure entry")
	sess.clientMutationPreAppendFailure = func(schema.Turn) error { return failure }
	sess.clientMutationFailureRecoveryFault = func(point string) error {
		if point == "after_failure" {
			return crash
		}
		return nil
	}
	if err := sess.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, false); !errors.Is(err, crash) {
		t.Fatalf("acceptUserInput = %v, want the simulated crash", err)
	}
	sess.Close()
	if last := transcriptTurnsOf(t, sess); last[len(last)-1].Kind != schema.TurnFailure || last[len(last)-1].TurnID != started.Turn.ID {
		t.Fatalf("setup: the transcript ends with %s in %q, want its own uncompleted FAILURE entry", last[len(last)-1].Kind, last[len(last)-1].TurnID)
	}

	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{})
	defer restored.Close()
	if got := completionsOf(transcriptTurnsOf(t, restored), started.Turn.ID); len(got) != 1 || got[0] != schema.TurnFailed {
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
	sess := newQueuePersistTestSession(t, dir)
	started, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "start-marker-loss",
		Input:            []appwire.InputItem{{Type: "text", Text: "fails, then the process dies"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	failure := errors.New("deterministic pre-append failure")
	crash := errors.New("simulated crash after both entries are recorded")
	sess.clientMutationPreAppendFailure = func(schema.Turn) error { return failure }
	sess.clientMutationFailureRecoveryFault = func(point string) error {
		if point == "after_failure" {
			return crash
		}
		return nil
	}
	if err := sess.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, false); !errors.Is(err, crash) {
		t.Fatalf("acceptUserInput = %v, want the simulated crash", err)
	}
	sess.clientMutationFailureRecoveryFault = nil

	// A restart's closeCrashedExecutions would find the turn open (both
	// entries recorded, no completion) and pending client work, and mark it
	// exactly this way.
	sess.mu.Lock()
	sess.openPendingExecutions = map[string]bool{started.Turn.ID: true}
	sess.mu.Unlock()

	// The next attempt to record the failure (recoverClientMutationFailures,
	// as restore runs it) fails at the store's own commit. Both items are
	// already recorded, so "own" is false, and wasOpen && err == nil is the
	// only outcome that ever completes the turn.
	sess.clientMutations.faults.BeforeEffectSnapshotRename = func() error { return errors.New("store commit failure") }
	if err := sess.recoverClientMutationFailures(false); err == nil {
		t.Fatal("recovery reported success despite the store commit failing")
	}
	sess.clientMutations.faults.BeforeEffectSnapshotRename = nil

	sess.mu.Lock()
	stillOpen := sess.openPendingExecutions[started.Turn.ID]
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
	sess := newQueuePersistTestSession(t, dir)
	started, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "start-marker-loss-completion",
		Input:            []appwire.InputItem{{Type: "text", Text: "fails, then the process dies"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	failure := errors.New("deterministic pre-append failure")
	crash := errors.New("simulated crash after both entries are recorded")
	sess.clientMutationPreAppendFailure = func(schema.Turn) error { return failure }
	sess.clientMutationFailureRecoveryFault = func(point string) error {
		if point == "after_failure" {
			return crash
		}
		return nil
	}
	if err := sess.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, false); !errors.Is(err, crash) {
		t.Fatalf("acceptUserInput = %v, want the simulated crash", err)
	}
	sess.clientMutationFailureRecoveryFault = nil

	// A restart's closeCrashedExecutions would find the turn open (both
	// entries recorded, no completion) and pending client work, and mark it
	// exactly this way.
	sess.mu.Lock()
	sess.openPendingExecutions = map[string]bool{started.Turn.ID: true}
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
	stillOpen := sess.openPendingExecutions[started.Turn.ID]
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
	sess := newQueuePersistTestSession(t, dir)
	started, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "start-retained-completion",
		Input:            []appwire.InputItem{{Type: "text", Text: "fails, then the process dies"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	failure := errors.New("deterministic pre-append failure")
	crash := errors.New("simulated crash after both entries are recorded")
	sess.clientMutationPreAppendFailure = func(schema.Turn) error { return failure }
	sess.clientMutationFailureRecoveryFault = func(point string) error {
		if point == "after_failure" {
			return crash
		}
		return nil
	}
	if err := sess.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, false); !errors.Is(err, crash) {
		t.Fatalf("acceptUserInput = %v, want the simulated crash", err)
	}
	sess.clientMutationFailureRecoveryFault = nil

	sess.mu.Lock()
	sess.openPendingExecutions = map[string]bool{started.Turn.ID: true}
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
	served.settle(sess)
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
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	started, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "start-crashed-before-failure-entry",
		Input:            []appwire.InputItem{{Type: "text", Text: "fails before its failure entry, then the process dies"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	failure := errors.New("deterministic pre-append failure")
	crash := errors.New("simulated crash before the failure entry")
	sess.clientMutationPreAppendFailure = func(schema.Turn) error { return failure }
	sess.clientMutationFailureRecoveryFault = func(point string) error {
		if point == "before_failure" {
			return crash
		}
		return nil
	}
	if err := sess.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, false); !errors.Is(err, crash) {
		t.Fatalf("acceptUserInput = %v, want the simulated crash", err)
	}
	sess.Close()
	if last := transcriptTurnsOf(t, sess); last[len(last)-1].Kind != schema.TurnUserInput || last[len(last)-1].TurnID != started.Turn.ID {
		t.Fatalf("setup: the transcript ends with %s in %q, want its own uncompleted USER_INPUT entry", last[len(last)-1].Kind, last[len(last)-1].TurnID)
	}

	restored := restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{})
	defer restored.Close()
	if got := completionsOf(transcriptTurnsOf(t, restored), started.Turn.ID); len(got) != 1 || got[0] != schema.TurnFailed {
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

// copyCrashImage copies a running session's state directory as it stands. A
// file that is gone before it is read was a temporary one.
func copyCrashImage(t *testing.T, stateDir, image string) {
	t.Helper()
	if err := filepath.WalkDir(stateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(stateDir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(image, rel), 0o700)
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(image, rel), data, 0o600)
	}); err != nil {
		t.Errorf("copy the crash image: %v", err)
	}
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
func countingAdapter(calls *int) *executionAdapter {
	adapter := &executionAdapter{}
	for range 4 {
		adapter.script(func(context.Context) (llm.Response, error) {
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
		messages  int
		state     SessionState
		// send runs the input; the default is a client's start.
		send func(*testing.T, *Session)
	}{
		"before the tool results": {
			round: toolRound(sayCall("c1", "the answer", end)), cut: recordedMessage("c1"),
			delivered: map[string]bool{"c1": true}, messages: 1, state: SessionIdle,
		},
		"before the completion": {
			round: toolRound(sayCall("c1", "the answer", end)), cut: recordedKind(schema.TurnToolResults),
			delivered: map[string]bool{"c1": true}, messages: 1, state: SessionIdle,
		},
		"after the completion": {
			round: toolRound(sayCall("c1", "the answer", end)), cut: recordedKind(schema.TurnCompletion),
			delivered: map[string]bool{"c1": true}, messages: 1, state: SessionIdle,
		},
		"after the completion, its message never settled": {
			round: toolRound(sayCall("c1", "the answer", end)), cut: recordedKind(schema.TurnCompletion),
			delivered: map[string]bool{"c1": true}, messages: 1, state: SessionIdle,
			send: func(t *testing.T, s *Session) {
				acceptStart(t, s, "cm-answered")
				store := s.clientMutations
				store.faults.BeforeEffectSnapshotRename = func() error {
					if store.state.PendingExecutions["cm-answered"].ExecutionState == "incorporated" {
						return syscall.ENOSPC
					}
					return nil
				}
			},
		},
		"the answer to a queued message": {
			round: toolRound(sayCall("c1", "the answer", end)), cut: recordedMessage("c1"),
			delivered: map[string]bool{"c1": true}, messages: 1, state: SessionIdle,
			send: func(t *testing.T, s *Session) {
				if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "cm-answered", Input: clientMutationInput("answer me", nil, nil)}); err != nil {
					t.Fatal(err)
				}
			},
		},
		"the answer to input no client owns": {
			round: toolRound(sayCall("c1", "the answer", end)), cut: recordedMessage("c1"),
			delivered: map[string]bool{"c1": true}, messages: 1, state: SessionIdle,
			send: func(t *testing.T, s *Session) {
				if _, err := s.ProcessInput(context.Background(), "answer me", nil); err != nil {
					t.Fatal(err)
				}
			},
		},
		"an answer that waits for the user": {
			round: toolRound(sayCall("c1", "which one?", ask)), cut: recordedMessage("c1"),
			delivered: map[string]bool{"c1": true}, messages: 1, state: SessionAwaiting,
		},
		"an answer beside a posted question": {
			round: toolRound(sayCall("c1", "the answer", end), askUserCall("c2", askUserArgsValid())), cut: recordedKind(schema.TurnToolResults),
			delivered: map[string]bool{"c1": true}, messages: 1, state: SessionAwaiting,
		},
		"progress and answer in one round": {
			round: toolRound(sayCall("c1", "nearly there", more), sayCall("c2", "the answer", end)), cut: recordedMessage("c2"),
			delivered: map[string]bool{"c1": true, "c2": true}, messages: 2, state: SessionIdle,
		},
		"a second answer recorded": {
			round: toolRound(sayCall("c1", "the answer", end), sayCall("c2", "another", end)), cut: recordedMessage("c2"),
			delivered: map[string]bool{"c1": true, "c2": false}, messages: 2, state: SessionIdle,
		},
		"a second answer never made": {
			round: toolRound(sayCall("c1", "the answer", end), sayCall("c2", "another", end)), cut: recordedMessage("c1"),
			delivered: map[string]bool{"c1": true}, unknown: []string{"c2"}, messages: 1, state: SessionIdle,
		},
		"a reply without a tool call": {
			round: bareReply, cut: recordedKind(schema.TurnAssistant), state: SessionIdle,
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, adapter := newExecutionSession(t)
			image := crashImageAt(t, s, tc.cut)
			adapter.script(tc.round)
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
			_, spans := entriesByTurn(turns)
			requireExecution(t, spans[turnID], schema.TurnCompleted)
			kinds := spanKinds(turns, turnID)
			if slices.Contains(kinds, schema.TurnReopen) {
				t.Errorf("the answered turn was reopened: %v", kinds)
			}
			messages := 0
			for _, kind := range kinds {
				if kind == schema.TurnCommunicate {
					messages++
				}
			}
			if messages != tc.messages {
				t.Errorf("the turn holds %d messages, want %d: %v", messages, tc.messages, kinds)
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
		for _, call := range assistantToolCalls(message) {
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
			adapter.script(toolRound(sayCall("c1", "the answer", schema.CommunicateNextSendAndEndTurn)))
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
			var healed atomic.Bool
			resumed := restoreExecutionSessionOn(t, image, id, model, func(s *Session) {
				refuseEntriesUntil(t, s, tc.refused, &healed)
			})
			answered := firstInputTurn(t, transcriptTurnsOf(t, resumed))
			if ends := completionsOf(transcriptTurnsOf(t, resumed), answered); len(ends) != 0 {
				t.Fatalf("setup: the refused recovery left the completions %v", ends)
			}
			requireNothingOwed(t, resumed)
			healed.Store(true)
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
			s.registerTool("crash_point", "", map[string]any{"type": "object"}, func(context.Context, any) (any, error) {
				tc.accept(t, s, cancel, ended)
				if tc.cut == nil {
					copyCrashImage(t, s.stateDir, image)
				}
				return "ok", nil
			})
			adapter.script(toolRound(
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
			if s := restored.clientMutations.snapshot(); len(s.PendingExecutions) != 0 || s.InterruptFence != nil {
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
		"an answer beside a question not yet posted":   {next: schema.CommunicateNextSendAndEndTurn, beside: []llm.ToolCallData{askUserCall("c2", askUserArgsValid())}, cut: recordedMessage("c1")},
		"a progress message":                           {next: schema.CommunicateNextSendAndContinue, cut: recordedMessage("c1")},
		"an answer a Stop hook was about to see":       {next: schema.CommunicateNextSendAndEndTurn, stopHook: true, cut: recordedMessage("c1")},
		"an answer a Stop hook had not yet decided on": {next: schema.CommunicateNextSendAndEndTurn, stopHook: true, cut: recordedKind(schema.TurnToolResults)},
	} {
		t.Run(name, func(t *testing.T) {
			adapter := &executionAdapter{}
			client := llm.NewClient()
			client.Register(adapter)
			cfg := SessionConfig{
				StateDir: t.TempDir(),
				testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}
			if tc.stopHook {
				cfg.PluginDirs = []string{hookPluginDirForEvent(t, string(plugin.HookStop), "true")}
			}
			s := newSession(t, withClient(client), withConfig(cfg))
			image := crashImageAt(t, s, tc.cut)
			adapter.script(toolRound(append([]llm.ToolCallData{sayCall("c1", "a message", tc.next)}, tc.beside...)...))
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

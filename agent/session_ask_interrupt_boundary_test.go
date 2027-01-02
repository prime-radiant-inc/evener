package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// TestAskUser_RejectedInterruptUsesDurableBoundary covers a clean rollback of
// the tool-results record that posted ask_user. The rejected interrupt marker
// must settle from the transcript, so neither the in-memory phantom result nor
// its ask_pending side effect can survive the boundary.
func TestAskUser_RejectedInterruptUsesDurableBoundary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	parentCtx, parentCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer parentCancel()
	turnCtx, cancelTurn := context.WithCancel(parentCtx)
	defer cancelTurn()

	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	cancelCall := llm.ToolCallData{ID: "cancel1", Name: "cancel_tool", Arguments: json.RawMessage(`{}`), Type: "function"}
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask, cancelCall) }))
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{StateDir: dir}))

	markerFailure := errors.New("interrupt marker rejected after clean rollback")
	toolResultsFailure := errors.New("tool results record rejected")
	var fs *environmentSyncFailureFS
	sess.registerTool("cancel_tool", "cancels after ask_user posts",
		map[string]any{"type": "object", "properties": map[string]any{}},
		func(context.Context, any) (any, error) {
			fs.mu.Lock()
			fs.writeFailure = toolResultsFailure
			fs.failure = markerFailure
			fs.mu.Unlock()
			cancelTurn()
			return "canceling", nil
		})
	fs = attachEnvironmentFailureFS(t, sess)

	_, processErr := sess.ProcessInput(turnCtx, "which db should we use?", nil)
	if !errors.Is(processErr, context.Canceled) || !errors.Is(processErr, markerFailure) {
		t.Fatalf("ProcessInput error = %v, want cancellation and rejected marker", processErr)
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("live ask pending count after rejected marker = %d, want 0", got)
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("live state after rejected marker = %q, want %q", got, SessionIdle)
	}

	meta := sess.Meta()
	sess.Close()
	restored := restoreAskSession(t, meta, dir)
	if got := restored.askPendingCount(); got != 0 {
		t.Fatalf("restored ask pending count = %d, want 0", got)
	}
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state = %q, want %q", got, SessionIdle)
	}
}

// TestFoldTail_CanceledAskPairRidingTailDoesNotResurrectAfterRestore pins the
// #2057 review's Medium, confirmed by this test before the fix: a canceled
// ask round records its pairs after a mid-flight fold's snapshot, and its
// tool-results write fails cleanly. recordTurn used to keep that pair in
// persistedAppendLog, so the released fold's rewrite tail re-appended the
// persisted pair after its markers — including ask_user's non-error posted
// ack — and a cold restore resurrected the canceled ask as pending (the
// live/restore divergence the boundary work exists to eliminate). recordTurn
// now drops a pair whose write recorded nothing, so the rewrite tail carries
// only the round's successfully recorded pairs, and the restore stays idle.
func TestFoldTail_CanceledAskPairRidingTailDoesNotResurrectAfterRestore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	parentCtx, parentCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer parentCancel()

	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	proceed := make(chan struct{})
	var proceedOnce sync.Once
	closeProceed := func() { proceedOnce.Do(func() { close(proceed) }) }
	// compactDone stays nil until the fold goroutine launches, so the
	// teardown below skips the wait for a worker that was never started.
	var compactDone chan struct{}

	// The parked summarizer response holds the fold between its snapshot and
	// its publication until the canceled round's records are in place.
	entered := make(chan struct{})
	var summaryCalls atomic.Int32
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	c.Register(&agenttest.ScriptedAdapter{Provider: "fold-tail-cheap", Responder: func(llm.Request) llm.Response {
		if summaryCalls.Add(1) == 1 {
			close(entered)
			<-proceed
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}})
	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "fold-tail-cheap/model")
	sess, err := NewSession(c, profile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	// Ordered teardown, registered after the Close defer so LIFO runs it
	// first: the fold parks inside the scripted summarizer at <-proceed,
	// and a t.Fatal taken while it is parked must release it and let the
	// fold goroutine finish before the deferred Close tears the session
	// down around it. The parked summarizer holds no locks (unlike the
	// tombstone test's parked write), so this is goroutine hygiene rather
	// than deadlock prevention.
	defer func() {
		closeProceed()
		if compactDone != nil {
			<-compactDone
		}
	}()

	seedNumberedSessionHistory(t, sess, 12) // > PreserveRecentTurns(6): forces an actual fold

	compactErr := make(chan error, 1)
	compactDone = make(chan struct{})
	go func() {
		defer close(compactDone)
		compactErr <- sess.Compact(parentCtx) // parks inside the summarizer, past its snapshot
	}()
	select {
	case <-entered: // the fold is mid-flight; nothing is locked
	case <-parentCtx.Done():
		t.Fatal("the fold never reached its parked summarizer")
	}

	// The canceled ask round's records, all appended after the fold's
	// snapshot: the round's opening user input and assistant ask turn (their
	// writes succeed), then the canceled tool-results pair whose durable
	// write fails cleanly. recordTurn keeps that pair in the pair log, which
	// is exactly the state the review claims a stale fold re-appends.
	userTurn := schema.NewTurn(schema.TurnUserInput, llm.User("which db should we use?"))
	sess.recordTurn(userTurn, userTurn)
	assistantTurn := schema.NewTurn(schema.TurnAssistant, llm.Message{
		Role:    llm.RoleAssistant,
		Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &ask}},
	})
	sess.recordTurn(assistantTurn, assistantTurn)

	toolResultsFailure := errors.New("tool results record rejected")
	fs := attachEnvironmentFailureFS(t, sess)
	fs.mu.Lock()
	fs.writeFailure = toolResultsFailure
	fs.mu.Unlock()
	askAck := tool.ExecResult{ToolName: "ask_user", CallID: "ask1", Output: "posted", FullOutput: "posted"}
	sess.appendCanceledToolResults([]llm.ToolCallData{ask}, []tool.ExecResult{askAck}, context.Canceled)

	closeProceed()
	if err := <-compactErr; err != nil {
		t.Fatalf("Compact: %v", err)
	}

	// Setup checks: the tail still carries the round's successfully recorded
	// pairs (the ask call rides with the assistant turn), but ask_user's
	// posted ack must NOT ride -- a canceled pair whose write recorded
	// nothing cannot re-enter the durable transcript through the rewrite.
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(sess.stateDir, sess.id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	resumed := ResumeHistory(data.Entries)
	if !resumedHistoryCarriesAsk(resumed, "ask1") {
		t.Fatal("test setup: the assistant ask turn is missing from the post-marker resumed history -- the rewrite tail stopped carrying recorded pairs")
	}
	if resumedHistoryCarriesPostedAskResult(resumed, "ask1") {
		t.Fatal("ask_user's canceled ack rode the rewrite tail: the failed results pair re-entered the durable transcript after the fold markers")
	}

	meta := sess.Meta()
	sess.Close()
	restored := restoreAskSession(t, meta, dir)
	if got := restored.askPendingCount(); got != 0 {
		t.Fatalf("restored ask pending count after fold tail = %d, want 0 (the canceled pair resurrected through the rewrite tail)", got)
	}
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state after fold tail = %q, want %q", got, SessionIdle)
	}
}

// TestFoldTail_FailedPairTombstoneKeepsSnapshotPositions pins the High the
// local review raised against a removal-based fix: a fold can snapshot the
// pair log while a recordTurn write is still in flight, because the write runs
// with s.mu released. If a failing write REMOVED its pair, every later pair
// would shift into the dropped position, and a fold holding that snapshot
// would slice a successfully recorded turn out of its rewrite tail -- that
// turn's only post-marker representation, silently lost on restart. The
// tombstone holds the position instead and the publication filters it, so a
// pair recorded after the failed one still rides the tail of a fold
// snapshotted mid-write.
func TestFoldTail_FailedPairTombstoneKeepsSnapshotPositions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	parentCtx, parentCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer parentCancel()

	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var proceedOnce sync.Once
	closeProceed := func() { proceedOnce.Do(func() { close(proceed) }) }
	writeFailed := make(chan struct{})
	resumeWrite := make(chan struct{})
	var resumeOnce sync.Once
	resumeTheWrite := func() { resumeOnce.Do(func() { close(resumeWrite) }) }
	// resultsDone and compactDone stay nil until their worker goroutines
	// launch, so the teardown below skips the wait for a worker that was
	// never started.
	var resultsDone, compactDone chan struct{}
	var summaryCalls atomic.Int32
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	c.Register(&agenttest.ScriptedAdapter{Provider: "fold-tail-cheap", Responder: func(llm.Request) llm.Response {
		if summaryCalls.Add(1) == 1 {
			close(entered)
			<-proceed
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}})
	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "fold-tail-cheap/model")
	sess, err := NewSession(c, profile, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	// Ordered teardown, registered after the Close defer so LIFO runs it
	// first: the canceled-results goroutine parks holding attentionMu, and
	// sess.Close cannot take that lock until resumeWrite is closed. A
	// t.Cleanup release would run only after the defers -- on any t.Fatal
	// taken while the write is parked, the deferred Close would wait forever
	// and the 30-second guard could never fire.
	defer func() {
		closeProceed()
		resumeTheWrite()
		if resultsDone != nil {
			<-resultsDone
		}
		if compactDone != nil {
			<-compactDone
		}
	}()
	seedNumberedSessionHistory(t, sess, 12)

	userTurn := schema.NewTurn(schema.TurnUserInput, llm.User("which db should we use?"))
	sess.recordTurn(userTurn, userTurn)
	assistantTurn := schema.NewTurn(schema.TurnAssistant, llm.Message{
		Role:    llm.RoleAssistant,
		Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &ask}},
	})
	sess.recordTurn(assistantTurn, assistantTurn)

	// The canceled results record parks inside its failed write -- s.mu
	// released, attentionMu held -- which is exactly where a fold's snapshot
	// can observe the logged pair mid-write.
	toolResultsFailure := errors.New("tool results record rejected")
	fs := attachEnvironmentFailureFS(t, sess)
	fs.mu.Lock()
	fs.writeFailure = toolResultsFailure
	fs.onWriteFailure = func() {
		close(writeFailed)
		<-resumeWrite
	}
	fs.mu.Unlock()
	resultsDone = make(chan struct{})
	askAck := tool.ExecResult{ToolName: "ask_user", CallID: "ask1", Output: "posted", FullOutput: "posted"}
	go func() {
		defer close(resultsDone)
		sess.appendCanceledToolResults([]llm.ToolCallData{ask}, []tool.ExecResult{askAck}, context.Canceled)
	}()
	select {
	case <-writeFailed:
	case <-parentCtx.Done():
		t.Fatal("the canceled results write never reached its failure hook")
	}

	// The fold snapshots now: the pair log holds the user, assistant, and
	// mid-write results pairs, so this snapshot's rewrite boundary is that
	// results pair's position.
	compactErr := make(chan error, 1)
	compactDone = make(chan struct{})
	go func() {
		defer close(compactDone)
		compactErr <- sess.Compact(parentCtx)
	}()
	select {
	case <-entered:
	case <-parentCtx.Done():
		t.Fatal("the fold never reached its parked summarizer")
	}

	// Release the write: it fails cleanly, the results pair becomes a
	// tombstone in place, and a successful pair then logs after it.
	resumeTheWrite()
	<-resultsDone
	recoveryTurn := schema.NewTurn(schema.TurnUserInput, llm.User("recovery after failed write"))
	sess.recordTurn(recoveryTurn, recoveryTurn)

	closeProceed()
	if err := <-compactErr; err != nil {
		t.Fatalf("Compact: %v", err)
	}

	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(sess.stateDir, sess.id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	resumed := ResumeHistory(data.Entries)
	if indexOfTurnText(resumed, "recovery after failed write") < 0 {
		t.Fatal("the pair recorded after the failed one is missing from the post-marker resumed history: its position shifted below the mid-write snapshot's rewrite boundary")
	}
	if resumedHistoryCarriesPostedAskResult(resumed, "ask1") {
		t.Fatal("ask_user's canceled ack rode the rewrite tail: the failed results pair re-entered the durable transcript after the fold markers")
	}

	meta := sess.Meta()
	sess.Close()
	restored := restoreAskSession(t, meta, dir)
	if got := restored.askPendingCount(); got != 0 {
		t.Fatalf("restored ask pending count after fold tail = %d, want 0", got)
	}
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state after fold tail = %q, want %q", got, SessionIdle)
	}
}

// resumedHistoryCarriesPostedAskResult reports whether any turn in the
// resumed history carries a completed, non-error tool RESULT for the given
// call ID. Resume-time orphan repair splices an all-error placeholder for a
// call with no results, which is fine: the derivation rules skip those.
func resumedHistoryCarriesPostedAskResult(turns []schema.Turn, callID string) bool {
	for _, turn := range turns {
		for _, part := range turn.Message.Content {
			if part.ToolResult != nil && part.ToolResult.ToolCallID == callID && !part.ToolResult.IsError {
				return true
			}
		}
	}
	return false
}

// resumedHistoryCarriesAsk reports whether any turn in the resumed history
// still carries the ask_user tool call or its result for the given call ID.
func resumedHistoryCarriesAsk(turns []schema.Turn, callID string) bool {
	for _, turn := range turns {
		for _, part := range turn.Message.Content {
			if part.ToolCall != nil && part.ToolCall.ID == callID {
				return true
			}
			if part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				return true
			}
		}
	}
	return false
}

func seedAskNoteProvenance(t *testing.T, sess *Session, noteID string) {
	t.Helper()
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		req := testClientMutationRequest(t, mutationstore.MethodNotesHumanSet, noteID, struct{ Note string }{Note: "child note"})
		snapshot.Journal[noteID] = mutationstore.Record{
			ClientMutationID:  req.ClientMutationID,
			Method:            req.Method,
			Payload:           req.Payload,
			PayloadHash:       req.PayloadHash,
			OperationState:    mutationstore.OperationTerminal,
			ExecutionState:    "incorporated",
			ProjectionState:   appwire.MutationProjectionReflected,
			AttemptGeneration: 1,
		}
		return nil
	}); err != nil {
		t.Fatalf("seed note provenance: %v", err)
	}
}

func writeTranscriptTurns(t *testing.T, sess *Session, turns []schema.Turn) {
	t.Helper()
	for _, turn := range turns {
		if err := sess.writeTranscript(turn); err != nil {
			t.Fatalf("write transcript turn %s: %v", turn.Kind, err)
		}
	}
}

// TestRestoredFailureBoundaryPublishesBeforeDoorRelease pins the ordering that
// keeps a concurrent compaction from landing between transcript restoration and
// the live state transition. The hook runs after both state and askPending have
// been published; attentionMu must still exclude a competing transcript writer.
func TestRestoredFailureBoundaryPublishesBeforeDoorRelease(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	defer sess.Close()

	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.mu.Unlock()

	checked := false
	sess.cfg.testOnly.beforeRestoredFailureBoundaryDoorRelease = func() {
		checked = true
		if got := sess.State(); got != SessionIdle {
			t.Fatalf("published state = %q, want %q before attentionMu release", got, SessionIdle)
		}
		if sess.attentionMu.TryLock() {
			sess.attentionMu.Unlock()
			t.Fatal("attentionMu was available before restored state publication door release")
		}
	}

	sess.finishProcessingAtRestoredFailureBoundary(context.Background())
	if !checked {
		t.Fatal("restored failure boundary release hook did not run")
	}
}

// TestRestoredFailureBoundaryMapsCompactedForkDivergence exercises the same
// post-compaction coordinate mapping used by restore. A child forked after the
// inherited prefix can compact before its own pending ask is interrupted; the
// raw fork index is then larger than the resumed history and must not hide the
// child's journal provenance for a legacy human-note steer.
func TestRestoredFailureBoundaryMapsCompactedForkDivergence(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	defer sess.Close()

	const noteID = "cm-compacted-fork-note"
	seedAskNoteProvenance(t, sess, noteID)

	ask := agenttest.AskUserCall("ask-compacted", agenttest.AskUserArgsValid())
	turns := make([]schema.Turn, 0, 15)
	for range 10 {
		turns = append(turns, schema.NewTurn(schema.TurnSystem, llm.User("inherited context")))
	}
	turns = append(turns,
		schema.NewTurn(schema.TurnSummary, llm.User("compacted context")),
		schema.NewTurn(schema.TurnUserInput, llm.User("which datastore?")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &ask}},
		}),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("ask-compacted", "ask_user", "ack", false)),
	)
	note := schema.NewTurn(schema.TurnSteering, llm.User("updated the project note"))
	note.SteeringSource = events.SteeringSourceUser
	note.ClientMutationID = noteID
	turns = append(turns, note)
	writeTranscriptTurns(t, sess, turns)

	// Ten inherited entries precede the marker, so the full-transcript fork
	// boundary is 11 while the resumed history starts at entry 10.
	sess.fork.divergence = 11
	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.mu.Unlock()

	sess.finishProcessingAtRestoredFailureBoundary(context.Background())
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pending asks after compacted fork restore = %d, want 1", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state after compacted fork restore = %q, want %q", got, SessionAwaiting)
	}
}

// TestRestoredFailureBoundaryShiftsDivergencePastRepairs is the one shape
// that exercises the repair-insertion shift in the door's divergence
// mapping: a compacted forked child whose inherited prefix contains an
// orphaned tool call. Repair splices an all-error synthetic right after
// the orphan, so the raw resumed boundary must shift past the insertion
// or the synthetic lands child-side and the boundary no longer splits
// inherited from child-owned turns where journal provenance expects it.
func TestRestoredFailureBoundaryShiftsDivergencePastRepairs(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	defer sess.Close()

	const noteID = "cm-repair-shift-note"
	seedAskNoteProvenance(t, sess, noteID)

	ask := agenttest.AskUserCall("ask-child", agenttest.AskUserArgsValid())
	orphan := llm.ToolCallData{ID: "orphan-read", Name: "read_notes", Arguments: json.RawMessage(`{}`), Type: "function"}
	note := schema.NewTurn(schema.TurnSteering, llm.User("updated the project note"))
	note.SteeringSource = events.SteeringSourceUser
	note.ClientMutationID = noteID
	turns := make([]schema.Turn, 0, 20)
	for range 10 {
		turns = append(turns, schema.NewTurn(schema.TurnSystem, llm.User("inherited context")))
	}
	turns = append(turns,
		schema.NewTurn(schema.TurnSummary, llm.User("compacted context")),
		schema.NewTurn(schema.TurnUserInput, llm.User("which datastore?")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &orphan}},
		}),
		schema.NewTurn(schema.TurnUserInput, llm.User("inherited follow-up")),
		note,
		schema.NewTurn(schema.TurnUserInput, llm.User("child question")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &ask}},
		}),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("ask-child", "ask_user", "ack", false)),
	)
	writeTranscriptTurns(t, sess, turns)

	// The first child-owned turn is the note at full-transcript index 14;
	// repair inserts the orphan's synthetic at resumed index 3, so the raw
	// resumed boundary (4) must shift past the insertion to 5: the boundary
	// stays aligned with the post-repair history's geometry — the synthetic
	// lands inherited-side, the note and the child's ask round child-side —
	// which is what journal provenance consumers of the boundary expect.
	// This test's state/pending assertions are themselves invariant to the
	// shift (real turns move with the boundary; the all-error synthetic is
	// inert in the derivations — red-checked by disabling the shift); the
	// shift's observable is pinned by
	// TestRestoredFailureBoundaryDivergenceShiftDecidesSteerProvenance.
	sess.fork.divergence = 14
	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.mu.Unlock()

	sess.finishProcessingAtRestoredFailureBoundary(context.Background())
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pending asks after repair-shifted fork restore = %d, want 1", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state after repair-shifted fork restore = %q, want %q", got, SessionAwaiting)
	}
}

// TestRestoredFailureBoundaryDivergenceShiftDecidesSteerProvenance pins the
// observable the repair-insertion shift exists for: an inherited steering
// turn carrying a client mutation ID that also exists in the child's
// journal must stay on the inherited side of the boundary, where the
// provenance scan cannot consult the child's journal (a child mutation may
// reuse a parent's ID). The kindless steer looks like a human-note carrier
// through the child's journal record but is an ordinary user steer by its
// text, so the two classifications disagree on whether it answers an
// earlier still-pending ask: inherited it resolves the boundary (the
// parent's steer answered the parent's ask, so only the child's own ask
// stays pending); misclassified child-side it masquerades as a
// non-resolving carrier and the inherited ask wrongly survives. The repair
// insertion before the steer is what moves the boundary past it — without
// the shift the steer falls child-side and this test fails with
// pending = 2.
func TestRestoredFailureBoundaryDivergenceShiftDecidesSteerProvenance(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	defer sess.Close()

	// The child's journal carries a notes/human/set record under the same
	// client mutation ID the inherited steer references.
	const noteID = "cm-shared-note-id"
	seedAskNoteProvenance(t, sess, noteID)

	inheritedAsk := agenttest.AskUserCall("ask-inherited", agenttest.AskUserArgsValid())
	childAsk := agenttest.AskUserCall("ask-child", agenttest.AskUserArgsValid())
	orphan := llm.ToolCallData{ID: "orphan-read", Name: "read_notes", Arguments: json.RawMessage(`{}`), Type: "function"}
	// The kindless inherited steer: child-side it reads as a human-note
	// carrier through the journal record; inherited its ordinary user text
	// resolves the boundary.
	inheritedSteer := schema.NewTurn(schema.TurnSteering, llm.User("Postgres, let's use it"))
	inheritedSteer.SteeringSource = events.SteeringSourceUser
	inheritedSteer.ClientMutationID = noteID
	// The child's own round is a non-resolving human-note carrier, so the
	// scan walks past it to the inherited steer before anything resolves.
	childSteer := schema.NewTurn(schema.TurnSteering, llm.User("updated the project note"))
	childSteer.SteeringSource = events.SteeringSourceUser
	childSteer.SteeringKind = events.SteeringKindHumanNote
	turns := make([]schema.Turn, 0, 20)
	for range 10 {
		turns = append(turns, schema.NewTurn(schema.TurnSystem, llm.User("inherited context")))
	}
	turns = append(turns,
		schema.NewTurn(schema.TurnSummary, llm.User("compacted context")),
		schema.NewTurn(schema.TurnUserInput, llm.User("which datastore?")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &orphan}},
		}),
		schema.NewTurn(schema.TurnUserInput, llm.User("which queue?")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &inheritedAsk}},
		}),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("ask-inherited", "ask_user", "ack", false)),
		inheritedSteer,
		// Bookkeeping after the steer: steeringOriginBoundary treats the
		// turn at divergence-1 as child-side, so the steer must not be the
		// last turn before the fork point — a system turn absorbs that
		// position without resolving anything on either side of the scan.
		schema.NewTurn(schema.TurnSystem, llm.User("inherited bookkeeping")),
		childSteer,
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &childAsk}},
		}),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("ask-child", "ask_user", "ack", false)),
	)
	writeTranscriptTurns(t, sess, turns)

	// The first child-owned turn is the child's carrier steer at
	// full-transcript index 18; repair inserts the orphan's synthetic at
	// resumed index 3, so the raw resumed boundary (8) must shift to 9 to
	// keep the inherited steer at 7 on the inherited side, where the scan
	// consults no journal and its ordinary user text resolves the
	// boundary.
	sess.fork.divergence = 18
	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.mu.Unlock()

	sess.finishProcessingAtRestoredFailureBoundary(context.Background())
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pending asks after steer-provenance boundary = %d, want 1 (the child's own ask; the inherited steer answered the parent's)", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state after steer-provenance boundary = %q, want %q", got, SessionAwaiting)
	}
}

// TestRestoredFailureBoundaryWarnsOnUnparseablePendingAsk pins the live
// boundary's malformed-ask diagnostic: the door derives pending from the
// transcript exactly as restore does, and an ask round whose questions
// cannot parse leaves the pending-ask holds inert. Restore warns about
// that (session_restore.go), so the interrupt-rejection path must warn too.
func TestRestoredFailureBoundaryWarnsOnUnparseablePendingAsk(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	defer sess.Close()

	// Durable arguments that fail parseAskQuestions's validation: two
	// recommended options in one question is an all-or-nothing violation,
	// so questionsFromAskCalls skips the call ("rebuild what parses") and
	// the round is recognized as pending while none of its questions parse.
	mangled := llm.ToolCallData{ID: "ask-mangled", Name: "ask_user", Arguments: json.RawMessage(`{"questions":[{"header":"H","question":"Q?","options":[{"label":"A","recommended":true},{"label":"B","recommended":true}]}]}`), Type: "function"}
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("which datastore?")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &mangled}},
		}),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("ask-mangled", "ask_user", "ack", false)),
	}
	collected := make(chan []string, 1)
	go func() {
		var msgs []string
		for ev := range sess.Events() {
			if ev.Kind != events.EventWarning {
				continue
			}
			if data, ok := ev.Data.(events.WarningData); ok {
				msgs = append(msgs, data.Message)
			}
		}
		collected <- msgs
	}()
	for _, turn := range turns {
		if err := sess.writeTranscript(turn); err != nil {
			t.Fatalf("write transcript turn %s: %v", turn.Kind, err)
		}
	}
	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.mu.Unlock()

	sess.finishProcessingAtRestoredFailureBoundary(context.Background())
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("unparseable ask round left pending asks = %d, want 0", got)
	}
	// A no-op boundary (already settled; the session is no longer
	// Processing) must not repeat the warning: the live pending set was
	// left untouched, so the holds still apply and a second warning would
	// be false.
	sess.finishProcessingAtRestoredFailureBoundary(context.Background())
	sess.Close()
	msgs := <-collected
	count := 0
	for _, msg := range msgs {
		if strings.HasPrefix(msg, "interrupt boundary: found a pending ask_user round") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("interrupt-boundary warning count = %d, want exactly 1 (one real settlement, one silent no-op)", count)
	}
}

// --- Task 8: restore re-derivation (spec §5.4, §6) ---
//
// A restarted daemon has no live Session to ask; RestoreSessionFromMetaWithConfig
// must re-derive SessionAwaiting from the restored transcript's tail instead
// of the constructor's blanket idle default. These tests drive a REAL ask
// through the same scripted-adapter harness as the boundary tests above,
// close the session (flushing the transcript to disk), and restore from the
// persisted meta + transcript file — the actual production path — except for
// the interrupted-ask variant, which by definition has no live round to drive
// (the crash happens before the ack is ever recorded) and so writes its
// transcript tail directly.

// newAskRestoreClient builds a fresh client for a restore call, deliberately
// decoupled from the original session's scripted adapter. Restoring issues no
// model call on its own (construction alone never calls Complete); a separate
// client just keeps that assumption from becoming load-bearing by accident.
func newAskRestoreClient() *llm.Client {
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	return c
}

// TestAskUser_RestoreRederivesAwaitingAcrossTrailingSteering covers spec §6's
// carve-out: a steering turn trailing the ask's ack (e.g. a task-inactive
// reminder injected before the round-boundary check runs — injectPostToolSteering
// running before deliverIfCommunicated) does not resolve the question; the
// tail scan must see past it to the ack underneath. Built directly via
// appendTurn rather than through the live drained-steer/hook path: the scan
// only inspects transcript shape, so a hand-appended TurnSteering turn
// exercises exactly the shape the live machinery would have produced, without
// coupling this test to which mechanism produces it.
func TestAskUser_RestoreRederivesAwaitingAcrossTrailingSteering(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, dir := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	runAskRound(t, sess)
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("pre-restore state = %q, want %q (test setup broken)", got, SessionAwaiting)
	}
	sess.appendTurn(schema.TurnSteering, llm.User("reminder: the user has not answered yet"))

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state = %q, want %q (a trailing steering turn must not resolve the pending ask)", got, SessionAwaiting)
	}
}

// streamAskUserThenFinish scripts a round that posts one ask_user call and
// ends its turn on it — the streaming-adapter shape of agenttest.ToolCallResponse(ask),
// for a scriptedStreamAdapter script map.
func streamAskUserThenFinish(ask llm.ToolCallData) func(*llm.ChanStream) {
	return func(st *llm.ChanStream) {
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: ask.ID, Name: ask.Name, Type: "function"}})
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallDelta, ToolCall: &llm.ToolCallData{ID: ask.ID, Arguments: ask.Arguments}})
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &ask})
		finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
		st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
	}
}

// TestAskUser_RestoreResolvesAcrossInterrupt covers the interrupt half of the
// boundary turnResolvesAskBoundary enforces on the server
// (agent/session_lifecycle.go: the interrupt path calls clearAskPending
// directly and appends a steering turn carrying SteeringKindInterrupted). The
// restore-side derivation must reach the identical answer the live path
// already produced, or a restored session reports a stale askPending on the
// wire that no client-side logic corrects — the client trusts the wire's
// flag rather than re-deriving this boundary itself. Driven through two real
// ProcessInput rounds on a scripted STREAMING adapter (a plain fakeAdapter.Complete never
// returns an error, so it cannot produce a genuine cancellation): round one
// posts and acks ask_user; round two's own model call is cancelled
// mid-stream, the same way TestSettlement_InterruptWithNoSalvagePersistsNothing
// drives a real interrupted round.
func TestAskUser_RestoreResolvesAcrossInterrupt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	round := 0
	c := llm.NewClient()
	c.Register(&scriptedStreamAdapter{
		provider: "openai",
		script: map[string]func(*llm.ChanStream){
			"gpt-5.2": func(st *llm.ChanStream) {
				round++
				if round == 1 {
					streamAskUserThenFinish(ask)(st)
					return
				}
				// Round two: the user's follow-up round is interrupted before
				// the model produces anything — the same shape
				// TestSettlement_InterruptWithNoSalvagePersistsNothing scripts.
				st.Send(llm.StreamEvent{Type: llm.StreamEventReasoningDelta, ReasoningDelta: "weighing options"})
				cancel()
				st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: context.Canceled})
			},
		},
	})
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))

	if _, err := sess.ProcessInput(context.Background(), "which db should we use?", nil); err != nil {
		t.Fatalf("first ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-interrupt pending count = %d, want 1 (test setup broken)", got)
	}
	if _, err := sess.ProcessInput(ctx, "actually, hold on", nil); err == nil {
		t.Fatal("second ProcessInput returned nil, want the mid-stream cancellation")
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("live pending count after the interrupt = %d, want 0", got)
	}

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if len(restored.questions.Questions()) != 0 {
		t.Fatalf("restored askPending = %+v, want empty (an interrupt resolves the pending ask)", restored.questions.Questions())
	}
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state = %q, want %q (admission.DeriveRestoredState and deriveRestoredAskPending must agree on this boundary)", got, SessionIdle)
	}
}

// TestAskUser_RestoreResolvesAcrossInterruptSameRound covers the interrupt
// clause's other half: an interrupt whose transcript tail has no TurnUserInput
// anywhere near it, because the cancellation lands in the SAME round that
// posted and acked ask_user (the trigger_cancel idiom
// TestAskUser_InterruptedTurnEndsIdle uses), not a later round entered by a
// fresh ProcessInput. Without turnResolvesAskBoundary's SteeringKindInterrupted
// clause, the backward scan would skip the interrupt marker as non-decisive
// bookkeeping and land on the turn immediately before it — the TurnToolResults
// carrying ask1's own completed, non-error ack — and re-derive the session as
// awaiting with ask1 still pending: the "interrupted ack-less ask" spec §6
// forbids.
func TestAskUser_RestoreResolvesAcrossInterruptSameRound(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	parentCtx, parentCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer parentCancel()
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	triggerCancel := llm.ToolCallData{ID: "cancel1", Name: "trigger_cancel", Arguments: json.RawMessage(`{}`), Type: "function"}
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask, triggerCancel) }, func(req llm.Request) llm.Response {
		t.Fatalf("should not reach a second LLM call: an interrupted turn must not continue")
		return llm.Response{}
	}))
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))
	sess.registerTool("trigger_cancel", "cancels the test's ProcessInput context mid-round, after ask_user has already posted",
		map[string]any{"type": "object", "properties": map[string]any{}},
		func(context.Context, any) (any, error) {
			cancel()
			return "canceling", nil
		})

	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ProcessInput err = %v, want context.Canceled (interrupt semantics)", err)
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("live pending count after the interrupt = %d, want 0", got)
	}

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if len(restored.questions.Questions()) != 0 {
		t.Fatalf("restored askPending = %+v, want empty (an interrupt resolves the pending ask even mid-round)", restored.questions.Questions())
	}
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state = %q, want %q (the interrupt marker must be decisive before the scan ever reaches ask1's own ack)", got, SessionIdle)
	}
}

// TestAskUser_InterruptMarkerWriteFailurePreservesBoundary keeps an existing
// ask_user question pending when an already-canceled input reaches the
// interrupt marker but the marker cannot be recorded. The queued input proves
// the failed marker does not open the autonomous drain, while restore proves
// the live boundary and the transcript-derived boundary agree.
func TestAskUser_InterruptMarkerWriteFailurePreservesBoundary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	parentCtx, parentCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer parentCancel()

	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	c := llm.NewClient()
	modelCalls := 0
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		modelCalls++
		return agenttest.ToolCallResponse(ask)
	}, func(req llm.Request) llm.Response {
		t.Fatalf("should not reach a second LLM call after an unrecorded interrupt marker")
		return llm.Response{}
	}))
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{StateDir: dir}))

	if _, err := sess.ProcessInput(parentCtx, "which db should we use?", nil); err != nil {
		t.Fatalf("initial ask ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pending count before already-canceled input = %d, want 1", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state before already-canceled input = %q, want %q", got, SessionAwaiting)
	}
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "queued-behind-unrecorded-interrupt",
		Input:            []appwire.InputItem{{Type: "text", Text: "wait for the pending answer"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("queue depth before already-canceled input = %d, want 1", got)
	}
	drainPendingEvents(sess)

	// Use the real transcript file and arm the fault only after ask_user's
	// successful tool-results turn has been persisted. A cleanly rolled-back
	// marker write is not a retained record, so the marker must not be announced
	// or adopted.
	fs := attachEnvironmentFailureFS(t, sess)
	markerFaultHit := false
	markerFailure := errors.New("injected interrupt marker write failure")
	fs.mu.Lock()
	fs.failure = markerFailure
	fs.onFailure = func() { markerFaultHit = true }
	fs.mu.Unlock()
	turnCtx, cancel := context.WithCancel(parentCtx)
	cancel()
	processCtx := WithQueuedInputDrainOnInterrupt(turnCtx, parentCtx)

	_, err := sess.ProcessInput(processCtx, "which db should we use?", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ProcessInput err = %v, want context.Canceled", err)
	}
	if !markerFaultHit {
		t.Fatal("the injected filesystem failure did not reach the interrupt marker write")
	}
	if !errors.Is(err, markerFailure) {
		t.Fatalf("ProcessInput err = %v, want the interrupt marker write failure", err)
	}
	if modelCalls != 1 {
		t.Fatalf("model calls = %d, want 1 (failed marker must not drain queued input)", modelCalls)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live pending count after failed interrupt marker = %d, want 1", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("live state after failed interrupt marker = %q, want %q", got, SessionAwaiting)
	}
	if got := sess.WireState(); got != string(SessionAwaiting) {
		t.Fatalf("live wire state after failed interrupt marker = %q, want %q", got, SessionAwaiting)
	}
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("queue depth after failed interrupt marker = %d, want 1", got)
	}
	for _, turn := range sessionHistory(sess) {
		if turn.SteeringKind == events.SteeringKindInterrupted {
			t.Fatal("unrecorded interrupt marker appeared in live history")
		}
	}
	var terminalEvents int
	for _, ev := range drainPendingEvents(sess) {
		if ev.Kind == events.EventSessionEnd {
			data, ok := ev.Data.(events.SessionEndData)
			if !ok {
				t.Fatalf("session-end event data = %#v, want SessionEndData", ev.Data)
			}
			terminalEvents++
			if data.Reason == "interrupted" || data.Interrupted {
				t.Fatalf("failed interrupt marker emitted interrupted session end: %+v", data)
			}
			if data.Reason != "turn_failed" || data.State != string(SessionAwaiting) {
				t.Fatalf("failed interrupt marker session end = %+v, want turn_failed/Awaiting", data)
			}
		}
		if ev.Kind != events.EventSteeringInjected {
			continue
		}
		data, ok := ev.Data.(events.SteeringInjectedData)
		if ok && data.Kind == events.SteeringKindInterrupted {
			t.Fatal("unrecorded interrupt marker was announced to live subscribers")
		}
	}
	if terminalEvents != 1 {
		t.Fatalf("failed interrupt marker emitted %d session-end events, want exactly one turn_failed/Awaiting", terminalEvents)
	}

	meta := sess.Meta()
	sess.Close()
	restored := restoreAskSession(t, meta, dir)
	if got := restored.askPendingCount(); got != 1 {
		t.Fatalf("restored pending count = %d, want 1", got)
	}
	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state = %q, want %q", got, SessionAwaiting)
	}
	if got := restored.WireState(); got != string(SessionAwaiting) {
		t.Fatalf("restored wire state = %q, want %q", got, SessionAwaiting)
	}
	if got := restored.queueDepth(); got != 1 {
		t.Fatalf("restored queue depth = %d, want 1", got)
	}
	for _, turn := range sessionHistory(restored) {
		if turn.SteeringKind == events.SteeringKindInterrupted {
			t.Fatal("unrecorded interrupt marker appeared after restore")
		}
	}
}

// TestAskUser_FailedInterruptMarkerAfterAnsweredToolRoundMatchesRestore
// covers the marker rejection after a user reply has already cleared the
// in-memory ask set. The admitted reply runs a completed tool-results round,
// then cancellation reaches the marker with a clean rollback failure. Live
// settlement must rebuild the new durable question and its awaiting boundary,
// not restore the first question the user answered or publish the failed marker.
func TestAskUser_FailedInterruptMarkerAfterAnsweredToolRoundMatchesRestore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	loop := llm.ToolCallData{ID: "loop1", Name: "loop_tool", Arguments: json.RawMessage(`{}`), Type: "function"}
	trigger := llm.ToolCallData{ID: "cancel1", Name: "trigger_cancel", Arguments: json.RawMessage(`{}`), Type: "function"}
	reply := agenttest.AskUserCall("ask2", agenttest.AskUserArgsValid())
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(loop, reply, trigger) })
	c := llm.NewClient()
	c.Register(adapter)
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{StateDir: dir}))
	sess.registerTool("loop_tool", "returns a completed result", map[string]any{"type": "object"}, func(context.Context, any) (any, error) {
		return "ok", nil
	})
	sess.registerTool("trigger_cancel", "lets the post-tool hook cancel", map[string]any{"type": "object"}, func(context.Context, any) (any, error) {
		return "triggered", nil
	})

	initialCtx, initialCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer initialCancel()
	if _, err := sess.ProcessInput(initialCtx, "which db should we use?", nil); err != nil {
		t.Fatalf("initial ask ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("initial pending count = %d, want 1", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("initial state = %q, want %q", got, SessionAwaiting)
	}
	drainPendingEvents(sess)

	markerFailure := errors.New("answered-round interrupt marker sync failure")
	markerFaultHit := false
	replyCtx, cancelReply := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelReply()
	replyCtx = context.WithValue(replyCtx, sessionToolRoundHooksKey{}, sessionToolRoundHooks{
		beforeSteering: func() {
			// The new question's acknowledgement is durable. Clear the live
			// cache before injecting the marker failure so this exercises the
			// transcript rebuild rather than the generic pending-set rule.
			sess.mu.Lock()
			sess.questions.Replace(nil)
			sess.syncIdleBlockedLocked()
			sess.mu.Unlock()
			fs := attachEnvironmentFailureFS(t, sess)
			fs.mu.Lock()
			fs.failure = markerFailure
			fs.onFailure = func() { markerFaultHit = true }
			fs.mu.Unlock()
			cancelReply()
		},
	})

	_, processErr := sess.ProcessInput(replyCtx, "Postgres, thanks", nil)
	if !errors.Is(processErr, context.Canceled) {
		t.Fatalf("reply ProcessInput error = %v, want context.Canceled", processErr)
	}
	if !markerFaultHit {
		t.Fatal("injected filesystem failure did not reach the interrupt marker")
	}
	if !errors.Is(processErr, markerFailure) {
		t.Fatalf("reply ProcessInput error = %v, want the marker sync failure", processErr)
	}
	if got := len(adapter.Requests()); got != 2 {
		t.Fatalf("model requests = %d, want 2 (ask plus admitted reply tool round)", got)
	}
	if result, ok := findToolResultInHistory(sess.history, "loop1"); !ok || result.IsError {
		t.Fatalf("completed reply tool result = %+v, found=%v, want one non-error result", result, ok)
	}
	if pending := sess.questions.Questions(); len(pending) != 1 || pending[0].CallID != "ask2" {
		t.Fatalf("live pending questions = %+v, want only the second ask", pending)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("live state after failed marker = %q, want %q (match the durable completed tool round)", got, SessionAwaiting)
	}
	if got := sess.WireState(); got != string(SessionAwaiting) {
		t.Fatalf("live wire state after failed marker = %q, want %q", got, SessionAwaiting)
	}
	terminalEvents := 0
	for _, ev := range drainPendingEvents(sess) {
		if ev.Kind != events.EventSessionEnd {
			continue
		}
		data, ok := ev.Data.(events.SessionEndData)
		if !ok {
			t.Fatalf("session-end event data = %#v, want SessionEndData", ev.Data)
		}
		terminalEvents++
		if data.Reason != "turn_failed" || data.State != string(SessionAwaiting) || data.Interrupted {
			t.Fatalf("failed marker session-end = %+v, want turn_failed/awaiting without interruption", data)
		}
	}
	if terminalEvents != 1 {
		t.Fatalf("failed marker emitted %d session-end events, want exactly one", terminalEvents)
	}
	for _, turn := range sessionHistory(sess) {
		if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindInterrupted {
			t.Fatal("failed interrupt marker appeared in live history")
		}
	}

	meta := sess.Meta()
	sess.Close()
	restored := restoreAskSession(t, meta, dir)
	if pending := restored.questions.Questions(); len(pending) != 1 || pending[0].CallID != "ask2" {
		t.Fatalf("restored pending questions = %+v, want only the second ask", pending)
	}
	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state = %q, want %q (durable completed tool round)", got, SessionAwaiting)
	}
	if got := restored.WireState(); got != string(SessionAwaiting) {
		t.Fatalf("restored wire state = %q, want %q", got, SessionAwaiting)
	}
}

// TestAskUser_StreamedSalvageBeforeFailedInterruptMarkerPreservesBoundary
// covers a cancellation that has already streamed a partial response. The
// salvage explanation is recorded before the round loop's durable interrupt
// marker; when that marker is rejected, restore must treat the explanation as
// non-resolving and retain the pending ask exactly as the live session does.
func TestAskUser_StreamedSalvageBeforeFailedInterruptMarkerPreservesBoundary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	parentCtx, parentCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer parentCancel()
	turnCtx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	var fs *environmentSyncFailureFS
	markerFailure := errors.New("injected streamed interrupt marker write failure")
	markerFaultHit := false
	var rounds int
	a := &scriptedStreamAdapter{
		provider: "openai",
		script: map[string]func(*llm.ChanStream){
			"gpt-5.2": func(st *llm.ChanStream) {
				rounds++
				if rounds == 1 {
					streamAskUserThenFinish(ask)(st)
					return
				}
				fs.mu.Lock()
				// The carrier's durable steer has landed before this model
				// request. Let the cancellation salvage persistence settle,
				// then reject only the round loop's main interrupt marker.
				fs.syncsBeforeFailure = 2
				fs.failure = markerFailure
				fs.onFailure = func() { markerFaultHit = true }
				fs.mu.Unlock()
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "partial"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "partial", Delta: "draft before cancellation"})
				cancel()
				st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: context.Canceled})
			},
		},
	}
	c := llm.NewClient()
	c.Register(a)
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{StateDir: dir}))

	if _, err := sess.ProcessInput(parentCtx, "which db should we use?", nil); err != nil {
		t.Fatalf("initial ask ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pending count before streamed cancellation = %d, want 1", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state before streamed cancellation = %q, want %q", got, SessionAwaiting)
	}
	if _, err := sess.SetHumanNote("note-streamed-cancel", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}

	fs = attachEnvironmentFailureFS(t, sess)

	_, ran, processErr := sess.ProcessPendingUserInput(turnCtx, nil)
	if !ran {
		t.Fatalf("ProcessPendingUserInput ran=%v, want the human-note carrier to run", ran)
	}
	if !errors.Is(processErr, context.Canceled) {
		t.Fatalf("streamed cancellation err = %v, want context.Canceled", processErr)
	}
	if !markerFaultHit {
		t.Fatal("the injected filesystem failure did not reach the main interrupt marker")
	}
	if !errors.Is(processErr, markerFailure) {
		t.Fatalf("streamed cancellation err = %v, want the interrupt marker write failure", processErr)
	}
	if got := len(a.Requests()); got != 2 {
		t.Fatalf("streamed model requests = %d, want exactly 2", got)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live pending count after failed main marker = %d, want 1", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("live state after failed main marker = %q, want %q", got, SessionAwaiting)
	}
	if got := sess.WireState(); got != string(SessionAwaiting) {
		t.Fatalf("live wire state after failed main marker = %q, want %q", got, SessionAwaiting)
	}
	hist := sessionHistory(sess)
	salvageFound := false
	markerFound := false
	for _, turn := range hist {
		if turn.Kind != schema.TurnSteering {
			continue
		}
		if turn.SteeringKind == events.SteeringKindInterruptedSalvage && turn.Message.Text() == interruptSalvageSteering {
			salvageFound = true
		} else if turn.SteeringKind == events.SteeringKindInterrupted {
			markerFound = true
		}
	}
	if !salvageFound {
		t.Fatal("streamed cancellation did not persist its salvage explanation")
	}
	if markerFound {
		t.Fatal("failed main interrupt marker appeared in live history")
	}

	meta := sess.Meta()
	sess.Close()
	restored := restoreAskSession(t, meta, dir)
	if got := restored.askPendingCount(); got != 1 {
		t.Fatalf("restored pending count after failed main marker = %d, want 1", got)
	}
	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state after failed main marker = %q, want %q", got, SessionAwaiting)
	}
}

// TestAskUser_InterruptMarkerRetainedWriteIsAdopted covers the other durable
// pair outcome: the whole marker line remains after its first sync and rollback
// both fail, and the recovery barrier is also unavailable, so the owner adopts
// the ErrRetainedUnsynced record once.
func TestAskUser_InterruptMarkerRetainedWriteIsAdopted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	parentCtx, parentCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer parentCancel()
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	triggerCancel := llm.ToolCallData{ID: "cancel1", Name: "trigger_cancel", Arguments: json.RawMessage(`{}`), Type: "function"}
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask, triggerCancel) }))
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{StateDir: dir}))
	sess.registerTool("trigger_cancel", "cancels after ask_user posts",
		map[string]any{"type": "object", "properties": map[string]any{}},
		func(context.Context, any) (any, error) { return "cancel after the tool results are durable", nil })
	syncFailure := errors.New("retained interrupt marker sync failure")
	rollbackFailure := errors.New("retained interrupt marker rollback failure")
	durabilityFailure := errors.New("retained interrupt marker barrier failure")
	processCtx := context.WithValue(ctx, sessionToolRoundHooksKey{}, sessionToolRoundHooks{
		beforeSteering: func() {
			// Attach and arm only after ask_user's successful tool-results turn
			// has been persisted, so the injected outcome belongs to the marker.
			attachEnvironmentUnverifiableWrite(t, sess, syncFailure, rollbackFailure, durabilityFailure)
			cancel()
		},
	})

	_, processErr := sess.ProcessInput(processCtx, "which db should we use?", nil)
	if !errors.Is(processErr, context.Canceled) {
		t.Fatalf("ProcessInput err = %v, want context.Canceled", processErr)
	}
	for _, injected := range []error{syncFailure, rollbackFailure, durabilityFailure} {
		if errors.Is(processErr, injected) {
			t.Fatalf("retained marker was rejected instead of adopted: %v", processErr)
		}
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("live pending count after retained interrupt marker = %d, want 0", got)
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("live state after retained interrupt marker = %q, want %q", got, SessionIdle)
	}
	markerCount := 0
	for _, turn := range sessionHistory(sess) {
		if turn.SteeringKind == events.SteeringKindInterrupted {
			markerCount++
		}
	}
	if markerCount != 1 {
		t.Fatalf("live retained interrupt markers = %d, want exactly one", markerCount)
	}
	markerEventCount := 0
	durabilityWarning := false
	for _, ev := range drainPendingEvents(sess) {
		if data, ok := ev.Data.(events.SteeringInjectedData); ev.Kind == events.EventSteeringInjected && ok && data.Kind == events.SteeringKindInterrupted {
			markerEventCount++
		}
		if warning, ok := ev.Data.(events.WarningData); ev.Kind == events.EventWarning && ok && strings.Contains(warning.Message, durabilityFailure.Error()) {
			durabilityWarning = true
		}
	}
	if markerEventCount != 1 {
		t.Fatalf("live retained interrupted steering events = %d, want exactly one", markerEventCount)
	}
	if !durabilityWarning {
		t.Fatal("retained interrupt marker barrier failure was not surfaced as a warning")
	}

	meta := sess.Meta()
	sess.Close()
	restored := restoreAskSession(t, meta, dir)
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state after retained interrupt marker = %q, want %q", got, SessionIdle)
	}
	if got := restored.askPendingCount(); got != 0 {
		t.Fatalf("restored pending count after retained interrupt marker = %d, want 0", got)
	}
	restoredMarkerCount := 0
	for _, turn := range sessionHistory(restored) {
		if turn.SteeringKind == events.SteeringKindInterrupted {
			restoredMarkerCount++
		}
	}
	if restoredMarkerCount != 1 {
		t.Fatalf("restored retained interrupt markers = %d, want exactly one", restoredMarkerCount)
	}
}

// TestAskUser_RestoreResolvesAcrossUserSteer covers the accepted-user-steer
// half of the same boundary: a steer enters processOneInput as EntryUserInput,
// which clears pending questions unconditionally on entry. Driven through the real
// steering-carrier entry point (AcceptClientMutationSteer, claimSteeringCarrierTurn,
// acceptSteeringCarrierInput — the same production path
// session_notes_refine_test.go's TestNotificationWakeFirstRequestReflectsURLRemoval
// drives directly, and the one consumeSteeringMessage/appendSteeringTurn
// actually build the persisted TurnSteering(source=user) turn through), not a
// hand-built turn.
func TestAskUser_RestoreResolvesAcrossUserSteer(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, dir := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-steer pending count = %d, want 1 (test setup broken)", got)
	}

	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-1",
		Input:            clientMutationInput("focus on the tests", nil, nil),
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	turnID, ok := sess.claimSteeringCarrierTurn()
	if !ok {
		t.Fatalf("claimSteeringCarrierTurn refused a queued steer")
	}
	if err := sess.acceptSteeringCarrierInput(ctx, queuedClientMutationIdentity{ClientMutationID: "steer-1", StableTurnID: turnID, SteeringCarrier: true}); err != nil {
		t.Fatalf("acceptSteeringCarrierInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("live pending count after the accepted steer = %d, want 0", got)
	}

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if len(restored.questions.Questions()) != 0 {
		t.Fatalf("restored askPending = %+v, want empty (an accepted user steer resolves the pending ask)", restored.questions.Questions())
	}
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state = %q, want %q (admission.DeriveRestoredState and deriveRestoredAskPending must agree on this boundary)", got, SessionIdle)
	}
}

// TestAskUser_RestoreResolvesAcrossUserSteerFollowedBySameRoundDaemonReminder
// is the combined fixture #1946 asks for alongside the individual oracles:
// TestAskUser_RestoreResolvesAcrossUserSteer pins a resolving user steer
// alone, TestAskUser_RestoreRederivesAwaitingAcrossTrailingSteering pins a
// trailing reminder alone — this pins the two together, in one round. The
// steer is accepted through the real queue/claim/carrier path (so its turn
// and journal record are exactly what production writes), and the round it
// opens then carries a daemon task reminder (the same shape
// injectPostToolSteering appends via appendSteeringTurn: kind task-inactive, no
// user source) before a plain final response. On restore, the final
// response is a generic completion whose round-entry check
// (roundEntryResolvesAskBoundary) walks back and FIRST meets the reminder —
// non-resolving — so the completion cannot settle the boundary there; the
// scan must continue past the reminder and reach the user steer entry,
// which resolves it and keeps the older ask cleared. No production defect
// was found in this interaction; the fixture exists to pin it.
func TestAskUser_RestoreResolvesAcrossUserSteerFollowedBySameRoundDaemonReminder(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, dir := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-steer pending count = %d, want 1 (test setup broken)", got)
	}

	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-1",
		Input:            clientMutationInput("focus on the tests", nil, nil),
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	turnID, ok := sess.claimSteeringCarrierTurn()
	if !ok {
		t.Fatalf("claimSteeringCarrierTurn refused a queued steer")
	}
	if err := sess.acceptSteeringCarrierInput(ctx, queuedClientMutationIdentity{ClientMutationID: "steer-1", StableTurnID: turnID, SteeringCarrier: true}); err != nil {
		t.Fatalf("acceptSteeringCarrierInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("live pending count after the accepted steer = %d, want 0", got)
	}

	// The same-round daemon task reminder (stand-in text), appended the way
	// production appends daemon reminders (appendSteeringTurn: task-inactive
	// kind, no user source), and the round's plain final response after it. Both are
	// transcript-shape-only appends, like the trailing-steering oracle's:
	// the restore scan inspects shape, not which mechanism produced it.
	sess.appendSteeringTurn("<SYSTEM-REMINDER>\nYou have not touched your task list in a while.\n</SYSTEM-REMINDER>", events.SteeringKindTaskInactive)
	sess.appendTurn(schema.TurnAssistant, llm.Assistant("noted"))
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("live pending count after the reminder and completion = %d, want 0 (neither may resurrect the cleared ask)", got)
	}

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if len(restored.questions.Questions()) != 0 {
		t.Fatalf("restored askPending = %+v, want empty (the outer scan must pass the reminder and resolve at the user steer entry)", restored.questions.Questions())
	}
	// The round ends in a plain final response with nothing after it and no
	// ask pending, so it restores idle: the reminder never lets the scan
	// re-derive the older ask underneath it.
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state = %q, want %q (a plain final response, no ask pending)", got, SessionIdle)
	}
}

// TestAskUser_HumanNoteDuringPendingAskDoesNotResolveIt covers RoboRev
// #1806 round 4's High/Medium: a human-note update is user-sourced
// (events.SteeringSourceUser) exactly like an answering steer, but it does
// not address the pending question, so it must not clear askPending. This
// drives the REAL production wake path SetHumanNote uses --
// ProcessPendingUserInput, which claims the note as a steering carrier and
// enters processOneInput as EntryUserInput -- rather than calling
// acceptSteeringCarrierInput directly: the earlier version of this test did
// that, which skips processOneInput's entry-clear entirely and could not
// catch the entry clear firing unconditionally before
// clearAskPendingForResolvingSteer ever ran.
func TestAskUser_HumanNoteDuringPendingAskDoesNotResolveIt(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, _ := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
		func(req llm.Request) llm.Response { return agenttest.FinalResponse("noted") },
	)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-note pending count = %d, want 1 (test setup broken)", got)
	}

	if _, err := sess.SetHumanNote("note-1", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	// The carrier turn still runs a model round to read the drained note (the
	// same "carries no content of its own but still requests a completion"
	// shape TestAskUser_InjectPostToolSteeringClearsPendingAskForAnAcceptedUserSteer
	// exercises for an ordinary steer); only the live pending count is
	// asserted here.
	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live pending count after a human-note steer drained through the real ProcessPendingUserInput/processOneInput path = %d, want 1 (a note update does not answer the pending ask)", got)
	}
}

// TestAskUser_RestoreUsesJournalProvenanceForAKindlessLegacyHumanNoteTurn
// covers RoboRev #1806 round 4's Medium: a
// steering turn persisted before SteeringKind was stamped carries no kind of
// its own, so a legacy human-note turn looks like an ordinary (kindless)
// answering steer and wrongly resolves a pending ask on restore. The
// client-mutation journal still knows the record was notes/human/set even
// when the turn's own SteeringKind field does not, and turnResolvesAskBoundary
// (via conversation.SteeringOriginForTurn) must read that provenance for a kindless turn
// instead of defaulting to "answers". Built directly against
// deriveRestoredAskPending/deriveRestoredState (as the offline restore-
// contract tests in session_tools_misc_contract_fuzz_test.go do) rather than
// through a live session, since a fresh session always stamps kinds and so
// cannot reproduce the legacy (pre-stamping) shape.
// The fixture text deliberately does NOT carry the write-path human-note
// prefix (conversation.HumanNoteSteerPrefix): IsHumanNoteSteer's last-resort text-shape
// fallback would classify the turn as a note even with the journal ignored,
// leaving the journal record with nothing left to prove. With the prefix
// absent, only the origins lookup can keep the ask pending, and the
// nil-origins control below asserts the discriminating pair directly: the
// same kindless turn resolves as an ordinary answering steer exactly when
// no journal record backs it (the text-shape fallback itself is the
// sibling test TestAskUser_RestoreClassifiesAKindlessProvenancelessHumanNoteByItsTextShape's
// own subject, and keeps its prefixed fixture for exactly that reason).
func TestAskUser_RestoreUsesJournalProvenanceForAKindlessLegacyHumanNoteTurn(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, _ := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	runAskRound(t, sess)

	// A legacy human-note steering turn: user-sourced, kindless (as it would
	// be if written before SteeringKind existed), its ClientMutationID the
	// only link back to the journal record that still says what wrote it.
	// The text carries no human-note prefix, so the journal record is the
	// only note evidence this turn has.
	legacyNote := schema.NewTurn(schema.TurnSteering, llm.User("watch the ingest path"))
	legacyNote.SteeringSource = events.SteeringSourceUser
	legacyNote.ClientMutationID = "note-legacy"
	history := append(append([]schema.Turn{}, sess.history...), legacyNote)
	origins := map[string]conversation.SteeringOrigin{"note-legacy": {Method: mutationstore.MethodNotesHumanSet}}

	state, pending, isAskRound := admission.DeriveRestoredState(history, 0, origins)
	if !isAskRound || len(pending) != 1 {
		t.Fatalf("deriveRestoredAskPending with journal provenance = pending=%#v isAskRound=%v, want ask1 still pending", pending, isAskRound)
	}
	if state != SessionAwaiting {
		t.Fatalf("admission.DeriveRestoredState with journal provenance = %q, want %q", state, SessionAwaiting)
	}

	// The discriminating nil-origins control: the SAME kindless, prefix-free
	// turn with no journal record to consult reads as an ordinary answering
	// steer and resolves the ask. Only the origins-versus-nil difference
	// separates the two runs, so the journal's notes/human/set evidence is
	// load-bearing: a restore path that ignored it would fail the first
	// half, and one that hallucinated note classification without it would
	// fail this one.
	state, pending, isAskRound = admission.DeriveRestoredState(history, 0, nil)
	if isAskRound || len(pending) != 0 {
		t.Fatalf("deriveRestoredAskPending without journal provenance = pending=%#v isAskRound=%v, want the kindless turn to resolve the ask as an ordinary answering steer", pending, isAskRound)
	}
	if state != SessionIdle {
		t.Fatalf("admission.DeriveRestoredState without journal provenance = %q, want %q", state, SessionIdle)
	}
}

// TestAskUser_RestoreClassifiesAKindlessProvenancelessHumanNoteByItsTextShape
// covers RoboRev #1907 round 2's low/medium (session_tools_ask.go:117-122,
// 374-376 vs session_notes_selfecho.go steeringKind): origin.SteeringKind() only
// recovers note origin from a recorded kind or a notes/human/set method,
// unlike IsHumanNoteSteer, which ALSO falls back to the write-path text
// shape (conversation.HumanNoteSteerPrefix) when neither is available. turnResolvesAskBoundary
// used steeringKind() directly, so a kindless steering turn with NO reachable
// provenance -- the sibling case TestAskUser_RestoreUsesJournalProvenanceForAKindlessLegacyHumanNoteTurn
// covers has a journal record, this one does not -- read as an ordinary
// (kindless) answering steer and wrongly resolved a pending ask. This is
// exactly what happens to an inherited fork prefix: the scan skips the
// origins lookup for every turn before divergenceTurn regardless of
// what the map carries, so a legacy pre-kind-stamping note in that prefix has
// no provenance left except its own text. Built directly against
// deriveRestoredAskPending/deriveRestoredState, like the sibling test, with
// divergenceTurn set so the note turn is entirely inherited.
func TestAskUser_RestoreClassifiesAKindlessProvenancelessHumanNoteByItsTextShape(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, _ := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	runAskRound(t, sess)

	// A legacy human-note steering turn with NO provenance reachable at all:
	// kindless, and belonging to an inherited fork prefix -- divergenceTurn
	// below scopes it out of the origins map entirely, unlike the journal-
	// backed sibling test. Only the write-path text shape can still mark it a
	// note.
	legacyNote := schema.NewTurn(schema.TurnSteering, llm.User("human updated their whiteboard: watch the ingest path"))
	legacyNote.SteeringSource = events.SteeringSourceUser
	legacyNote.ClientMutationID = "note-legacy-inherited"
	history := append(append([]schema.Turn{}, sess.history...), legacyNote)
	divergenceTurn := len(history) + 1 // entirely inherited: the scan uses nil origins
	origins := map[string]conversation.SteeringOrigin{"note-legacy-inherited": {Method: mutationstore.MethodNotesHumanSet}}

	state, pending, isAskRound := admission.DeriveRestoredState(history, divergenceTurn, origins)
	if !isAskRound || len(pending) != 1 {
		t.Fatalf("deriveRestoredAskPending for an inherited kindless note = pending=%#v isAskRound=%v, want ask1 still pending", pending, isAskRound)
	}
	if state != SessionAwaiting {
		t.Fatalf("admission.DeriveRestoredState for an inherited kindless note = %q, want %q", state, SessionAwaiting)
	}
}

// TestAcceptSteeringCarrierInput_PanicMidDrainStillClearsTheClaim covers
// RoboRev #1806 round 4's Low:
// setSteeringCarrierClaimDrain(id) / injectDrainedSteering() /
// setSteeringCarrierClaimDrain("") cleared without defer, so a panic between
// the two calls leaked the claim id — a later unrelated
// recordFailedSteeringSelection could then mistag its own TurnFailure
// SteeringCarrier and wrongly resolve an ask on restore
// (steeringSelectionFailureIsCarrierClaim keys purely on the leaked id).
// Panics from inside steerAppendRefusal.onRefuse
// (session_drain_as_steer_turn_boundary_test.go), the existing seam for "the
// steer is popped and its append is about to fail": it fires from inside
// s.clientMutationTranscriptAppend, i.e. inside consumeSteeringMessage inside
// injectDrainedSteering, so this drives a REAL mid-drain panic rather than
// one injected before the drain is ever entered. Measured: nothing between
// acceptSteeringCarrierInput and the append hook recovers (no recover() in
// session_queue.go/session_client_mutation.go/session.go other than
// processOneInput's, which this direct call never reaches), and
// appendTurnAfterTranscriptWriteLocked calls write() before taking s.mu, so
// the panic unwinds through attentionMu's defer without ever holding s.mu.
func TestAcceptSteeringCarrierInput_PanicMidDrainStillClearsTheClaim(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	defer sess.Close()
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-1",
		Input:            clientMutationInput("hello", nil, nil),
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	turnID, ok := sess.claimSteeringCarrierTurn()
	if !ok {
		t.Fatalf("claimSteeringCarrierTurn refused a queued steer")
	}
	identity := queuedClientMutationIdentity{ClientMutationID: "steer-1", StableTurnID: turnID, SteeringCarrier: true}
	refusal := refuseSteerAppends(sess, "steer-1")
	refusal.onRefuse = func() { panic("injected steering carrier drain panic") }
	refusal.refuse.Store(true)
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Error("injected panic did not propagate")
			}
		}()
		_ = sess.acceptSteeringCarrierInput(context.Background(), identity)
	}()
	if sess.steeringSelectionFailureIsCarrierClaim("steer-1") {
		t.Fatal("the claim id leaked across the panic: a later unrelated recordFailedSteeringSelection would mistag its own TurnFailure SteeringCarrier")
	}
}

// TestAskUser_RestoreResolvesAcrossFailedSteeringCarrier covers the case a
// user steer's OWN turn fails outright before posting anything: processOneInput
// clears pending questions unconditionally on entry (session_lifecycle.go's
// "Pending asks resolve with this accepted turn" comment), before the turn's
// model call ever runs, so a steering carrier that fails immediately ("it
// carries no content of its own", session_lifecycle.go) has already resolved
// the ask server-side even though it leaves no steering/user turn behind —
// only a TurnFailure marker tagged SteeringCarrier (schema.TurnFailureInfo's
// own doc comment). Driven through the real acceptSteeringCarrierInput ->
// carrierSteerUndelivered path (session_notes_refine_test.go's harness), with
// the steer's own transcript append forced to fail — not a hand-built
// TurnFailure turn.
func TestAskUser_RestoreResolvesAcrossFailedSteeringCarrier(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, dir := newAskStateSession(t,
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
		ClientMutationID: "carrier-1",
		Input:            clientMutationInput("please hold", nil, nil),
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	turnID, ok := sess.claimSteeringCarrierTurn()
	if !ok {
		t.Fatalf("claimSteeringCarrierTurn refused a queued steer")
	}
	refusal := refuseSteerAppends(sess, "carrier-1")
	refusal.refuse.Store(true)
	if err := sess.acceptSteeringCarrierInput(ctx, queuedClientMutationIdentity{ClientMutationID: "carrier-1", StableTurnID: turnID, SteeringCarrier: true}); err == nil {
		t.Fatal("acceptSteeringCarrierInput succeeded, want the injected append failure")
	}
	if got := refusal.refusals.Load(); got != 1 {
		t.Fatalf("steer append attempts = %d, want 1", got)
	}

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if len(restored.questions.Questions()) != 0 {
		t.Fatalf("restored askPending = %+v, want empty (a failed steering carrier resolves the pending ask)", restored.questions.Questions())
	}
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state = %q, want %q (admission.DeriveRestoredState and deriveRestoredAskPending must agree on this boundary)", got, SessionIdle)
	}
}

// TestAskUser_RestoreResolvesAcrossFailedSteeringSelectionCarrier covers the
// case a claimed carrier's OWN steer is retired for a different reason: its
// skill selection could not be prepared (recordFailedSteeringSelection),
// rather than its transcript append failing (the case above). The carrier
// turn's mere acceptance still cleared askPending before the drain ever ran,
// so the untagged TurnFailure the selection failure would otherwise leave
// behind must be tagged SteeringCarrier too, or restore rescans past it to
// the earlier ask_user call and re-derives a pending ask the live session
// had already closed. Driven through the real claimSteeringCarrierTurn ->
// acceptSteeringCarrierInput path with an unresolvable skill name, not a
// hand-built TurnFailure.
func TestAskUser_RestoreResolvesAcrossFailedSteeringSelectionCarrier(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, dir := newAskStateSession(t,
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
		ClientMutationID: "carrier-skill-1",
		Input:            clientMutationInput("please hold", nil, []string{"no-such-skill"}),
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	turnID, ok := sess.claimSteeringCarrierTurn()
	if !ok {
		t.Fatalf("claimSteeringCarrierTurn refused a queued steer")
	}
	identity := queuedClientMutationIdentity{ClientMutationID: "carrier-skill-1", StableTurnID: turnID, SteeringCarrier: true}
	if err := sess.acceptSteeringCarrierInput(ctx, identity); !errors.Is(err, errSteeringCarrierStoodDown) {
		t.Fatalf("acceptSteeringCarrierInput error = %v, want errSteeringCarrierStoodDown", err)
	}

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if len(restored.questions.Questions()) != 0 {
		t.Fatalf("restored askPending = %+v, want empty (a failed steering-selection carrier resolves the pending ask)", restored.questions.Questions())
	}
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state = %q, want %q (admission.DeriveRestoredState and deriveRestoredAskPending must agree on this boundary)", got, SessionIdle)
	}
}

// TestAskUser_RestoreDoesNotResolveAcrossAFailedHumanNoteCarrierAppend covers
// RoboRev #1806 round 5's Medium (members 0, 1, 2): the mirror of
// TestAskUser_RestoreResolvesAcrossFailedSteeringCarrier above for a
// human-note carrier. steeringCarrierClaimAnswersAsk already skips the entry
// clear for a human note, so askPending stays live-pending; if the note's
// own steer then fails to append, acceptSteeringCarrierInput must not tag
// the resulting TurnFailure SteeringCarrier either — doing so would let
// restore's backward scan stop at this failure and derive the ask as
// resolved (SessionIdle, empty pending) while the live session never
// resolved it. Driven through the real acceptSteeringCarrierInput ->
// carrierSteerUndelivered path with the note's own transcript append forced
// to fail, exactly like the answering-steer sibling above.
func TestAskUser_RestoreDoesNotResolveAcrossAFailedHumanNoteCarrierAppend(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, dir := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-carrier pending count = %d, want 1 (test setup broken)", got)
	}

	if _, err := sess.SetHumanNote("note-1", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	turnID, ok := sess.claimSteeringCarrierTurn()
	if !ok {
		t.Fatalf("claimSteeringCarrierTurn refused a queued note")
	}
	refusal := refuseSteerAppends(sess, "note-1")
	refusal.refuse.Store(true)
	if err := sess.acceptSteeringCarrierInput(ctx, queuedClientMutationIdentity{ClientMutationID: "note-1", StableTurnID: turnID, SteeringCarrier: true}); err == nil {
		t.Fatal("acceptSteeringCarrierInput succeeded, want the injected append failure")
	}
	if got := refusal.refusals.Load(); got != 1 {
		t.Fatalf("note append attempts = %d, want 1", got)
	}

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if len(restored.questions.Questions()) != 1 {
		t.Fatalf("restored askPending = %+v, want 1 question (a failed human-note carrier append must not resolve the pending ask)", restored.questions.Questions())
	}
	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state = %q, want %q (a human-note carrier's own append failure must not resolve the ask either)", got, SessionAwaiting)
	}
}

// TestAskUser_RecordFailedSteeringSelectionDoesNotTagAHumanNoteClaim covers
// the skill-prepare-failure half of the same class: recordFailedSteeringSelection
// used to tag SteeringCarrier on any claim-ID match, regardless of whether
// the claimed steer itself answers the ask. SetHumanNote cannot attach a
// skill selection today (its addPendingSteering call only ever posts a text
// InputItem), so a human note carrying SkillNames cannot arise through the
// live RPC surface; this drives recordFailedSteeringSelection directly with
// a synthetic human-note-kinded message to exercise the shared predicate
// (steeringCarrierClaimAnswersAsk) itself, over a REAL journal record
// (SetHumanNote is still the one path that stamps SteeringKindHumanNote).
func TestAskUser_RecordFailedSteeringSelectionDoesNotTagAHumanNoteClaim(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, dir := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	driveAsk(t, sess)

	if _, err := sess.SetHumanNote("note-skill-1", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	sess.setSteeringCarrierClaimDrain("note-skill-1")
	msg := steeringMessage{
		ClientMutationID: "note-skill-1",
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

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if len(restored.questions.Questions()) != 1 {
		t.Fatalf("restored askPending = %+v, want 1 question (a human-note claim's failed skill selection must not resolve the pending ask)", restored.questions.Questions())
	}
}

// TestAskUser_RestoreDoesNotResolveAcrossASuccessfulHumanNoteCarrierCompletion
// covers the open Medium from RoboRev #1806's round-6 panel: a successful human-note carrier does not
// clear askPending live (steeringCarrierClaimAnswersAsk skips the entry
// clear, and the note itself is not an answering steer per
// steeringAnswersAsk), but its round still runs a real model
// completion to acknowledge the note. deriveRestoredAskPending's
// TurnToolResults branch treated ANY non-ask_user completion (e.g. a
// communicate ack) as decisive, on the unstated assumption that every
// round's entry already cleared askPending live -- true for a genuine user
// reply, false for a non-resolving carrier. The backward scan stopped at
// this completion and rebuilt an empty pending set, losing the still-live
// ask1. Drives the real SetHumanNote -> ProcessPendingUserInput ->
// processOneInput path (like TestAskUser_HumanNoteDuringPendingAskDoesNotResolveIt),
// with the note's round completing via a real "communicate" tool call
// (communicateCall) rather than a bare final response, so the completion
// lands as TurnToolResults, not TurnAssistant.
func TestAskUser_RestoreDoesNotResolveAcrossASuccessfulHumanNoteCarrierCompletion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	comm := communicateCall("c1", "noted")
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(comm) }))
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-note pending count = %d, want 1 (test setup broken)", got)
	}

	if _, err := sess.SetHumanNote("note-1", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live pending count after the note's round completed = %d, want 1 (test setup broken)", got)
	}

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if len(restored.questions.Questions()) != 1 {
		t.Fatalf("restored askPending = %+v, want 1 question (a successful human-note carrier's own completion must not resolve the pending ask)", restored.questions.Questions())
	}
	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state = %q, want %q", got, SessionAwaiting)
	}
}

// TestAskUser_RestoreAccumulatesPendingQuestionsAcrossNonResolvingRounds
// covers RoboRev #1906/#1907's round-2 Medium (session_tools_ask.go:583-589
// in the panel's numbering): a human-note carrier preserves ask1 (its entry
// clear is skipped), but its OWN round can post a second, unrelated
// ask_user question (ask2) instead of just acknowledging the note --
// ask_user's live Exec appends to the pending set via s.questions.AppendCall,
// never replaces it, so
// live askPending ends up [ask1, ask2]. deriveRestoredAskPending's backward
// scan used to stop at the FIRST ask_user round it found (the newest,
// ask2's) and return only its questions, silently dropping ask1. The scan
// now accumulates every non-resolving round's ask_user questions back to
// the last round whose OWN entry actually resolved the boundary
// (roundEntryResolvesAskBoundary), matching live's append semantics.
func TestAskUser_RestoreAccumulatesPendingQuestionsAcrossNonResolvingRounds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask1 := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	ask2Args := map[string]any{
		"questions": []any{
			map[string]any{
				"header":   "Naming",
				"question": "What should we call the new package?",
				"options": []any{
					map[string]any{"label": "short names", "description": "terse"},
					map[string]any{"label": "descriptive names", "description": "verbose"},
				},
			},
		},
	}
	ask2 := agenttest.AskUserCall("ask2", ask2Args)
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask1) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask2) }))
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{StateDir: dir}))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-note pending count = %d, want 1 (test setup broken)", got)
	}

	if _, err := sess.SetHumanNote("note-1", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
	}
	if got := sess.askPendingCount(); got != 2 {
		t.Fatalf("live pending count after the note's own round posted a second question = %d, want 2 (ask1 and ask2 both pending; the note never answered ask1)", got)
	}

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if len(restored.questions.Questions()) != 2 {
		t.Fatalf("restored askPending = %+v, want 2 questions (ask1 from before the note, ask2 from the note's own round)", restored.questions.Questions())
	}
	headers := map[string]bool{}
	for _, q := range restored.questions.Questions() {
		headers[q.Header] = true
	}
	if !headers["DB choice"] || !headers["Naming"] {
		t.Fatalf("restored askPending headers = %+v, want both %q and %q", restored.questions.Questions(), "DB choice", "Naming")
	}
}

// buildAnsweredAskHistoryForFork drives a real (throwaway) session through an
// ask_user round resolved by a real answering steer under clientMutationID,
// and returns its final history: [TurnUserInput, TurnAssistant(ask1 call),
// TurnToolResults(ask1 ack), TurnSteering(clientMutationID, kindless,
// source=user)]. Used as a fork's inherited prefix below — a real production
// shape, not a hand-built turn.
func buildAnsweredAskHistoryForFork(t *testing.T, clientMutationID string) []schema.Turn {
	t.Helper()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, _ := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: clientMutationID,
		Input:            clientMutationInput("go ahead and use Postgres", nil, nil),
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	turnID, ok := sess.claimSteeringCarrierTurn()
	if !ok {
		t.Fatalf("claimSteeringCarrierTurn refused a queued steer")
	}
	if err := sess.acceptSteeringCarrierInput(ctx, queuedClientMutationIdentity{ClientMutationID: clientMutationID, StableTurnID: turnID, SteeringCarrier: true}); err != nil {
		t.Fatalf("acceptSteeringCarrierInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("pending count after the answering steer = %d, want 0 (fixture setup broken)", got)
	}
	return append([]schema.Turn{}, sess.history...)
}

// TestAskUser_ForkedChildDoesNotApplyItsOwnJournalToAnInheritedAnsweringSteer
// covers RoboRev #1806 round 5's Medium (member 1, and member 0/2's second
// finding): deriveRestoredState/deriveRestoredAskPending applied the child
// session's WHOLE steering journal (s.clientMutations.steeringOrigins()) to
// its entire history, including the inherited prefix a fork copied from its
// parent. A reused ClientMutationID -- the inherited turn is an ordinary
// (kindless) answering steer the PARENT recorded, but the CHILD's own,
// unrelated journal happens to record a notes/human/set record under the
// same id -- let the child's record reclassify the parent's turn as a
// non-resolving note, so restore rederives the already-answered ask1 as
// still pending. Fixed by scoping the provenance lookup exactly like
// escapeHistoryWithSessionProvenance already does (conversation.InheritedTurns):
// nil origins for turns before DivergenceTurn, the child's own journal only
// for turns at or after it. inheritedHistory here is entirely inherited
// (DivergenceTurn = len+1), mirroring
// TestRestoredForkEscapesItsInheritedPrefixWithoutTheChildJournal's own
// fork-collision harness for the notes-escaping class of this same bug.
func TestAskUser_ForkedChildDoesNotApplyItsOwnJournalToAnInheritedAnsweringSteer(t *testing.T) {
	t.Parallel()
	const collidingID = "cm-collides"
	inheritedHistory := buildAnsweredAskHistoryForFork(t, collidingID)

	const sessionID = "01KASKFORKPROVENANCEBOUND0"
	stateDir := t.TempDir()
	store, err := newClientMutationStore(stateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Mutate(func(snapshot *mutationstore.Snapshot) error {
		req := testClientMutationRequest(t, mutationstore.MethodNotesHumanSet, collidingID, struct{ Note string }{Note: "the child's own, unrelated note"})
		snapshot.Journal[collidingID] = mutationstore.Record{
			ClientMutationID:  req.ClientMutationID,
			Method:            req.Method,
			Payload:           req.Payload,
			PayloadHash:       req.PayloadHash,
			OperationState:    mutationstore.OperationTerminal,
			ExecutionState:    "incorporated",
			ProjectionState:   appwire.MutationProjectionReflected,
			AttemptGeneration: 1,
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	meta := schema.SessionMeta{
		ID:        sessionID,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{}).toSnapshot(),
		// Every turn in inheritedHistory came from the parent; the child has
		// not added any of its own yet.
		ParentSessionID: "01KPARENT0000000000000000",
		DivergenceTurn:  len(inheritedHistory) + 1,
	}
	transcripttest.SeedTranscript(t, stateDir, meta, inheritedHistory...)
	restored, err := RestoreSessionFromMetaWithConfig(
		c,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()

	if len(restored.questions.Questions()) != 0 {
		t.Fatalf("restored askPending = %+v, want empty (the parent's real answering steer already resolved this; the child's own colliding journal record must not reclassify it as a note)", restored.questions.Questions())
	}
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state = %q, want %q", got, SessionIdle)
	}
}

// TestAskUser_RestoreDoesNotResolveAcrossAnUnrelatedTurnFailure is the
// narrowing this round adds: only a TurnFailure tagged SteeringCarrier
// (session_lifecycle.go's acceptSteeringCarrierInput, carrierSteerUndelivered)
// is a resolution boundary. An ordinary TurnFailure — here,
// recordFailedSteeringSelection's record of a drained steer whose skill
// selection could not be prepared (the "mid-turn steering-selection failure"
// this round's fix explicitly preserves pending asks across) — must not
// resolve anything: the ask_user call's own TurnToolResults, still ahead of
// it in the backward scan, is what restore reads. Driven through the real
// consumeSteeringMessage/recordFailedSteeringSelection path
// TestSkillActivation_SteeringSelectionReconciledAfterAdmissionSaveFailure
// also drives directly, appended AFTER a real ask_user round — not a
// hand-built TurnFailure.
func TestAskUser_RestoreDoesNotResolveAcrossAnUnrelatedTurnFailure(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, dir := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	driveAsk(t, sess)

	if sess.consumeSteeringMessage(steeringMessage{Text: "steer with a skill", SkillNames: []string{"no-such-skill"}}) == steeringAppendFailed {
		t.Fatal("the failure record itself did not durably land (test setup broken)")
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live pending count after the unrelated failure = %d, want 1 (the failure never touched this round's own ask)", got)
	}

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if got := len(restored.questions.Questions()); got != 1 {
		t.Fatalf("restored askPending = %+v (len %d), want the one ask1 question still pending", restored.questions.Questions(), got)
	}
	if got := restored.questions.Questions()[0].Header; got != "DB choice" {
		t.Fatalf("restored askPending[0].Header = %q, want %q", got, "DB choice")
	}
	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state = %q, want %q (the unrelated failure must not have resolved this ask)", got, SessionAwaiting)
	}
}

// TestAskUser_InjectPostToolSteeringClearsPendingAskForAnAcceptedUserSteer
// covers the live half of the steer-resolution boundary: a user steer queued
// while the ask_user round is still running is drained by
// injectPostToolSteering, mid-round, well before any accepted-turn ENTRY
// would otherwise clear askPending. Queuing the steer inside the adapter's
// first-step closure (which runs and returns before the harness executes
// ask_user's own tool call, in turn before injectPostToolSteering runs) puts
// it in the queue in time for that same round's drain. Clearing askPending
// mid-round is not enough on its own: the drained steer must also reach the
// model on a second request rather than stranding the round at the ask
// boundary it just resolved — the second fakeAdapter step only fires for a
// genuine new round, and its request is asserted to carry the steer's text.
func TestAskUser_InjectPostToolSteeringClearsPendingAskForAnAcceptedUserSteer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	var sess *Session
	queueSteer := func() {
		if err := sess.ensureClientMutationStore(); err != nil {
			t.Fatalf("ensureClientMutationStore: %v", err)
		}
		if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
			ClientMutationID: "mid-flight-steer",
			Input:            clientMutationInput("go ahead and pick Postgres", nil, nil),
		}); err != nil {
			t.Fatalf("AcceptClientMutationSteer: %v", err)
		}
	}
	fa := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		queueSteer()
		return agenttest.ToolCallResponse(ask)
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("using Postgres, thanks")
	})
	c := llm.NewClient()
	c.Register(fa)
	sess = newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))
	defer sess.Close()

	runAskRound(t, sess)
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount after the mid-flight steer drained = %d, want 0 (the drained steer resolves the ask it landed after)", got)
	}
	var sawUserSteer bool
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnSteering && turn.SteeringSource == events.SteeringSourceUser {
			sawUserSteer = true
		}
	}
	if !sawUserSteer {
		t.Fatal("no TurnSteering(source=user) landed in history; the drain never ran (test setup broken)")
	}
	requests := fa.Requests()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want 2 (a second request must read the drained steer, not strand it at the ask boundary)", len(requests))
	}
	if !requestContainsText(requests[1], "go ahead and pick Postgres") {
		t.Fatalf("second model request did not carry the drained steer: %+v", requests[1])
	}
}

// TestAskUser_SteeringInjectedNeverObservesAskPendingStillTrue covers
// RoboRev #1806's member-3 Medium: a delivered user steer must clear
// askPending BEFORE EventSteeringInjected publishes, because the server
// refreshes its ask facet on that event (server/thread_envelope.go); emitting
// first lets that refresh cache a stale askPending=true until the next ask
// change. The production fix threads a testOnly hook
// (cfg.testOnly.beforeSteeringInjectedPublish) that fires synchronously,
// on the SAME goroutine as consumeSteeringMessage, immediately before the
// event publishes — so this samples askPendingCount() at exactly that
// instant with no cross-goroutine race to reason about.
func TestAskUser_SteeringInjectedNeverObservesAskPendingStillTrue(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	var sess *Session
	queueSteer := func() {
		if err := sess.ensureClientMutationStore(); err != nil {
			t.Fatalf("ensureClientMutationStore: %v", err)
		}
		if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
			ClientMutationID: "mid-flight-steer",
			Input:            clientMutationInput("go ahead and pick Postgres", nil, nil),
		}); err != nil {
			t.Fatalf("AcceptClientMutationSteer: %v", err)
		}
	}
	fa := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		queueSteer()
		return agenttest.ToolCallResponse(ask)
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("using Postgres, thanks")
	})
	c := llm.NewClient()
	c.Register(fa)
	sess = newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))
	defer sess.Close()

	var samples []int
	updateSessionTestConfig(sess, func(cfg *testConfig) {
		cfg.beforeSteeringInjectedPublish = func() {
			samples = append(samples, sess.askPendingCount())
		}
	})

	runAskRound(t, sess)

	if len(samples) == 0 {
		t.Fatal("beforeSteeringInjectedPublish never fired; the drain never ran (test setup broken)")
	}
	for i, got := range samples {
		if got != 0 {
			t.Fatalf("askPendingCount immediately before EventSteeringInjected publish #%d = %d, want 0 (the ask facet must never observe the injected steer before the clear)", i, got)
		}
	}
}

// TestAskUser_ConsumeSteeringMessageEmitsInjectedBeforeAdmissionWarning covers
// RoboRev #1905 round 1's Medium: round 3's original
// intent was only to move clearAskPendingForResolvingSteer ahead of
// EventSteeringInjected, but the change also moved admitPreparedSkillSelection
// and unparkSteering ahead of the emit, flipping the observable event order
// from Injected-then-Warn to Warn-then-Injected whenever a skill-bearing
// steer's own append lands but its admission fails, and exposing parked state
// before the event that announces the steer landed. This drives the exact
// production path TestSkillActivation_SteeringSelectionReconciledAfterAdmissionSaveFailure
// already exercises for admission-save-failure reconciliation (consumeSteeringMessage
// with breakSessionMetaPath active) and pins that EventSteeringInjected still
// publishes strictly before the admission failure's EventWarning.
func TestAskUser_ConsumeSteeringMessageEmitsInjectedBeforeAdmissionWarning(t *testing.T) {
	root := t.TempDir()
	writeSkillMD(t, root, "opaque", "---\nname: opaque\ndescription: fixture\n---\nBODY_order_pin")
	stateDir := t.TempDir()
	s := newSession(t, withDir(root), withConfig(SessionConfig{StateDir: stateDir}))
	eventsDone := captureSessionEvents(s)

	repair := breakSessionMetaPath(t, s)
	if s.consumeSteeringMessage(steeringMessage{Text: "steer with a skill", SkillNames: []string{"opaque"}}) == steeringAppendFailed {
		t.Fatal("steering message was not durably consumed (test setup broken)")
	}
	repair()
	s.Close()

	captured := <-eventsDone
	injectedIdx, warnIdx := -1, -1
	for i, ev := range captured {
		switch ev.Kind {
		case events.EventSteeringInjected:
			if injectedIdx == -1 {
				injectedIdx = i
			}
		case events.EventWarning:
			if warnIdx == -1 {
				warnIdx = i
			}
		}
	}
	if injectedIdx == -1 || warnIdx == -1 {
		t.Fatalf("did not observe both events: EventSteeringInjected at %d, EventWarning at %d, captured=%+v", injectedIdx, warnIdx, captured)
	}
	if injectedIdx >= warnIdx {
		t.Fatalf("EventSteeringInjected at %d, EventWarning at %d; want Injected strictly before Warning (admit/unpark must stay after the emit)", injectedIdx, warnIdx)
	}
}

// TestAskUser_NotificationHeldWhilePendingAskSurvivesAHumanNoteCarrierRound
// covers the drain-ladder gate's awaiting read (session_lifecycle.go): a human
// note carrier's own round, if it merely acknowledges the note (askedThisRound
// stays false since nothing NEW was posted), settles deliverIfCommunicated's
// boundary SessionIdle at the capture point while ask1 is still genuinely
// unanswered, so reading state alone reported "not awaiting" and the ladder ran
// a pending job notification it should have held. Drives the real
// ProcessPendingUserInput path for the note carrier's round (a real
// "communicate" tool call) with a real job notification queued beforehand, and
// asserts the notification's model request never ran within that same call.
func TestAskUser_NotificationHeldWhilePendingAskSurvivesAHumanNoteCarrierRound(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	comm := communicateCall("c1", "noted")
	var notificationRan bool
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(comm) }, func(req llm.Request) llm.Response {
		notificationRan = true
		return agenttest.FinalResponse("ran the notification")
	}))
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{StateDir: dir}))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-note pending count = %d, want 1 (test setup broken)", got)
	}
	sess.enqueueJobNotification(delivery.WatchNotification("job_during_ask", "output_match: done"))

	if _, err := sess.SetHumanNote("note-1", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
	}

	if notificationRan {
		t.Fatal("the pending notification ran while ask1 was still pending; the drain ladder must hold it")
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live pending count after the note's round = %d, want 1 (still unanswered)", got)
	}
}

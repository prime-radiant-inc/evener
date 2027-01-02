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
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/internal/memoryview"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/notes"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// namerRefreshResponse builds a session-namer answer valid for whichever
// schema the request carries: a compaction refresh of an existing title
// carries changed plus name, while first-time naming carries name alone.
func namerRefreshResponse(req llm.Request, name string) string {
	refresh := false
	if req.ResponseFormat != nil {
		props, _ := req.ResponseFormat.JSONSchema["properties"].(map[string]any)
		_, refresh = props["changed"]
	}
	if refresh {
		body, _ := json.Marshal(map[string]any{"changed": name != "", "name": name})
		return string(body)
	}
	body, _ := json.Marshal(map[string]string{"name": name})
	return string(body)
}

// seedOrphanedToolCallHistory replaces s.history with a short history whose
// final assistant turn carries a tool call with no recorded result, so the
// next prepareModelRequestWithError must run orphaned-tool-result repair.
func seedOrphanedToolCallHistory(t *testing.T, s *Session) {
	t.Helper()
	orphan := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "running a tool"},
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "shell", Arguments: json.RawMessage(`{}`), Type: "function"}},
	}}
	s.mu.Lock()
	s.history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("do it")),
		schema.NewTurn(schema.TurnAssistant, orphan),
		schema.NewTurn(schema.TurnUserInput, llm.User("never mind")),
	}
	s.mu.Unlock()
}

// TestPrepareModelRequest_OrphanRepairPreservesConcurrentAppend pins the
// append half of the repair contract: a snapshot/repair/replace split across
// two lock acquisitions would drop a turn appended between them, so the
// capture, repair, and publish must be one atomic critical section.
func TestPrepareModelRequest_OrphanRepairPreservesConcurrentAppend(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	seedOrphanedToolCallHistory(t, s)

	entered := make(chan struct{})
	proceed := make(chan struct{})
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeHistoryRepairPublish = func() {
			close(entered)
			<-proceed
		}
	})

	var rt events.RoundTimings
	prepErr := make(chan error, 1)
	go func() {
		_, err := s.prepareModelRequestWithError(context.Background(), 0, &rt)
		prepErr <- err
	}()

	<-entered // the repair is committed to publishing, in its racy window

	const concurrentText = "concurrent append during orphan repair"
	s.mu.Lock()
	s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(concurrentText)))
	s.mu.Unlock()

	close(proceed)

	if err := <-prepErr; err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	if indexOfTurnText(currentHistory(t, s), concurrentText) < 0 {
		t.Fatal("turn appended to s.history during the orphan-repair window was dropped by the repair's publish")
	}
}

// TestPrepareModelRequest_OrphanRepairDoesNotClobberConcurrentPublish pins
// the fold half of the repair contract: a fold publishing between the
// repair's snapshot and its replace must not be overwritten by a stale
// repaired copy (resurrecting folded-away history), so the repair re-reads
// and repairs the CURRENT history inside one critical section.
func TestPrepareModelRequest_OrphanRepairDoesNotClobberConcurrentPublish(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	seedOrphanedToolCallHistory(t, s)

	entered := make(chan struct{})
	proceed := make(chan struct{})
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeHistoryRepairPublish = func() {
			close(entered)
			<-proceed
		}
	})

	var rt events.RoundTimings
	prepErr := make(chan error, 1)
	go func() {
		_, err := s.prepareModelRequestWithError(context.Background(), 0, &rt)
		prepErr <- err
	}()

	<-entered // the repair is committed to publishing, in its racy window

	// A competing fold publishes in exactly that window, through the same
	// publishFoldedHistory seam every real publisher shares.
	const competingMarker = "competing fold's published summary"
	competingResult := []schema.Turn{
		schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\n"+competingMarker+"\n[END SUMMARY]")),
	}
	s.mu.Lock()
	snapLen := len(s.history)
	snapRevision := s.historyRevision
	_, publishedCompeting := s.publishFoldedHistory(snapLen, snapRevision, competingResult)
	s.mu.Unlock()
	if !publishedCompeting {
		t.Fatal("test setup: the simulated competing publish itself unexpectedly conflicted")
	}

	close(proceed)

	if err := <-prepErr; err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	if indexOfTurnText(currentHistory(t, s), "[CONTEXT SUMMARY]\n"+competingMarker+"\n[END SUMMARY]") < 0 {
		t.Fatal("the competing fold's published content is gone -- the stale orphan repair clobbered it instead of repairing the current history")
	}
}

// countContextCompactionEvents counts the EventContextCompaction payloads in
// a collectEvents capture.
func countContextCompactionEvents(evs *[]events.SessionEvent, mu *sync.Mutex) int {
	mu.Lock()
	defer mu.Unlock()
	n := 0
	for _, ev := range *evs {
		if _, ok := ev.Data.(events.ContextCompactionData); ok {
			n++
		}
	}
	return n
}

// TestPrepareModelRequest_LosingFoldAttemptEmitsNoCompactionEvent pins the
// staging of EventContextCompaction: a fold attempt that LOSES the publish
// race must not have told any event consumer (or the metrics built on them)
// that a compaction happened, so compaction events are buffered with the rest
// of the staged side effects and emitted only once their fold wins
// publication.
//
// The losing attempt is produced deterministically: the elicit-note seam runs
// on the fold path between the attempt's atomic snapshot and its publish, so
// a competing publish issued from inside it is guaranteed to conflict that
// attempt. The retry then folds the competitor's tiny result -- pressure was
// reset by the first attempt's own layers, so the retry folds nothing and
// emits nothing, leaving zero legitimate compaction events.
func TestPrepareModelRequest_LosingFoldAttemptEmitsNoCompactionEvent(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	evs, evMu, doneCh := collectEvents(s)
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual checkpoint fold
	var competingOnce sync.Once
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
		competingOnce.Do(func() {
			competingResult := []schema.Turn{
				schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\ncompeting\n[END SUMMARY]")),
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if _, ok := s.publishFoldedHistory(len(s.history), s.historyRevision, competingResult); !ok {
				t.Error("test setup: the simulated competing publish itself unexpectedly conflicted")
			}
		})
		return "", nil
	}
	forcePressureAbove(t, s, 0.92) // > CheckpointThreshold(0.90): the fold and the elicit seam both fire

	var rt events.RoundTimings
	if _, err := s.prepareModelRequestWithError(context.Background(), 1, &rt); err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}

	s.Close()
	<-doneCh
	if n := countContextCompactionEvents(evs, evMu); n != 0 {
		t.Fatalf("got %d EventContextCompaction event(s); the only fold attempt that compacted anything lost the publish race, so none of its events may be emitted", n)
	}
}

// TestPrepareModelRequest_WinningFoldEmitsCompactionEvent is the suppression
// guard for the buffering above: a fold that WINS publication must still emit
// its EventContextCompaction (exactly once for a checkpoint-only fold).
func TestPrepareModelRequest_WinningFoldEmitsCompactionEvent(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	evs, evMu, doneCh := collectEvents(s)
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual checkpoint fold
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "", nil }
	forcePressureAbove(t, s, 0.92) // > CheckpointThreshold(0.90), < SummarizeThreshold: exactly one layer emits

	var rt events.RoundTimings
	if _, err := s.prepareModelRequestWithError(context.Background(), 1, &rt); err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}

	s.Close()
	<-doneCh
	if n := countContextCompactionEvents(evs, evMu); n != 1 {
		t.Fatalf("got %d EventContextCompaction event(s) for one published checkpoint fold, want exactly 1", n)
	}
}

// newScriptedSummaryCompactSession builds a session whose cheap-model route
// answers summarize calls through responder -- the established fixture for
// driving real ForceCompact folds (Layer 2 included) deterministically.
func newScriptedSummaryCompactSession(t *testing.T, provider string, responder func(llm.Request) llm.Response, opts ...sessionOpt) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	client.Register(&agenttest.ScriptedAdapter{Provider: provider, Responder: responder})
	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), provider+"/model")
	return newSession(t, append([]sessionOpt{withClient(client), withProfile(profile)}, opts...)...)
}

// TestFoldPublication_ClaimedNoteNotReinjectedByConcurrentFold pins the
// double-inject half of the note claim: the pinned note must be claimed
// atomically at publication, not at flush -- a note left visible between a
// fold's publish and its deferred flush would be read and re-injected by a
// second fold starting in that window.
func TestFoldPublication_ClaimedNoteNotReinjectedByConcurrentFold(t *testing.T) {
	t.Parallel()
	s := newScriptedSummaryCompactSession(t, "note-reinject-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	})
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual fold, note handoff lands in the preserved tail

	s.setPinnedNote("REMEMBER: the API signature")

	parked := make(chan struct{})
	release := make(chan struct{})
	var flushes atomic.Int32
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldSideEffectsFlush = func() {
			if flushes.Add(1) == 1 {
				close(parked)
				<-release
			}
		}
	})

	errA := make(chan error, 1)
	go func() {
		errA <- s.Compact(context.Background()) // fold A: publishes, then parks before its deferred flush
	}()

	<-parked // fold A has published; its deferred side effects have not run

	if err := s.Compact(context.Background()); err != nil { // fold B: full fold in exactly that window
		t.Fatalf("Compact (B): %v", err)
	}

	close(release)
	if err := <-errA; err != nil {
		t.Fatalf("Compact (A): %v", err)
	}

	if n := countSteering(currentHistory(t, s), noteHandoffPrefix); n != 1 {
		t.Fatalf("note handoff appears %d time(s) in history; a note already handed off by a published fold must not be re-injected by a concurrent fold", n)
	}
	if got := s.pinnedNote(); got != "" {
		t.Fatalf("pinned note not consumed after both folds: %q", got)
	}
}

// TestFoldPublication_NoteRepinnedMidFoldSurvivesPublication pins the erasure
// half of the note claim: the claim clears the note only if it is still the
// exact note (generation) the fold captured, so a NEWER note pinned while the
// fold is in flight is never erased unhanded.
func TestFoldPublication_NoteRepinnedMidFoldSurvivesPublication(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var calls atomic.Int32
	s := newScriptedSummaryCompactSession(t, "note-repin-cheap", func(llm.Request) llm.Response {
		if calls.Add(1) == 1 {
			close(entered)
			<-proceed
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	})
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual fold

	const oldNote = "N1: keep the flag names"
	const newNote = "N2: the newer note"
	s.setPinnedNote(oldNote)

	errA := make(chan error, 1)
	go func() {
		errA <- s.Compact(context.Background()) // captures N1 into its handoff, then blocks inside Layer 2
	}()

	<-entered // the hook has read N1; the fold is mid-flight

	s.setPinnedNote(newNote) // a newer note lands while the fold is still in flight

	close(proceed)
	if err := <-errA; err != nil {
		t.Fatalf("Compact: %v", err)
	}

	if got := s.pinnedNote(); got != newNote {
		t.Fatalf("pinned note = %q after the fold published; the fold captured %q and must not erase the newer note", got, oldNote)
	}
	if n := countSteering(currentHistory(t, s), oldNote); n != 1 {
		t.Fatalf("captured note %q handed off %d time(s), want exactly 1", oldNote, n)
	}
}

// The request pairs its history copy with the boundary captured beside it. A fold
// that publishes after the copy moves the live boundary, which then indexes a
// history this request does not expand: read late, it would exempt a finished
// turn's foreign thinking from the replay rule along with the in-flight turn's.
func TestPrepareModelRequest_PairsBoundaryWithItsHistoryCopy(t *testing.T) {
	t.Parallel()
	s := newSession(t, withProfile(newAnthropicProfile("claude-sonnet-4-5")), withAdapter(&fakeAdapter{name: "anthropic"}))
	finished := assistantThinkingTurn("anthropic", "claude-haiku-4-5", "claude-haiku-4-5")
	finished.Message.Content[0].Thinking.Text = "finished turn's reasoning"
	inFlight := assistantThinkingTurn("anthropic", "claude-haiku-4-5", "claude-haiku-4-5")
	inFlight.Message.Content[0].Thinking.Text = "in-flight turn's reasoning"
	s.mu.Lock()
	s.history = []schema.Turn{finished, inFlight}
	s.turnBoundaries.InFlight = 1
	s.mu.Unlock()
	folded := false
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.afterModelHistorySnapshot = func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if _, folded = s.publishFoldedHistory(len(s.history), s.historyRevision, []schema.Turn{inFlight}); folded {
				s.turnBoundaries.Shrink(2, 1, replay.Boundaries{})
			}
		}
	})

	var rt events.RoundTimings
	prepared, err := s.prepareModelRequestWithError(t.Context(), 1, &rt)
	history := prepared.history
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	if !folded {
		t.Fatal("test setup: the competing fold did not publish")
	}
	var thinking []string
	for _, msg := range history {
		for _, part := range msg.Content {
			if part.Kind == llm.ContentThinking {
				thinking = append(thinking, part.Thinking.Text)
			}
		}
	}
	if want := []string{"in-flight turn's reasoning"}; !slices.Equal(thinking, want) {
		t.Fatalf("request thinking = %q, want %q", thinking, want)
	}
}

// TestPrepareModelRequest_BaselineAppliedAtomicallyWithPublication pins
// publishFoldedHistory's contract in the inline path ("callers must hold s.mu
// across this call and, on success, whatever baseline correction follows"):
// the baseline init/correction must share the publish's critical section, or
// a competing fold's atomic publish+shrink pair landing between them is
// overwritten -- at round 0 a late absolute SET would stamp the stale
// pre-competitor length over the competitor's corrected boundary, leaving the
// N4 boundary past the end of the live history.
//
// The inline path parks at the post-publication seam; the competitor's
// publish+shrink pair (the exact atomic pair foldWithForceCompact performs)
// lands there; on release the inline path must NOT touch the baseline again
// -- it was already applied inside its own publication transaction, and the
// competitor's shrink then translated it.
func TestPrepareModelRequest_BaselineAppliedAtomicallyWithPublication(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual checkpoint fold
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "", nil }
	forcePressureAbove(t, s, 0.92) // > CheckpointThreshold(0.90): the round-0 fold actually folds

	parked := make(chan struct{})
	release := make(chan struct{})
	var flushes atomic.Int32
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldSideEffectsFlush = func() {
			if flushes.Add(1) == 1 {
				close(parked)
				<-release
			}
		}
	})

	var rt events.RoundTimings
	prepErr := make(chan error, 1)
	go func() {
		_, err := s.prepareModelRequestWithError(context.Background(), 0, &rt)
		prepErr <- err
	}()

	<-parked // the inline fold has published; its deferred side effects have not run

	// A competing fold's atomic publish+shrink pair lands in that window --
	// the same pair foldWithForceCompact commits under one s.mu hold.
	competingResult := []schema.Turn{
		schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\ncompetitor folded everything\n[END SUMMARY]")),
	}
	s.mu.Lock()
	snapLen := len(s.history)
	snapRevision := s.historyRevision
	_, publishedCompeting := s.publishFoldedHistory(snapLen, snapRevision, competingResult)
	if publishedCompeting {
		s.turnBoundaries.Shrink(snapLen, len(competingResult), replay.Boundaries{})
	}
	s.mu.Unlock()
	if !publishedCompeting {
		t.Fatal("test setup: the simulated competing publish itself unexpectedly conflicted")
	}

	close(release)
	if err := <-prepErr; err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}

	live := currentHistory(t, s)
	s.mu.Lock()
	gotBaseline := s.turnBoundaries.InFlight
	s.mu.Unlock()
	// Round 0's baseline points at the first turn of the in-flight turn --
	// nothing has been appended for it yet, so after the competitor's fold
	// (and its shrink translating the boundary) it must sit exactly at the
	// end of the live history, never past it.
	if gotBaseline != len(live) {
		t.Fatalf("replay.Boundaries.InFlight = %d with live history of %d turns; the inline path's late baseline write clobbered the competing fold's atomically-corrected boundary", gotBaseline, len(live))
	}
}

// TestFoldPublication_CompetingFoldsCommitTranscriptEntriesInPublishOrder
// pins the competing-folds half of the transcript transaction: compaction
// markers must land in publish order. If fold B could publish and commit its
// entries between fold A's publish and A's entries, A's marker would land
// after B's and ResumeHistory (anchored on the LAST marker) would resume A's
// stale summary -- so publication and transcript commit form one transaction.
func TestFoldPublication_CompetingFoldsCommitTranscriptEntriesInPublishOrder(t *testing.T) {
	t.Parallel()
	var summarizeCalls atomic.Int32
	s := newScriptedSummaryCompactSession(t, "fold-order-cheap", func(llm.Request) llm.Response {
		if summarizeCalls.Add(1) == 1 {
			return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nfold A summary\n[END SUMMARY]")}
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nfold B summary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): both folds actually fold

	parked := make(chan struct{})
	release := make(chan struct{})
	var flushes atomic.Int32
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldSideEffectsFlush = func() {
			if flushes.Add(1) == 1 {
				close(parked)
				<-release
			}
		}
	})

	errA := make(chan error, 1)
	go func() {
		errA <- s.Compact(context.Background()) // fold A: publishes first
	}()
	<-parked // fold A has published

	// Seed fresh post-A history past PreserveRecentTurns before fold B runs,
	// so B's fold is genuinely competing regardless of how much of A's
	// result the summarizer preserved: B must fold real content and produce
	// its own summary, not short-circuit over a too-short history.
	s.mu.Lock()
	for i := range 8 {
		s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("fresh post-A turn %d", i))))
	}
	s.mu.Unlock()

	if err := s.Compact(context.Background()); err != nil { // fold B: folds A's result + the fresh turns, publishes second
		t.Fatalf("Compact (B): %v", err)
	}

	close(release)
	if err := <-errA; err != nil {
		t.Fatalf("Compact (A): %v", err)
	}

	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(s.stateDir, s.id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	aMarker, bMarker := -1, -1
	for i, e := range data.Entries {
		if e.Turn.Kind != schema.TurnSummary {
			continue
		}
		if strings.Contains(e.Turn.Message.Text(), "fold A summary") {
			aMarker = i
		}
		if strings.Contains(e.Turn.Message.Text(), "fold B summary") {
			bMarker = i
		}
	}
	if aMarker < 0 || bMarker < 0 {
		t.Fatalf("both folds must produce summary markers (A entry index %d, B entry index %d) -- B's history was seeded past PreserveRecentTurns precisely so its fold is genuine", aMarker, bMarker)
	}
	if aMarker > bMarker {
		t.Fatalf("fold A's summary entry (index %d) landed after fold B's (index %d) despite A publishing first -- compaction markers out of publish order", aMarker, bMarker)
	}
	resumed := ResumeHistory(data.Entries)
	if len(resumed) == 0 {
		t.Fatal("resumed history is empty")
	}
	if got := resumed[0].Message.Text(); !strings.Contains(got, "fold B summary") {
		t.Fatalf("resume anchors on %q; fold B published last, so its summary must be the resume anchor -- fold A's transcript entries were committed out of publish order", got)
	}
}

// TestFoldPublication_ConcurrentAppendTranscriptEntryLandsAfterCompactionMarker
// pins the append half of the transcript transaction: a turn recorded
// (history append + transcript write, recordTurn's exact sequence) after the
// fold published must sequence its entry AFTER the compaction marker, since
// ResumeHistory anchors on the last marker and would otherwise discard it on
// restart.
func TestFoldPublication_ConcurrentAppendTranscriptEntryLandsAfterCompactionMarker(t *testing.T) {
	t.Parallel()
	s := newScriptedSummaryCompactSession(t, "append-order-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual fold

	inCommit := make(chan struct{})
	proceed := make(chan struct{})
	var commits atomic.Int32
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldTranscriptCommit = func() {
			if commits.Add(1) == 1 {
				close(inCommit)
				<-proceed
			}
		}
	})

	compactErr := make(chan error, 1)
	go func() {
		compactErr <- s.Compact(context.Background())
	}()
	<-inCommit // published; the fold's own transcript entries are not yet committed

	const concurrentText = "turn recorded after the fold published"
	turn := schema.NewTurn(schema.TurnUserInput, llm.User(concurrentText))
	// The recording goroutine's transcript write queues behind the
	// publication transaction's attentionMu hold, so the seam is released
	// before joining it — the lock, not goroutine scheduling, is what forces
	// its entry after the fold's markers. (The pre-fix red form of this test
	// completed the recording synchronously inside the window; the fix makes
	// that interleave impossible, which is the point.)
	recorded := make(chan struct{})
	go func() {
		s.recordTurn(turn, turn)
		close(recorded)
	}()

	close(proceed)
	<-recorded
	if err := <-compactErr; err != nil {
		t.Fatalf("Compact: %v", err)
	}

	if indexOfTurnText(currentHistory(t, s), concurrentText) < 0 {
		t.Fatal("test setup: the concurrently recorded turn is not in live history")
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(s.stateDir, s.id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	if indexOfTurnText(ResumeHistory(data.Entries), concurrentText) < 0 {
		t.Fatal("a turn recorded after the fold published is missing from the resumed history -- its transcript entry was sequenced before the compaction marker")
	}
}

// TestFoldPublication_TurnRecordedDuringFoldSurvivesRestart pins merge-back
// durability: a turn recorded (history append + transcript entry) WHILE the
// fold runs lands its entry before the later compaction marker, and
// publishFoldedHistory merges it into live history past the fold result --
// since ResumeHistory anchors on the LAST marker, the publication transaction
// must leave merged-back turns durably represented after the fold's marker or
// they vanish on restart.
func TestFoldPublication_TurnRecordedDuringFoldSurvivesRestart(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var calls atomic.Int32
	s := newScriptedSummaryCompactSession(t, "merge-back-restart-cheap", func(llm.Request) llm.Response {
		if calls.Add(1) == 1 {
			close(entered)
			<-proceed
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual fold

	compactErr := make(chan error, 1)
	go func() {
		compactErr <- s.Compact(context.Background()) // blocks inside Layer 2, past its unlocked snapshot
	}()
	<-entered // the fold is mid-flight; nothing is locked

	const concurrentText = "turn recorded while the fold was running"
	turn := schema.NewTurn(schema.TurnUserInput, llm.User(concurrentText))
	s.recordTurn(turn, turn) // completes fully: history append + transcript entry, both before the fold publishes

	close(proceed)
	if err := <-compactErr; err != nil {
		t.Fatalf("Compact: %v", err)
	}

	if indexOfTurnText(currentHistory(t, s), concurrentText) < 0 {
		t.Fatal("test setup: the merge-back did not carry the concurrently recorded turn into live history")
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(s.stateDir, s.id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	resumed := ResumeHistory(data.Entries)
	if indexOfTurnText(resumed, concurrentText) < 0 {
		t.Fatal("a turn recorded during the fold survives in live history but is missing from the resumed history -- merged-back turns must be durably represented after the compaction marker")
	}
	count := 0
	for _, rt := range resumed {
		if rt.Message.Text() == concurrentText {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("the merged-back turn appears %d times in the resumed history, want exactly 1", count)
	}
}

// assertBoundariesTrackMarkedTurn asserts both paired boundaries point at the
// marked in-flight turn's ACTUAL position in the current history — the
// ground-truth-by-content convention this branch's baseline tests share.
func assertBoundariesTrackMarkedTurn(t *testing.T, s *Session, markerText string) {
	t.Helper()
	want := indexOfTurnText(currentHistory(t, s), markerText)
	if want < 0 {
		t.Fatalf("marked in-flight turn %q missing from history — test setup invalid", markerText)
	}
	s.mu.Lock()
	got := s.turnBoundaries
	s.mu.Unlock()
	if got.InFlight != want || got.Image != want {
		t.Fatalf("boundaries = (in-flight %d, image %d), want %d (the marked in-flight turn's actual position) — the mid-history mutation shifted indexes without moving both boundaries", got.InFlight, got.Image, want)
	}
}

// TestHistoryRepair_InsertionBeforeBaselineShiftsBaseline pins the insertion
// half of boundary tracking: orphaned-tool-result repair splices a synthetic
// result turn at the orphaned call's position, and an insertion at or before
// the N4 boundary shifts every in-flight turn right by one -- the baseline
// must move with them, atomically with the mutation, in the same locked
// section (bumping historyRevision alone only protects concurrent folds).
func TestHistoryRepair_InsertionBeforeBaselineShiftsBaseline(t *testing.T) {
	t.Parallel()
	const marker = "in-flight marker turn"
	orphanTurn := func() schema.Turn {
		return schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "running a tool"},
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "shell", Arguments: json.RawMessage(`{}`), Type: "function"}},
		}})
	}

	t.Run("insertion strictly before the boundary", func(t *testing.T) {
		t.Parallel()
		s := newTestSession(t)
		s.mu.Lock()
		s.history = []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("start")),
			orphanTurn(),
			schema.NewTurn(schema.TurnUserInput, llm.User(marker)),
			schema.NewTurn(schema.TurnUserInput, llm.User("in-flight tail")),
		}
		s.turnBoundaries = replay.Boundaries{InFlight: 2, Image: 2} // the marked turn opens the in-flight region
		s.mu.Unlock()

		if repairs := s.repairOrphanedToolResults(context.Background(), "baseline shift test"); repairs != 1 {
			t.Fatalf("repairs = %d, want 1 — test setup invalid", repairs)
		}
		assertBoundariesTrackMarkedTurn(t, s, marker)
	})

	t.Run("insertion exactly at the boundary", func(t *testing.T) {
		t.Parallel()
		// The orphaned call is the LAST pre-boundary turn, so its synthetic
		// result lands exactly at the boundary index. It completes
		// pre-boundary content, so the boundary must still move past it.
		s := newTestSession(t)
		s.mu.Lock()
		s.history = []schema.Turn{
			orphanTurn(),
			schema.NewTurn(schema.TurnUserInput, llm.User(marker)),
		}
		s.turnBoundaries = replay.Boundaries{InFlight: 1, Image: 1}
		s.mu.Unlock()

		if repairs := s.repairOrphanedToolResults(context.Background(), "baseline shift test"); repairs != 1 {
			t.Fatalf("repairs = %d, want 1 — test setup invalid", repairs)
		}
		assertBoundariesTrackMarkedTurn(t, s, marker)
	})

	t.Run("insertion after the image boundary leaves image", func(t *testing.T) {
		t.Parallel()
		s := newTestSession(t)
		s.mu.Lock()
		s.history = []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("opening")),
			orphanTurn(),
			schema.NewTurn(schema.TurnUserInput, llm.User(marker)),
		}
		// Opening sits at index 0, so image stays one past it (index 1); the
		// synthetic result lands at index 2, before the in-flight marker.
		s.turnBoundaries = replay.Boundaries{InFlight: 2, Image: 1}
		s.mu.Unlock()

		if repairs := s.repairOrphanedToolResults(context.Background(), "baseline shift test"); repairs != 1 {
			t.Fatalf("repairs = %d, want 1 — test setup invalid", repairs)
		}
		history := currentHistory(t, s)
		wantInFlight := indexOfTurnText(history, marker)
		if wantInFlight < 0 {
			t.Fatalf("marked in-flight turn %q missing from history — test setup invalid", marker)
		}
		s.mu.Lock()
		got := s.turnBoundaries
		s.mu.Unlock()
		if got.InFlight != wantInFlight || got.Image != 1 {
			t.Fatalf("boundaries after repair = (in-flight %d, image %d), want (%d, 1)", got.InFlight, got.Image, wantInFlight)
		}
	})
}

// TestAttentionTurnBoundaryShifts pins paired-boundary tracking for delegate
// attention history mutations: restoring a missing attention turn inserts it
// at its delivery-order position, and removing an unverified one deletes it.
// Each mutation must move the N4 in-flight boundary and the image-ownership
// baseline atomically, in the same locked section (a revision bump only
// protects concurrent folds) — and only for a shift strictly before the given
// boundary (an insertion at image or deletion of the first in-flight turn
// leaves that boundary correct).
func TestAttentionTurnBoundaryShifts(t *testing.T) {
	t.Parallel()
	const marker = "in-flight marker turn"
	attentionTurn := func(id, text string) schema.Turn {
		turn := schema.NewTurn(schema.TurnSteering, llm.User(text))
		turn.AttentionID = id
		return turn
	}

	t.Run("insertion strictly before both boundaries", func(t *testing.T) {
		t.Parallel()
		s := newTestSession(t)
		resident := attentionTurn("resident", "resident attention")
		incoming := attentionTurn("incoming", "incoming attention")
		s.mu.Lock()
		s.history = []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("older")),
			resident,
			schema.NewTurn(schema.TurnUserInput, llm.User("opening")),
			schema.NewTurn(schema.TurnUserInput, llm.User(marker)),
		}
		// Opening sits at index 2; both boundaries start one past it (index 3).
		s.turnBoundaries = replay.Boundaries{InFlight: 3, Image: 3}
		s.mu.Unlock()

		if err := s.retainDelegateAttentionTurn(incoming, resident); err != nil {
			t.Fatalf("retainDelegateAttentionTurn: %v", err)
		}
		assertBoundariesTrackMarkedTurn(t, s, marker)
		if got := indexOfTurnText(currentHistory(t, s), "opening"); got < 0 || got+1 != 4 {
			t.Fatalf("opening turn at %d, want index 3 (one past it at 4) — test setup invalid", got)
		}
	})

	t.Run("insertion at the image boundary leaves image", func(t *testing.T) {
		t.Parallel()
		s := newTestSession(t)
		resident := attentionTurn("resident", "resident attention")
		incoming := attentionTurn("incoming", "incoming attention")
		s.mu.Lock()
		s.history = []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("opening")),
			resident,
			schema.NewTurn(schema.TurnUserInput, llm.User(marker)),
		}
		// The image boundary sits one past opening (index 1); the in-flight
		// boundary opens past resident at the marked turn (index 2).
		s.turnBoundaries = replay.Boundaries{InFlight: 2, Image: 1}
		s.mu.Unlock()

		if err := s.retainDelegateAttentionTurn(incoming, resident); err != nil {
			t.Fatalf("retainDelegateAttentionTurn: %v", err)
		}
		history := currentHistory(t, s)
		wantInFlight := indexOfTurnText(history, marker)
		wantImage := indexOfTurnText(history, "opening") + 1
		s.mu.Lock()
		got := s.turnBoundaries
		s.mu.Unlock()
		if got.InFlight != wantInFlight || got.Image != wantImage {
			t.Fatalf("boundaries after insertion = (in-flight %d, image %d), want (%d, %d)", got.InFlight, got.Image, wantInFlight, wantImage)
		}
	})

	t.Run("deletion strictly before the boundary", func(t *testing.T) {
		t.Parallel()
		s := newTestSession(t)
		unverified := attentionTurn("att-r6", "unverified delegate attention")
		s.mu.Lock()
		s.history = []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("start")),
			unverified,
			schema.NewTurn(schema.TurnUserInput, llm.User(marker)),
		}
		s.turnBoundaries = replay.Boundaries{InFlight: 2, Image: 2}
		s.mu.Unlock()

		s.removeUnverifiedDelegateAttentionTurn(unverified)
		assertBoundariesTrackMarkedTurn(t, s, marker)
	})

	t.Run("deletion at the boundary leaves it alone", func(t *testing.T) {
		t.Parallel()
		s := newTestSession(t)
		unverified := attentionTurn("att-r6", "unverified delegate attention")
		s.mu.Lock()
		s.history = []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("start")),
			schema.NewTurn(schema.TurnUserInput, llm.User("pre-boundary tail")),
			unverified, // the first in-flight turn
		}
		s.turnBoundaries = replay.Boundaries{InFlight: 2, Image: 2}
		s.mu.Unlock()

		s.removeUnverifiedDelegateAttentionTurn(unverified)
		s.mu.Lock()
		got := s.turnBoundaries
		s.mu.Unlock()
		if got.InFlight != 2 || got.Image != 2 {
			t.Fatalf("boundaries = (in-flight %d, image %d) after deleting the first in-flight turn, want (2, 2) (unchanged)", got.InFlight, got.Image)
		}
	})
}

// toolResultContents collects the string contents of every tool-result part
// across turns, for content-level assertions on projected transcripts.
func toolResultContents(turns []schema.Turn) []string {
	var contents []string
	for _, t := range turns {
		for _, part := range t.Message.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil {
				if str, ok := part.ToolResult.Content.(string); ok {
					contents = append(contents, str)
				}
			}
		}
	}
	return contents
}

// TestFoldPublication_MergedTailRewriteUsesPersistedForm pins the merged-tail
// rewrite's projection contract: tool results deliberately diverge —
// projectToolResultsForTranscript persists a bounded re-read placeholder in
// place of private API-log evidence, and durable delegate tool results
// carry DelegateDeliveryCommits only on the persisted form. Rewriting the
// live form would leak private evidence into the durable transcript and drop
// the delivery metadata, so the rewrite reuses the exact persisted
// counterpart the pair originally wrote.
func TestFoldPublication_MergedTailRewriteUsesPersistedForm(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var calls atomic.Int32
	s := newScriptedSummaryCompactSession(t, "persisted-form-cheap", func(llm.Request) llm.Response {
		if calls.Add(1) == 1 {
			close(entered)
			<-proceed
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual fold

	compactErr := make(chan error, 1)
	go func() {
		compactErr <- s.Compact(context.Background()) // blocks inside Layer 2, past its unlocked snapshot
	}()
	<-entered // the fold is mid-flight; nothing is locked

	const secret = "SECRET-API-LOG-EVIDENCE-r7"
	const placeholder = "PLACEHOLDER-RE-READ-HANDLE-r7"
	live := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
		Kind:       llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{ToolCallID: "c-r7", Name: "read_session_transcript", Content: secret},
	}}})
	persisted := live
	persisted.Message = llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{
		Kind:       llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{ToolCallID: "c-r7", Name: "read_session_transcript", Content: placeholder},
	}}}
	persisted.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{ToolCallID: "c-r7", DeliveryID: "d-r7"}}
	s.recordTurn(live, persisted) // the divergent pair, recorded while the fold runs

	close(proceed)
	if err := <-compactErr; err != nil {
		t.Fatalf("Compact: %v", err)
	}

	// The model-facing live history keeps the evidence.
	foundLiveSecret := false
	for _, c := range toolResultContents(currentHistory(t, s)) {
		if c == secret {
			foundLiveSecret = true
		}
	}
	if !foundLiveSecret {
		t.Fatal("test setup: the live history no longer carries the private evidence")
	}

	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(s.stateDir, s.id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	var entryTurns []schema.Turn
	for _, e := range data.Entries {
		entryTurns = append(entryTurns, e.Turn)
	}
	for _, c := range toolResultContents(entryTurns) {
		if c == secret {
			t.Fatal("private API-log evidence leaked into the durable transcript -- the merged-tail rewrite must persist the projected (placeholder) form, never the live form")
		}
	}

	resumed := ResumeHistory(data.Entries)
	var resumedMatches []schema.Turn
	for _, rt := range resumed {
		for _, c := range toolResultContents([]schema.Turn{rt}) {
			if c == placeholder {
				resumedMatches = append(resumedMatches, rt)
			}
		}
	}
	if len(resumedMatches) != 1 {
		t.Fatalf("projected tool result appears %d times in the resumed history, want exactly 1", len(resumedMatches))
	}
	if len(resumedMatches[0].DelegateDeliveryCommits) != 1 || resumedMatches[0].DelegateDeliveryCommits[0].DeliveryID != "d-r7" {
		t.Fatalf("the rewritten copy lost the persisted form's DelegateDeliveryCommits: %#v", resumedMatches[0].DelegateDeliveryCommits)
	}
}

// TestFoldPublication_AttentionTurnRemovedMidTransactionNotResurrected pins
// the rewrite against attention-turn resurrection:
// removeUnverifiedDelegateAttentionTurn (which takes only s.mu) can delete a
// merged-back attention turn between publish and the merged-tail rewrite, and
// a rewrite that persisted it after the marker would resurrect, on resume, a
// turn whose durability verification had FAILED. Attention turns
// enter live history without a session-transcript pair (their durability is
// owned by the attention transcript machinery and their restart path is the
// attention re-fold), so the rewrite must never manufacture
// session-transcript entries for them at all.
func TestFoldPublication_AttentionTurnRemovedMidTransactionNotResurrected(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var calls atomic.Int32
	s := newScriptedSummaryCompactSession(t, "attn-resurrect-cheap", func(llm.Request) llm.Response {
		if calls.Add(1) == 1 {
			close(entered)
			<-proceed
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual fold

	inCommit := make(chan struct{})
	proceedCommit := make(chan struct{})
	var commits atomic.Int32
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldTranscriptCommit = func() {
			if commits.Add(1) == 1 {
				close(inCommit)
				<-proceedCommit
			}
		}
	})

	compactErr := make(chan error, 1)
	go func() {
		compactErr <- s.Compact(context.Background())
	}()
	<-entered // mid-fold, past the snapshot

	const attnText = "unverified delegate attention r7"
	unverified := schema.NewTurn(schema.TurnSteering, llm.User(attnText))
	unverified.AttentionID = "att-r7"
	s.mu.Lock()
	s.history = append(s.history, unverified) // models retainDelegateAttentionTurn: history only, no session-transcript pair
	s.mu.Unlock()

	close(proceed)
	<-inCommit // published; the merged tail has not been written

	s.removeUnverifiedDelegateAttentionTurn(unverified) // durability verification failed: the turn must vanish

	close(proceedCommit)
	if err := <-compactErr; err != nil {
		t.Fatalf("Compact: %v", err)
	}

	if indexOfTurnText(currentHistory(t, s), attnText) >= 0 {
		t.Fatal("test setup: the removed attention turn is still in live history")
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(s.stateDir, s.id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	for _, e := range data.Entries {
		if e.Turn.Message.Text() == attnText {
			t.Fatal("the removed (durability-unverified) attention turn was written to the session transcript by the merged-tail rewrite -- it resurrects on resume")
		}
	}
}

// TestFoldPublication_StaleFoldFlushDoesNotOverrideNewerFoldNaming pins
// deferred-effect ordering: fold A publishes and parks before its deferred
// flush; fold B publishes AND flushes (launching the compaction namer for B's
// newer summary); when A's stale flush runs it must not launch the namer for
// A's older summary -- compaction naming is last-write-wins, so deferred
// last-write-wins effects are superseded by publication order.
func TestFoldPublication_StaleFoldFlushDoesNotOverrideNewerFoldNaming(t *testing.T) {
	t.Parallel()
	var summarizeCalls atomic.Int32
	s := newScriptedSummaryCompactSession(t, "stale-namer-cheap", func(llm.Request) llm.Response {
		if summarizeCalls.Add(1) == 1 {
			return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nfold A summary\n[END SUMMARY]")}
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nfold B summary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): both folds actually fold

	var nameMu sync.Mutex
	var namedTexts []string
	s.nameSessionFromTextFunc = func(_ context.Context, _, text string) error {
		nameMu.Lock()
		namedTexts = append(namedTexts, text)
		nameMu.Unlock()
		return nil
	}

	parked := make(chan struct{})
	release := make(chan struct{})
	var flushes atomic.Int32
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldSideEffectsFlush = func() {
			if flushes.Add(1) == 1 {
				close(parked)
				<-release
			}
		}
	})

	errA := make(chan error, 1)
	go func() {
		errA <- s.Compact(context.Background()) // fold A: publishes, then parks before its deferred flush
	}()
	<-parked // A has published; its flush has not run

	if err := s.Compact(context.Background()); err != nil { // fold B: publishes AND flushes in that window
		t.Fatalf("Compact (B): %v", err)
	}

	close(release)
	if err := <-errA; err != nil {
		t.Fatalf("Compact (A): %v", err)
	}
	s.Close() // joins the namer goroutines

	// The summarizer wraps the scripted response in its own envelope, so the
	// summary-turn text embeds the marker rather than equaling it. B's
	// checkpoint carries A's summary forward too, so only a summary turn's
	// own text identifies its fold (isFoldSummaryText).
	nameMu.Lock()
	defer nameMu.Unlock()
	sawB := false
	for _, text := range namedTexts {
		if isFoldSummaryText(text, "fold A summary") {
			t.Fatalf("fold A's stale flush launched the compaction namer for A's older summary after fold B had already flushed -- last-write-wins naming lets A overwrite B (named texts: %q)", namedTexts)
		}
		if isFoldSummaryText(text, "fold B summary") {
			sawB = true
		}
	}
	if !sawB {
		t.Fatalf("fold B's summary never reached the namer; named texts: %q", namedTexts)
	}
}

// TestFoldPublication_NamerCompletingAfterNewerFoldFlushDoesNotOverride pins
// the completion-side half of the staleness gate: the flush-time check alone
// runs when a flush STARTS, so if fold A publishes and starts its flush
// (launching its async compaction-namer goroutine) BEFORE fold B publishes,
// A's launch passes the start-time gate — and A's namer could then FINISH
// after B's, overwriting B's newer name. The suppression must also bind at
// COMPLETION time: the naming goroutine re-checks the newest published fold
// revision, under the same lock hold that applies the name, immediately
// before applying its result.
func TestFoldPublication_NamerCompletingAfterNewerFoldFlushDoesNotOverride(t *testing.T) {
	t.Parallel()
	const provider = "namer-completion-cheap"
	var summarizeCalls atomic.Int32
	s := newScriptedSummaryCompactSession(t, provider, func(llm.Request) llm.Response {
		if summarizeCalls.Add(1) == 1 {
			return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nfold A summary\n[END SUMMARY]")}
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nfold B summary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): both folds actually fold

	// The REAL namer path (no nameSessionFromTextFunc seam): the completion
	// gate sits between the namer LLM call returning and the name applying,
	// so the test scripts the namer client itself. A's summary-naming call
	// parks; checkpoint-naming calls return an empty name (a namer error,
	// applying nothing); B's returns immediately.
	aNamerIn := make(chan struct{})
	releaseANamer := make(chan struct{})
	var aParked sync.Once
	namerClient := llm.NewClient()
	namerClient.Register(&agenttest.ScriptedAdapter{Provider: provider, Responder: func(req llm.Request) llm.Response {
		var reqText strings.Builder
		for _, m := range req.Messages {
			reqText.WriteString(m.Text())
		}
		switch {
		// B's checkpoint carries A's summary forward; checkpoint naming
		// still answers empty, whatever summaries it carries.
		case strings.Contains(reqText.String(), "[CONTEXT CHECKPOINT]"):
			return llm.Response{Message: llm.Assistant(namerRefreshResponse(req, ""))}
		case strings.Contains(reqText.String(), "fold A summary"):
			aParked.Do(func() {
				close(aNamerIn)
				<-releaseANamer
			})
			return llm.Response{Message: llm.Assistant(namerRefreshResponse(req, "name-A"))}
		case strings.Contains(reqText.String(), "fold B summary"):
			return llm.Response{Message: llm.Assistant(namerRefreshResponse(req, "name-B"))}
		default:
			return llm.Response{Message: llm.Assistant(namerRefreshResponse(req, ""))}
		}
	}})
	updateSessionTestConfig(s, func(cfg *testConfig) { cfg.namerClient = namerClient })

	nameChanges := make(chan events.SessionNameChangedData, 8)
	go func() {
		defer close(nameChanges)
		for ev := range s.Events() {
			if d, ok := ev.Data.(events.SessionNameChangedData); ok {
				nameChanges <- d
			}
		}
	}()

	if err := s.Compact(context.Background()); err != nil { // fold A: publishes, flushes, launches its namer
		t.Fatalf("Compact (A): %v", err)
	}
	<-aNamerIn // A's summary namer is mid-LLM-call, past the start-time gate

	if err := s.Compact(context.Background()); err != nil { // fold B: publishes and flushes while A's namer is in flight
		t.Fatalf("Compact (B): %v", err)
	}
	if d := <-nameChanges; d.Name != "name-B" {
		t.Fatalf("first applied name = %q, want fold B's name-B", d.Name)
	}

	close(releaseANamer) // A's namer completes AFTER B's newer fold flushed and named

	// Join A's namer goroutine — application decision included — WITHOUT
	// closing the session: Close sets the closing state first, and the apply
	// path's closingOrClosedLocked guard would then suppress A's stale apply
	// for the wrong reason, masking the race this test exists to pin.
	s.sendersWG.Wait()

	s.mu.Lock()
	finalName := s.naming.Status().Name
	s.mu.Unlock()
	if finalName != "name-B" {
		t.Fatalf("final session name = %q after fold A's namer completed post-B; fold B published later, so its name must survive", finalName)
	}
}

// TestPrepareModelRequest_PublishedHistoryNotAliasedToLiveHistory pins the
// invariant that the request expands a SNAPSHOT of the published history,
// never the live array: replay.Expand iterates a message source with no lock
// held, while delegate-attention delivery rewrites s.history IN PLACE under
// s.mu (retainDelegateAttentionTurn's s.history[index] = turn;
// removeUnverifiedDelegateAttentionTurn's element shift), so an aliased
// expansion reads turns being rewritten underneath it and a torn multi-word
// schema.Turn corrupts model input.
//
// The oracle is a structural probe, not the race detector: whether a
// concurrent write happens to land inside replay.Expand's few-microsecond
// iteration is scheduler luck, so a race window cannot assert this
// invariant. The probe replaces one element of the live array at a
// deterministic point — after the round has taken its snapshot and before
// it expands — and requires the expanded request not to observe the
// replacement. An alias sees the write every time; a copy cannot see it at
// all.
func TestPrepareModelRequest_PublishedHistoryNotAliasedToLiveHistory(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "", nil }
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual checkpoint fold

	// A retained delegate-attention turn seeded inside the preserved window,
	// so it survives the fold INTO the published slice — the exact region
	// the in-place retain replacement then keeps rewriting.
	attn := schema.NewTurn(schema.TurnSteering, llm.User("retained delegate attention, aliasing probe"))
	attn.AttentionID = "att-published-history-alias"
	s.mu.Lock()
	s.history = append(s.history, attn)
	s.mu.Unlock()

	forcePressureAbove(t, s, 0.92) // > CheckpointThreshold(0.90): the round-1 fold folds and publishes

	// The probe lands on the checkpoint turn the fold publishes at index 0: a
	// projected turn, so an aliased expansion carries its text, and a turn no
	// other seam of this fixture rewrites.
	const probe = "live-history-write-observed-by-request"
	probed := false
	var firstKind schema.TurnKind
	updateSessionTestConfig(s, func(cfg *testConfig) {
		// Runs in the request's own goroutine, after the round snapshotted
		// history and before it expands it. Same goroutine, after the
		// snapshot, with no lock in between: this is an aliasing probe, not a
		// timing race, so it cannot pass by losing a schedule.
		cfg.afterModelHistorySnapshot = func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if len(s.history) > 0 {
				firstKind = s.history[0].Kind
				s.history[0] = schema.NewTurn(schema.TurnCheckpoint, llm.User(probe))
				probed = true
			}
		}
	})

	var rt events.RoundTimings
	prepared, err := s.prepareModelRequestWithError(context.Background(), 1, &rt)
	history := prepared.history
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}

	if !probed {
		t.Fatal("afterModelHistorySnapshot never ran: the probe never reached the snapshot it exists to test")
	}
	// The probe must land on the fold's published array, not the pre-fold one:
	// a fold that did not publish would leave the seeded user turn at index 0,
	// and an alias caught there would not be the published-history aliasing
	// this test exists to pin.
	if firstKind != schema.TurnCheckpoint {
		t.Fatalf("the round snapshotted history whose first turn is %q, not the fold's checkpoint: no fold published, so the probe never reached the aliasing this test exists to catch", firstKind)
	}
	// Prove the triggering scenario ran: the live element really was replaced,
	// so a request that shares its storage would have to see the probe.
	s.mu.Lock()
	resident := s.history[0].Message.Text()
	attnResident := false
	for _, turn := range s.history {
		if turn.AttentionID == attn.AttentionID {
			attnResident = true
			break
		}
	}
	s.mu.Unlock()
	if !strings.Contains(resident, probe) {
		t.Fatalf("s.history[0] = %q, want the probe: the live element was not replaced, so the request could not have observed it", resident)
	}
	if !attnResident {
		t.Fatal("the retained delegate-attention turn left the live history: the fixture no longer represents the in-place-write scenario")
	}

	presentedAttention := false
	for _, msg := range history {
		if strings.Contains(msg.Text(), probe) {
			t.Fatalf("the request expanded a turn written to the live history after its snapshot: the published history is aliased to s.history instead of copied out of it, so an in-place delegate-attention write would tear a turn under this read")
		}
		if strings.Contains(msg.Text(), attn.Message.Text()) {
			presentedAttention = true
		}
	}
	if !presentedAttention {
		t.Fatal("the expanded request does not carry the retained delegate-attention turn: the fixture did not reach the request")
	}
}

// TestFoldPublication_OlderFoldFlushSuppressedByNewerPublication pins the
// staleness gate's binding to PUBLICATION order rather than FLUSH order: a
// gate that advanced as flushes ran would let an older fold whose deferred
// flush runs while a newer fold is published-but-not-yet-flushed sail
// through and fire its last-write-wins effects — a stale compaction-namer
// launch (transiently applying the older name) and stale task/artifact
// steering. Once a newer fold has published, an older fold's flush runs none
// of its last-write-wins effects, regardless of which flush happens first —
// and the newest-published fold's own flush can never be suppressed by an
// older one's. (The inverse — the newer flush marked superseded by the
// older's — cannot occur with the strict '<' comparison and
// publication-monotone stamps.)
func TestFoldPublication_OlderFoldFlushSuppressedByNewerPublication(t *testing.T) {
	t.Parallel()
	var summarizeCalls atomic.Int32
	s := newScriptedSummaryCompactSession(t, "pub-order-gate-cheap", func(llm.Request) llm.Response {
		if summarizeCalls.Add(1) == 1 {
			return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nfold A summary\n[END SUMMARY]")}
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nfold B summary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): both folds actually fold

	// Launch-granularity observable: the flush gate suppresses BEFORE the
	// namer launch, so a suppressed fold never reaches this seam.
	var nameMu sync.Mutex
	var namedTexts []string
	s.nameSessionFromTextFunc = func(_ context.Context, _, text string) error {
		nameMu.Lock()
		namedTexts = append(namedTexts, text)
		nameMu.Unlock()
		return nil
	}

	aParked := make(chan struct{})
	releaseA := make(chan struct{})
	bParked := make(chan struct{})
	releaseB := make(chan struct{})
	var flushes atomic.Int32
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldSideEffectsFlush = func() {
			switch flushes.Add(1) {
			case 1:
				close(aParked)
				<-releaseA
			case 2:
				close(bParked)
				<-releaseB
			}
		}
	})

	errA := make(chan error, 1)
	go func() {
		errA <- s.Compact(context.Background()) // fold A: publishes first, parks before its flush
	}()
	<-aParked // A (older) has published; its deferred flush has not run

	errB := make(chan error, 1)
	go func() {
		errB <- s.Compact(context.Background()) // fold B: publishes second, parks before its flush
	}()
	<-bParked // B (newer) has published; neither flush has run

	close(releaseA) // the OLDER fold's flush runs first
	if err := <-errA; err != nil {
		t.Fatalf("Compact (A): %v", err)
	}

	close(releaseB) // then the newer fold's flush
	if err := <-errB; err != nil {
		t.Fatalf("Compact (B): %v", err)
	}
	s.Close() // joins the namer goroutines so every launch has recorded

	nameMu.Lock()
	defer nameMu.Unlock()
	sawB := false
	for _, text := range namedTexts {
		if isFoldSummaryText(text, "fold A summary") {
			t.Fatalf("fold A's flush, running after fold B had already PUBLISHED, launched the compaction namer for A's older summary -- last-write-wins suppression must bind to publication order, not flush order (named texts: %q)", namedTexts)
		}
		if isFoldSummaryText(text, "fold B summary") {
			sawB = true
		}
	}
	if !sawB {
		t.Fatalf("the newest-published fold's own flush must never be suppressed: fold B's summary never reached the namer (named texts: %q)", namedTexts)
	}
}

// compactionEmitFunc is stageCompactionEffects for a test driving the
// staged-effects machinery directly, OUTSIDE a publication transaction: the
// returned commit closure performs the full commit immediately — the note
// claim (under s.mu), the transcript commit (under attentionMu), and then
// the deferred flush.
//
// It lives in test code deliberately: its phases
// run under SEPARATE lock acquisitions, s.mu before attentionMu — the
// inverse of publishFoldTransaction's atomic attentionMu→s.mu nesting — so
// a stray production caller could deadlock against a fold publisher and
// would reopen the publish/claim/transcript races the transaction closes.
// Keeping it out of the production surface makes that caller impossible;
// production publishers use stageCompactionEffects + publishFoldTransaction.
func (s *Session) compactionEmitFunc(ctx context.Context, history *[]schema.Turn) (context.Context, func(events.EventKind, events.EventData), func(), func() foldInjection) {
	ctx, emitFn, commit, foldInjected := s.stageCompactionEffects(ctx, history, triggerAuto, "")
	commitNow := func() {
		s.mu.Lock()
		commit.claimNoteLocked()
		commit.publishedRevision = s.historyRevision
		commit.actualCompaction = commit.stagedCompactionCount() > 0
		s.mu.Unlock()
		s.attentionMu.Lock()
		artifacts, steering := commit.stageTranscriptLocked()
		var records []transcript.Placed
		for _, turn := range slices.Concat(artifacts, steering) {
			records = append(records, transcript.Placed{Turn: turn, Place: transcript.PlaceSession})
		}
		if err := s.recordCommitLocked(records); err != nil {
			panic(err)
		}
		s.attentionMu.Unlock()
		commit.flush()
	}
	return ctx, emitFn, commitNow, func() foldInjection {
		injected, _ := foldInjected()
		return injected
	}
}

// TestFoldPublication_NamerGateEvaluationRacesPublication overlaps an async
// namer's completion-gate evaluation (the newestPublishedFoldRevision read
// that decides supersession) with a stream of fold publications (the field's
// writes) and lets the race detector adjudicate. The read's safety is
// lexical: the comparison lives inside applySessionNameResult's locked
// apply body, not in a closure whose lock coverage is only a contract of
// the call site. This test must run -race-clean; it exists so any future
// drift that moves the gate evaluation outside the applying lock hold is
// caught immediately.
func TestFoldPublication_NamerGateEvaluationRacesPublication(t *testing.T) {
	t.Parallel()
	const provider = "gate-race-cheap"
	var summarizeCalls atomic.Int32
	s := newScriptedSummaryCompactSession(t, provider, func(llm.Request) llm.Response {
		n := summarizeCalls.Add(1)
		return llm.Response{Message: llm.Assistant(fmt.Sprintf("[CONTEXT SUMMARY]\n## Progress\nfold %d summary\n[END SUMMARY]", n))}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): fold 1 actually folds

	// Real namer path: fold 1's summary-naming call parks mid-LLM-call, so
	// its completion-gate evaluation can be released to run concurrently
	// with later publications; every other naming call answers immediately.
	aNamerIn := make(chan struct{})
	releaseANamer := make(chan struct{})
	var aParked sync.Once
	namerClient := llm.NewClient()
	namerClient.Register(&agenttest.ScriptedAdapter{Provider: provider, Responder: func(req llm.Request) llm.Response {
		var reqText strings.Builder
		for _, m := range req.Messages {
			reqText.WriteString(m.Text())
		}
		if strings.Contains(reqText.String(), "fold 1 summary") {
			aParked.Do(func() {
				close(aNamerIn)
				<-releaseANamer
			})
		}
		return llm.Response{Message: llm.Assistant(namerRefreshResponse(req, "gate-race-name"))}
	}})
	updateSessionTestConfig(s, func(cfg *testConfig) { cfg.namerClient = namerClient })

	if err := s.Compact(context.Background()); err != nil { // fold 1: publishes, flushes, launches its namer
		t.Fatalf("Compact (1): %v", err)
	}
	<-aNamerIn // fold 1's namer is mid-call; its gate evaluation is still ahead

	// Hammer further publications (each writes newestPublishedFoldRevision
	// under the transaction's s.mu) while releasing the parked namer, so its
	// gate read overlaps the writes.
	hammerDone := make(chan error, 1)
	go func() {
		for range 25 {
			if err := s.Compact(context.Background()); err != nil {
				hammerDone <- err
				return
			}
		}
		hammerDone <- nil
	}()
	close(releaseANamer)

	if err := <-hammerDone; err != nil {
		t.Fatalf("hammer Compact: %v", err)
	}
	s.sendersWG.Wait() // join every namer goroutine, gate evaluations included
}

// TestFoldPublication_ConcurrentFoldsShareNoCompactionMeta pins per-call
// compaction metadata: a fold publisher that wrote the SHARED contextMgr.Meta
// field (slice fields included) before folding, with the fold layers reading
// it mid-fold, would race another publisher's mid-fold reads — the
// publication model deliberately allows concurrent folds. Compaction
// metadata must be per-call (threaded through the fold's context by
// stageCompactionEffects), leaving no shared field for publishers to touch.
// The race detector is the red signal; the marker assertion guards that the
// per-call meta actually reaches the checkpoint content.
func TestFoldPublication_ConcurrentFoldsShareNoCompactionMeta(t *testing.T) {
	t.Parallel()
	var summarizeCalls atomic.Int32
	s := newScriptedSummaryCompactSession(t, "meta-race-cheap", func(llm.Request) llm.Response {
		n := summarizeCalls.Add(1)
		return llm.Response{Message: llm.Assistant(fmt.Sprintf("[CONTEXT SUMMARY]\n## Progress\nfold %d summary\n[END SUMMARY]", n))}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): the prep fold actually folds

	entered := make(chan struct{})
	proceed := make(chan struct{})
	var parked sync.Once
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
		parked.Do(func() {
			close(entered)
			<-proceed
		})
		return "", nil
	}
	forcePressureAbove(t, s, 0.92) // > CheckpointThreshold(0.90): the fold and the elicit seam both fire

	var rt events.RoundTimings
	prepErr := make(chan error, 1)
	go func() {
		_, err := s.prepareModelRequestWithError(context.Background(), 1, &rt)
		prepErr <- err
	}()
	<-entered // prep's fold is committed; its compaction-meta reads are still ahead

	// Hammer competing Compacts (each historically re-wrote contextMgr.Meta
	// on entry) across prep's mid-fold meta reads. Total publication-race
	// losses are expected under this contention and are not failures.
	hammerDone := make(chan error, 1)
	go func() {
		for range 15 {
			if err := s.Compact(context.Background()); err != nil && !strings.Contains(err.Error(), "publication race") {
				hammerDone <- err
				return
			}
		}
		hammerDone <- nil
	}()
	close(proceed)

	if err := <-prepErr; err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	if err := <-hammerDone; err != nil {
		t.Fatalf("hammer Compact: %v", err)
	}

	// The per-call meta must still reach the fold content. The contention
	// phase above has racy fold outcomes by design (any given fold may lose
	// its publication), so probe deterministically: one final quiescent
	// Compact publishes unopposed, and its checkpoint layer always folds the
	// post-hammer history (a summary plus the preserved window, always past
	// PreserveRecentTurns), so ITS id-bearing checkpoint marker entry is
	// guaranteed to reach the transcript. The scripted summarize layer
	// replaces that turn in LIVE history, hence the transcript assertion.
	if err := s.Compact(context.Background()); err != nil {
		t.Fatalf("final quiescent Compact: %v", err)
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(s.stateDir, s.id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	found := false
	var survey []string
	for _, e := range data.Entries {
		text := e.Turn.Message.Text()
		if e.Turn.Kind == schema.TurnCheckpoint &&
			strings.Contains(text, "This session's id is "+s.id) {
			found = true
		}
		if len(text) > 80 {
			text = text[:80]
		}
		survey = append(survey, string(e.Turn.Kind)+": "+text)
	}
	if !found {
		t.Fatalf("no published checkpoint marker carries the session id — the per-call compaction meta did not reach the fold content; transcript entries:\n%s", strings.Join(survey, "\n"))
	}
}

// TestApplyPendingForceCompact_WarnsWhenInstructionsUnpublished pins the
// unpublished-instructions warning: when BOTH fold attempts lose the
// publication race, applyPendingForceCompact skips — right for the fold
// itself (a competitor relieved the pressure), wrong for the caller-provided
// compaction_instructions, which are intent, not pressure. An unpublished
// instruction set must surface as a warning; a published fold must not warn.
func TestApplyPendingForceCompact_WarnsWhenInstructionsUnpublished(t *testing.T) {
	t.Parallel()
	const instructions = "keep the metrics table verbatim"

	warningsContaining := func(evs *[]events.SessionEvent, mu *sync.Mutex, substr string) int {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, ev := range *evs {
			if d, ok := ev.Data.(events.WarningData); ok && strings.Contains(d.Message, substr) {
				n++
			}
		}
		return n
	}

	t.Run("both attempts lose: warning names the unpublished instructions", func(t *testing.T) {
		t.Parallel()
		// The competing result stays LONGER than PreserveRecentTurns: were it
		// short, the retry attempt would have nothing to summarize, make no
		// LLM call, meet no competitor, and publish its no-op fold — winning
		// instead of losing. Eight turns keep every attempt folding for
		// real, so every attempt's summarize call lands a fresh competing
		// publish after that attempt's snapshot and BOTH attempts lose.
		competingResult := func(n int32) []schema.Turn {
			turns := []schema.Turn{schema.NewTurn(schema.TurnSummary, llm.User(fmt.Sprintf("[CONTEXT SUMMARY]\ncompeting %d\n[END SUMMARY]", n)))}
			for i := range 7 {
				turns = append(turns, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("competing filler %d-%d", n, i))))
			}
			return turns
		}
		var summarizeCalls atomic.Int32
		var s *Session
		s = newScriptedSummaryCompactSession(t, "instr-lose-cheap", func(llm.Request) llm.Response {
			n := summarizeCalls.Add(1)
			s.mu.Lock()
			_, ok := s.publishFoldedHistory(len(s.history), s.historyRevision, competingResult(n))
			s.mu.Unlock()
			if !ok {
				t.Error("test setup: the simulated competing publish itself unexpectedly conflicted")
			}
			return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nlosing summary\n[END SUMMARY]")}
		}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
		evs, mu, done := collectEvents(s)
		seedNumberedSessionHistory(t, s, 12)

		if err := s.requestForceCompact(instructions); err != nil {
			t.Fatalf("requestForceCompact: %v", err)
		}
		s.applyPendingForceCompact(context.Background())
		s.Close()
		<-done

		if n := warningsContaining(evs, mu, "instructions"); n == 0 {
			t.Fatal("both fold attempts lost the publication race and the caller's compaction_instructions vanished without a warning")
		}
		if n := warningsContaining(evs, mu, instructions); n == 0 {
			t.Fatal("the warning does not name the unpublished instructions")
		}
	})

	t.Run("published fold: no unpublished-instructions warning", func(t *testing.T) {
		t.Parallel()
		s := newScriptedSummaryCompactSession(t, "instr-win-cheap", func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
		}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
		evs, mu, done := collectEvents(s)
		seedNumberedSessionHistory(t, s, 12)
		if err := s.requestForceCompact(instructions); err != nil {
			t.Fatalf("requestForceCompact: %v", err)
		}
		s.applyPendingForceCompact(context.Background())
		s.Close()
		<-done

		if n := warningsContaining(evs, mu, "instructions were not applied"); n != 0 {
			t.Fatalf("a published fold must not warn about unpublished instructions (%d warning(s))", n)
		}
	})
}

// restoreAttentionCompactionFixture builds and restores a root session whose
// transcript carries one unresolved and one consumed delegate attention —
// and, when withMarker is set, a compaction marker recorded AFTER them, so
// ResumeHistory's last-marker anchor drops the attention entries from the
// resumed history.
func restoreAttentionCompactionFixture(t *testing.T, withMarker bool) (restored *Session, pendingText, consumedText, pendingID string) {
	t.Helper()
	stateDir := t.TempDir()
	rootID := identifier.MustNewSessionID()
	pendingID = "delegate:dlg_fold/delivery/1"
	const consumedID = "delegate:dlg_fold/delivery/2"
	pendingText = `<delegate-notification delegate_id="dlg_fold">unresolved attention recorded before the fold</delegate-notification>`
	consumedText = `<delegate-notification delegate_id="dlg_fold">already resolved before the fold</delegate-notification>`
	meta := schema.SessionMeta{ID: rootID, ProfileID: "openai", Model: "gpt-5.2"}
	pending := schema.NewTurn(schema.TurnSteering, llm.User(pendingText))
	pending.AttentionID = pendingID
	pending.StableTurnID = delivery.NewQueueEntryID()
	consumed := schema.NewTurn(schema.TurnSteering, llm.User(consumedText))
	consumed.AttentionID = consumedID
	consumed.StableTurnID = delivery.NewQueueEntryID()
	resolution := schema.NewTurn(schema.TurnAttentionResolution, llm.User(""))
	resolution.AttentionResolution = &schema.AttentionResolutionInfo{
		AttentionID: consumedID,
		Disposition: string(attentionfold.Consumed),
	}
	turns := []schema.Turn{pending, consumed, resolution}
	if withMarker {
		marker := schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\npost-attention fold\n[END SUMMARY]"))
		turns = append(turns, marker)
	}
	transcripttest.SeedTranscript(t, stateDir, meta, turns...)
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("save root metadata: %v", err)
	}
	var err error
	restored, err = RestoreSessionFromMeta(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(stateDir), meta, stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	t.Cleanup(func() { restored.Close() })
	return restored, pendingText, consumedText, pendingID
}

// TestRootDelegateAttention_PendingContentSurvivesCompactionRestart pins the
// attention machinery's side of the restart story: attention turns are
// deliberately excluded from the fold-publication rewrite (no
// session-transcript pair, no pair-log entry), and ResumeHistory drops every
// entry before the last compaction marker — so an UNRESOLVED attention
// recorded before a fold marker would re-arm after restart as a pending
// attention ID with NO model-visible content. The rearm folds the full
// durable turns from the transcript already; it must also restore a pending
// attention's turn into the resumed history. Guards both directions: a
// RESOLVED attention must not resurrect, and a boundary-free restart must
// not duplicate the resident turn.
func TestRootDelegateAttention_PendingContentSurvivesCompactionRestart(t *testing.T) {
	t.Run("pending content survives a compaction-boundary restart", func(t *testing.T) {
		t.Parallel()
		restored, pendingText, consumedText, pendingID := restoreAttentionCompactionFixture(t, true)

		history := currentHistory(t, restored)
		if indexOfTurnText(history, pendingText) < 0 {
			t.Fatal("the unresolved attention re-armed as a pending ID but its model-visible turn is missing from the resumed history -- the attention run has nothing explaining what must be addressed")
		}
		count := 0
		for _, turn := range history {
			if turn.Message.Text() == pendingText {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("the pending attention turn appears %d times in the resumed history, want exactly 1", count)
		}
		if indexOfTurnText(history, consumedText) >= 0 {
			t.Fatal("a RESOLVED attention turn resurrected into the resumed history")
		}
		restored.attentionMu.Lock()
		_, armed := restored.rootAttentionWakeIDs[pendingID]
		restored.attentionMu.Unlock()
		if !armed {
			t.Fatal("test fixture: the pending attention did not re-arm")
		}
	})

	t.Run("boundary-free restart keeps exactly one resident copy", func(t *testing.T) {
		t.Parallel()
		restored, pendingText, consumedText, _ := restoreAttentionCompactionFixture(t, false)

		history := currentHistory(t, restored)
		count := 0
		for _, turn := range history {
			if turn.Message.Text() == pendingText {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("the pending attention turn appears %d times after a boundary-free restart, want exactly 1 (the rearm must replace the resident turn in place, never append a duplicate)", count)
		}
		if indexOfTurnText(history, consumedText) < 0 {
			t.Fatal("without a compaction boundary the resolved attention's turn is part of the plainly resumed history and must remain")
		}
	})
}

// TestSessionCompact_TotalLossReportsPublicationConflict pins Compact's
// total-loss error text: foldWithForceCompact loses to ANY historyRevision
// bump — orphan repair and attention replacement included — not only to a
// competing compaction, so the error must name the general publication
// conflict rather than blame "a concurrent compaction".
func TestSessionCompact_TotalLossReportsPublicationConflict(t *testing.T) {
	t.Parallel()
	competingResult := func(n int32) []schema.Turn {
		turns := []schema.Turn{schema.NewTurn(schema.TurnSummary, llm.User(fmt.Sprintf("[CONTEXT SUMMARY]\ncompeting %d\n[END SUMMARY]", n)))}
		for i := range 7 {
			turns = append(turns, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("competing filler %d-%d", n, i))))
		}
		return turns
	}
	var summarizeCalls atomic.Int32
	var s *Session
	s = newScriptedSummaryCompactSession(t, "conflict-msg-cheap", func(llm.Request) llm.Response {
		n := summarizeCalls.Add(1)
		s.mu.Lock()
		if _, ok := s.publishFoldedHistory(len(s.history), s.historyRevision, competingResult(n)); !ok {
			t.Error("test setup: the simulated competing publish itself unexpectedly conflicted")
		}
		s.mu.Unlock()
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nlosing summary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
	seedNumberedSessionHistory(t, s, 12)

	err := s.Compact(context.Background())
	if err == nil {
		t.Fatal("both fold attempts lost the publication race; Compact must report the conflict")
	}
	if !strings.Contains(err.Error(), "publication race") {
		t.Fatalf("Compact error = %q; any concurrent history change winning the publication race (orphan repair, attention replacement) can cause this, not only a concurrent compaction — the message must name the general conflict", err)
	}
}

// TestFoldPublication_StaleSteeringEffectCannotLandAfterNewerPublication
// pins the supersession check against a newer publication landing BETWEEN
// the check and the last-write-wins steering effects: fold A's flush finds
// itself current, fold B then publishes and flushes its own transcript
// reminder, and only afterwards does A reach its reminder. The queue must
// hold exactly B's reminder — A's stale one must be refused at the moment
// it would be enqueued, not judged by a check that is already out of date.
func TestFoldPublication_StaleSteeringEffectCannotLandAfterNewerPublication(t *testing.T) {
	t.Parallel()
	var summarizeCalls atomic.Int32
	s := newScriptedSummaryCompactSession(t, "stale-steer-cheap", func(llm.Request) llm.Response {
		n := summarizeCalls.Add(1)
		return llm.Response{Message: llm.Assistant(fmt.Sprintf("[CONTEXT SUMMARY]\n## Progress\nfold %d summary\n[END SUMMARY]", n))}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): both folds produce a summary artifact
	if !s.canInstructTool("read_transcript") {
		t.Skip("session cannot instruct read_transcript; the transcript reminder never fires here")
	}

	parked := make(chan struct{})
	release := make(chan struct{})
	var checks atomic.Int32
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.afterFoldSupersessionCheck = func() {
			if checks.Add(1) == 1 {
				close(parked)
				<-release
			}
		}
	})

	errA := make(chan error, 1)
	go func() {
		errA <- s.Compact(context.Background()) // fold A: publishes, judges itself current, parks before its effects
	}()
	<-parked

	if err := s.Compact(context.Background()); err != nil { // fold B: publishes AND flushes its reminder in A's window
		t.Fatalf("Compact (B): %v", err)
	}

	close(release)
	if err := <-errA; err != nil {
		t.Fatalf("Compact (A): %v", err)
	}

	s.mu.Lock()
	reminders := 0
	for _, msg := range s.inbox.SteeringSnapshot() {
		if msg.Kind == events.SteeringKindTranscriptPointer {
			reminders++
		}
	}
	s.mu.Unlock()
	if reminders != 1 {
		t.Fatalf("%d transcript reminders queued, want exactly 1 (fold B's): fold A's stale reminder landed after B's newer publication because the supersession check was evaluated before the effect, not with it", reminders)
	}
}

// syncSnapshotFS models a crash for the fold publication's durability
// contract: only bytes an fsync has covered survive. Every successful Sync
// snapshots the transcript's contents, and the test restores from that
// snapshot instead of the live file. A write carrying a SUMMARY entry syncs
// immediately, standing in for the writer's timed sync landing on the
// compaction marker while the entries written right after it are still
// unsynced.
type syncSnapshotFS struct {
	afero.Fs
	mu     sync.Mutex
	synced []byte
}

func (fs *syncSnapshotFS) Create(name string) (afero.File, error) {
	file, err := fs.Fs.Create(name)
	if err != nil {
		return nil, err
	}
	return &syncSnapshotFile{File: file, fs: fs, name: name}, nil
}

func (fs *syncSnapshotFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &syncSnapshotFile{File: file, fs: fs, name: name}, nil
}

// snapshot returns the bytes the last fsync covered — what a restart would
// find on disk.
func (fs *syncSnapshotFS) snapshot() []byte {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return append([]byte(nil), fs.synced...)
}

type syncSnapshotFile struct {
	afero.File
	fs   *syncSnapshotFS
	name string
}

func (file *syncSnapshotFile) Write(p []byte) (int, error) {
	n, err := file.File.Write(p)
	if err == nil && bytes.Contains(p, []byte(`"SUMMARY"`)) {
		err = file.Sync()
	}
	return n, err
}

func (file *syncSnapshotFile) Sync() error {
	if err := file.File.Sync(); err != nil {
		return err
	}
	data, err := afero.ReadFile(file.fs.Fs, file.name)
	if err != nil {
		return err
	}
	file.fs.mu.Lock()
	file.fs.synced = data
	file.fs.mu.Unlock()
	return nil
}

// TestFoldPublication_DurablyRecordedTurnSurvivesRestartBeforeRewriteSync
// pins the durability of the merged-tail rewrite: a turn appended DURABLY
// while a fold runs has its only durable entry before the compaction marker,
// which ResumeHistory discards, so the post-marker rewrite is the entry a
// restart depends on — and it must be durable before the publication counts
// as persisted. A crash after the marker's fsync but before a later sync
// covers the rewrite must not lose a turn the session already promised was
// durable.
func TestFoldPublication_DurablyRecordedTurnSurvivesRestartBeforeRewriteSync(t *testing.T) {
	t.Parallel()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var calls atomic.Int32
	s := newScriptedSummaryCompactSession(t, "durable-rewrite-restart-cheap", func(llm.Request) llm.Response {
		if calls.Add(1) == 1 {
			close(entered)
			<-proceed
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))
	if err := s.closeAttachedTranscript(); err != nil {
		t.Fatalf("close default transcript: %v", err)
	}
	crashFS := &syncSnapshotFS{Fs: afero.NewOsFs()}
	writer, err := transcript.NewWriterWithFS(crashFS, removeClosedFixtureTranscript(t, s.stateDir, s.id), transcript.Header{SessionID: s.id})
	if err != nil {
		t.Fatalf("create transcript: %v", err)
	}
	writer.SyncInterval = time.Hour // plain appends never sync on their own here; only durable writes and the marker do
	s.attachTranscript(writer, nil)
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual fold

	compactErr := make(chan error, 1)
	go func() {
		compactErr <- s.Compact(context.Background()) // blocks inside Layer 2, past its unlocked snapshot
	}()
	<-entered // the fold is mid-flight; nothing is locked

	const durableText = "turn recorded durably while the fold was running"
	msg := llm.User(durableText)
	if err := s.appendTurnWithDurableTranscriptMessage(schema.TurnUserInput, msg, msg); err != nil {
		t.Fatalf("durable append: %v", err)
	}

	close(proceed)
	if err := <-compactErr; err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if indexOfTurnText(currentHistory(t, s), durableText) < 0 {
		t.Fatal("test setup: the merge-back did not carry the durably recorded turn into live history")
	}

	// Crash now: restore from the bytes the last fsync covered.
	restoredPath := filepath.Join(t.TempDir(), "restored.jsonl")
	if err := os.WriteFile(restoredPath, crashFS.snapshot(), 0o600); err != nil {
		t.Fatalf("write restored transcript: %v", err)
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), restoredPath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	markerDurable := false
	for _, e := range data.Entries {
		if e.Turn.Kind == schema.TurnSummary {
			markerDurable = true
		}
	}
	if !markerDurable {
		t.Fatal("test setup: the compaction marker did not reach the durable transcript")
	}
	if indexOfTurnText(ResumeHistory(data.Entries), durableText) < 0 {
		t.Fatal("a turn appended durably during the fold is missing after a restart from the fsynced transcript: the merged-tail rewrite after the compaction marker was not durable, and the pre-marker durable entry is the one ResumeHistory discards")
	}
}

// isFoldSummaryText reports whether text is a fold's own summary turn carrying
// marker. A later fold's checkpoint carries earlier summaries forward, so a
// marker anywhere in a checkpoint does not identify the fold that wrote it.
func isFoldSummaryText(text, marker string) bool {
	return strings.HasPrefix(text, "[CONTEXT SUMMARY]") && strings.Contains(text, marker)
}

func TestTranscriptPublicationRetainedUnsyncedRecord(t *testing.T) {
	t.Parallel()
	plan := bytes.Repeat([]byte{1}, 128)
	plan[12] = 0 // The first entry's Sync, after its successful Write.
	w, err := transcript.NewWriterWithFS(fault.FS(afero.NewMemMapFs(), fault.FromBytes(plan)), "/session/transcript.jsonl", transcript.Header{SessionID: "retained-owner"})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	s := &Session{id: "retained-owner"}
	s.attachTranscript(w, nil)
	var boundary int64
	var state *appwire.ConversationProvenanceState
	s.SetTranscriptPublishedFunc(func(length int64, next *appwire.ConversationProvenanceState) { boundary, state = length, next })
	turn := schema.NewTurn(schema.TurnUserInput, llm.User("retained-input-231"))
	turn.ConversationInputIDs = []string{"input-231"}
	s.attentionMu.Lock()
	rec, err := s.recordTranscriptLocked(turn, transcript.DoorBuffered, transcript.PlaceSession)
	s.attentionMu.Unlock()
	warnings := w.DrainWarnings()
	if len(warnings) != 1 || !errors.Is(warnings[0], fault.ErrInjected) {
		t.Fatalf("fixture did not trigger retained fsync failure: %v", warnings)
	}
	if err != nil || !rec.Recorded || boundary != rec.Offset+rec.Length || state == nil || !slices.Contains(state.AdmittedInputs, "input-231") {
		t.Fatalf("retained record was not paired with adoption: rec=%+v state=%+v err=%v", rec, state, err)
	}
}

func TestTranscriptPublicationSnapshotReuseAndCopies(t *testing.T) {
	t.Parallel()
	s, _ := newExecutionSession(t)
	var state *appwire.ConversationProvenanceState
	var boundary int64
	s.SetTranscriptPublishedFunc(func(length int64, next *appwire.ConversationProvenanceState) { boundary, state = length, next })
	seeded := state
	if state == nil || boundary != s.TranscriptRecordedLength() {
		t.Fatal("handoff was not seeded")
	}
	if err := s.writeTranscript(schema.NewTurn(schema.TurnHookCompleted, llm.User("publication-hook-191"))); err != nil {
		t.Fatal(err)
	}
	if state != seeded {
		t.Fatal("non-provenance record allocated a new graph")
	}
	turn := schema.NewTurn(schema.TurnUserInput, llm.User("publication-input-192"))
	turn.ConversationInputIDs = []string{"input-192"}
	if err := s.writeTranscript(turn); err != nil {
		t.Fatal(err)
	}
	admitted := state
	if state == seeded || boundary != s.TranscriptRecordedLength() {
		t.Fatal("input adoption did not publish a new paired snapshot")
	}
	oldBoundary := boundary
	copyTurn := schema.NewTurn(schema.TurnAssistant, llm.Assistant("fold-copy-193"))
	ordinal := uint64(0)
	copyTurn.OriginalOrdinal = &ordinal
	copyTurn.ConversationProvenance = &schema.ConversationOutputProvenance{Version: 1, InstanceID: s.ID(), FrontierID: "copy-frontier", RequestID: "copy-request"}
	copyTurn.ConversationFrontier = &schema.ConversationFrontier{ID: "copy-frontier", AddedInputs: []string{"input-192"}}
	if err := s.writeTranscript(copyTurn); err != nil {
		t.Fatal(err)
	}
	if state != admitted || boundary <= oldBoundary {
		t.Fatal("fold copy changed provenance or failed to publish its bytes")
	}
	if len(seeded.AdmittedInputs) != 0 || len(seeded.Frontiers) != 0 {
		t.Fatal("publication mutated an earlier snapshot")
	}
	// A failed append cannot complete another boundary or invent its frontier.
	if err := s.attachedTranscript().Close(); err != nil {
		t.Fatal(err)
	}
	oldBoundary = boundary
	s.attentionMu.Lock()
	rec, err := s.recordTranscriptLocked(turn, transcript.DoorSynced, transcript.PlaceSession)
	s.attentionMu.Unlock()
	if !errors.Is(err, transcript.ErrWriterClosed) || rec.Recorded || boundary != oldBoundary || state != admitted {
		t.Fatalf("failed record published: rec=%+v err=%v", rec, err)
	}
}

// A turn failure whose TURN_FAILURE entry is not recorded is not marked
// recorded: only the live error shows it.
func TestRoundEventsAnUnrecordedTurnFailureErrorIsNotMarkedRecorded(t *testing.T) {
	s, adapter := newExecutionSession(t)
	served := serveFailClosedSession(s)
	refuseEntries(t, s, schema.TurnFailure)
	adapter.Script(func(context.Context) (llm.Response, error) {
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 401, "bad key", nil, nil)
	})
	if _, err := s.ProcessInput(context.Background(), "fail", nil); err == nil {
		t.Fatal("the failing request succeeded")
	}
	evs := served.settle(t, s)
	if failures := entriesOfKind(transcriptTurnsOf(t, s), schema.TurnFailure); len(failures) != 0 {
		t.Fatalf("setup: %d TURN_FAILURE entries recorded, want none", len(failures))
	}
	var errs []events.ErrorData
	for _, ev := range evs {
		if data, ok := ev.Data.(events.ErrorData); ok {
			errs = append(errs, data)
		}
	}
	if len(errs) != 1 || errs[0].Recorded {
		t.Fatalf("error events = %+v, want one not marked recorded", errs)
	}
}

// The fail-closed diagnostic is recorded nowhere: it is not marked recorded.
func TestRoundEventsTheFailClosedDiagnosticIsNotMarkedRecorded(t *testing.T) {
	s, _ := newFailClosedSession(t, func(point string) error {
		if point == "new_transcript" {
			return errors.New("disk full")
		}
		return nil
	})
	served := serveFailClosedSession(s)
	if _, err := s.ProcessInput(context.Background(), "hello", nil); !errors.Is(err, ErrTranscriptFailedClosed) {
		t.Fatalf("input on a failed-closed session = %v, want the fail-closed refusal", err)
	}
	evs := served.settle(t, s)
	if failClosedDiagnostics(evs) != 1 {
		t.Fatal("no fail-closed diagnostic")
	}
	for _, ev := range evs {
		if data, ok := ev.Data.(events.ErrorData); ok && data.Recorded {
			t.Fatalf("error %+v is marked recorded", data)
		}
	}
}

func timerTick(watchID string) delivery.JobNotification {
	n := delivery.WatchNotification("", "repeat")
	n.WatchID, n.Fires, n.IntervalSeconds = watchID, 1, 300
	return n
}

func TestEnqueueJobNotification_TimerTicksFoldIntoOnePendingEntry(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	for i := range 3 {
		tick := timerTick("w1")
		// Each fire carries its own lineage; the fold must keep all of them,
		// because the notification turn stamps the union of what it delivers.
		tick.Provenance = provenance.WithWatch(nil, "w1", fmt.Sprintf("wg_%d", i), fmt.Sprintf("wd_%d", i), "session_1", "caller")
		s.jobNotifs.enqueueAndNotify(tick, s.notify)
	}
	s.jobNotifs.enqueueAndNotify(timerTick("w2"), s.notify)
	s.jobNotifs.mu.Lock()
	pending := pendingJobNotifications(&s.jobNotifs.inbox)
	s.jobNotifs.mu.Unlock()
	if len(pending) != 2 || pending[0].WatchID != "w1" || pending[0].Fires != 3 || pending[1].Fires != 1 {
		t.Fatalf("pending = %+v, want w1 folded to 3 fires and w2 separate", pending)
	}
	for i := range 3 {
		if !provenance.ContainsWatch(pending[0].Provenance, "w1", fmt.Sprintf("wg_%d", i)) {
			t.Fatalf("folded provenance = %+v, want the lineage of every folded tick (missing wg_%d)", pending[0].Provenance, i)
		}
	}
}

func TestRequeueJobNotifications_FoldsIntoPendingTick(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.jobNotifs.enqueueAndNotify(timerTick("w1"), s.notify)
	drained := timerTick("w1")
	drained.Fires = 2
	s.jobNotifs.requeue([]delivery.JobNotification{drained}, s.sclock(), s.beginRetirementMutation, s.notify)
	s.jobNotifs.mu.Lock()
	pending := pendingJobNotifications(&s.jobNotifs.inbox)
	s.jobNotifs.mu.Unlock()
	if len(pending) != 1 || pending[0].Fires != 3 {
		t.Fatalf("pending = %+v, want one entry with 3 fires", pending)
	}
}

func TestRequeueJobNotifications_KeepsRequeuedBatchFirst(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.jobNotifs.enqueueAndNotify(delivery.JobNotification{JobID: "job_pending"}, s.notify)
	requeued := []delivery.JobNotification{
		{JobID: "job_first"},
		{JobID: "job_second"},
	}
	s.jobNotifs.requeue(requeued, s.sclock(), s.beginRetirementMutation, s.notify)
	s.jobNotifs.mu.Lock()
	pending := pendingJobNotifications(&s.jobNotifs.inbox)
	s.jobNotifs.mu.Unlock()
	if len(pending) != 3 {
		t.Fatalf("pending = %+v, want three entries", pending)
	}
	if pending[0].JobID != "job_first" || pending[1].JobID != "job_second" || pending[2].JobID != "job_pending" {
		t.Fatalf("order = %q/%q/%q, want the requeued batch first, in order, ahead of what was pending",
			pending[0].JobID, pending[1].JobID, pending[2].JobID)
	}
}

func TestEnqueueJobNotification_NonTimerAppendsWithoutFolding(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.jobNotifs.enqueueAndNotify(delivery.WatchNotification("", "progress_tick"), s.notify)
	s.jobNotifs.enqueueAndNotify(delivery.WatchNotification("", "progress_tick"), s.notify)
	s.jobNotifs.mu.Lock()
	n := len(pendingJobNotifications(&s.jobNotifs.inbox))
	s.jobNotifs.mu.Unlock()
	if n != 2 {
		t.Fatalf("non-timer notifications must not fold: pending=%d", n)
	}
}

func TestFilterDeliverableJobNotifications_DropsOrphanedTickKeepsTerminal(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	live, err := s.jobManager.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 300})
	if err != nil {
		t.Fatal(err)
	}
	orphan := timerTick("w-gone")
	fired := timerTick("w-fired")
	fired.Reason, fired.Terminal = "after", true
	survivors, _, _ := s.filterDeliverableJobNotifications([]delivery.JobNotification{timerTick(live.WatchID), orphan, fired})
	if len(survivors) != 2 {
		t.Fatalf("survivors = %+v, want the live tick and the terminal fire", survivors)
	}
	for _, d := range survivors {
		if d.Notification.WatchID == "w-gone" {
			t.Fatal("orphaned tick must be dropped before the batch gate")
		}
	}
}

// liveModelMetadataAdapter is an override that can list models. Its rows
// settle membership; the model facts a session picks up come from the
// registry, which is the only thing that speaks for an instance (spec §5).
type liveModelMetadataAdapter struct {
	fakeAdapter

	models    []registry.Model
	listCalls int
	observe   func(context.Context)
}

func (a *liveModelMetadataAdapter) LiveModels(ctx context.Context) ([]registry.Model, error) {
	if a.observe != nil {
		a.observe(ctx)
	}
	a.listCalls++
	return append([]registry.Model(nil), a.models...), nil
}

func newLiveModelMetadataAdapter(name string, models ...registry.Model) *liveModelMetadataAdapter {
	return &liveModelMetadataAdapter{name: name, models: models}
}

// liveModelMetadataClient registers one openai-backed metadata adapter with the
// registry's optional model facts for its instance.
func liveModelMetadataClient(t *testing.T, adapter *liveModelMetadataAdapter, models map[string]registry.Model) *llm.Client {
	t.Helper()
	return registryClient(t, map[string]registry.Provider{
		adapter.name: {Base: "openai", APIKey: "k", Models: models},
	}, adapter)
}

// Every session-owned enumeration must forward the session policy while retaining
// its independent caller enumeration deadline.
func TestSessionListingsForwardIdlePolicy(t *testing.T) {
	t.Parallel()
	adapter := newLiveModelMetadataAdapter("openai", registry.Model{ID: "gpt-5.4"}, registry.Model{ID: "gpt-5.5"})
	client := liveModelMetadataClient(t, adapter, nil)
	phase := "startup"
	wantBudget := liveModelMetadataTimeout
	calls := 0
	adapter.observe = func(ctx context.Context) {
		calls++
		want := llm.AdapterTimeout{Connect: 10 * time.Second, StreamRead: 37 * time.Second}
		if got := *llm.ModelListingTimeout(ctx); got != want {
			t.Errorf("%s policy=%+v want %+v", phase, got, want)
		}
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > wantBudget {
			t.Errorf("%s lost caller enumeration budget %v", phase, wantBudget)
		}
	}
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.4"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{ProviderIdleTimeout: "37s"})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if calls != 1 {
		t.Fatalf("startup calls=%d want 1", calls)
	}
	phase, wantBudget = "model-switch", modelSwitchEnumerationTimeout
	if err := sess.SetModel("", "gpt-5.5"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("switch calls=%d want 2", calls)
	}
	phase, wantBudget = "plugin", liveModelMetadataTimeout
	result := sess.resolvePluginAgentModel(context.Background(), sess.profile, "gpt-5.4")
	if result.reason != "" {
		t.Fatalf("plugin reason=%s", result.reason)
	}
	if calls != 3 {
		t.Fatalf("plugin calls=%d want 3", calls)
	}
	phase, wantBudget = "explicit-subagent", modelSwitchEnumerationTimeout
	sess.delegationAllowance = 1
	if _, err := sess.selectSubagentModel(context.Background(), "gpt-5.4", ""); err != nil {
		t.Fatal(err)
	}
	if calls != 4 {
		t.Fatalf("subagent calls=%d want 4", calls)
	}
	phase, wantBudget = "availability", liveModelMetadataTimeout
	sess.delegationAllowance = 1
	other := newLiveModelMetadataAdapter("other", adapter.models...)
	other.observe = adapter.observe
	client.Register(other)
	sess.captureModelAvailability(liveModelEnumeration{listing: llm.ModelListing{Live: true}})
	if other.listCalls != 1 {
		t.Fatalf("availability calls=%d want 1", other.listCalls)
	}
	phase, wantBudget = "restore", liveModelMetadataTimeout
	before := adapter.listCalls
	meta := schema.SessionMeta{ID: "01RESTORELISTPOLICY000001", ProfileID: "openai", Model: "gpt-5.4", Config: schema.ConfigSnapshot{ProviderIdleTimeout: "37s"}}
	restored, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.4"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if adapter.listCalls != before+1 {
		t.Fatalf("restore calls=%d want %d", adapter.listCalls, before+1)
	}
}

func TestNewSessionAppliesRegistryModelContextWindow(t *testing.T) {
	t.Parallel()
	adapter := newLiveModelMetadataAdapter("openai", registry.Model{ID: "gpt-5.5"})
	client := liveModelMetadataClient(t, adapter, map[string]registry.Model{
		"gpt-5.5": {Caps: registry.Caps{ContextWindow: new(1_000_000)}},
	})

	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.5"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if adapter.listCalls == 0 {
		t.Fatal("the instance was never listed")
	}
	if got := sess.profile.ContextWindowSize(); got != 1_000_000 {
		t.Fatalf("profile ContextWindowSize() = %d, want the registry's 1000000", got)
	}
	if got := sess.contextMetrics().Window; got != 1_000_000 {
		t.Fatalf("context manager window via ContextMetrics = %d, want 1000000", got)
	}
}

func TestSessionSetModelAppliesRegistryModelContextWindow(t *testing.T) {
	t.Parallel()
	adapter := newLiveModelMetadataAdapter("openai", registry.Model{ID: "gpt-5.4"}, registry.Model{ID: "gpt-5.5"})
	client := liveModelMetadataClient(t, adapter, map[string]registry.Model{
		"gpt-5.4": {Caps: registry.Caps{ContextWindow: new(400_000)}},
		"gpt-5.5": {Caps: registry.Caps{ContextWindow: new(1_000_000)}},
	})

	sess := newSession(t, withClient(client), withProfile(NewOpenAIProfile("gpt-5.4")), withDir(t.TempDir()), withConfig(SessionConfig{}))

	if err := sess.SetModel("", "gpt-5.5"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}

	if got := sess.profile.Model(); got != "gpt-5.5" {
		t.Fatalf("Model() = %q, want gpt-5.5", got)
	}
	if got := sess.profile.ContextWindowSize(); got != 1_000_000 {
		t.Fatalf("profile ContextWindowSize() = %d, want the registry's 1000000", got)
	}
	if got := sess.contextMetrics().Window; got != 1_000_000 {
		t.Fatalf("context manager window via ContextMetrics = %d, want 1000000", got)
	}
}

// Live metadata is an enrichment: a failed listing hands back the caller's
// profile with the failure recorded, never a nil profile.
func TestFillLiveModelMetadataKeepsTheProfileWhenItCannotEnumerate(t *testing.T) {
	t.Parallel()
	profile := NewOpenAIProfile("gpt-5")

	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"}) // cannot list
	got, enumeration := fillLiveModelMetadata(t.Context(), client, profile)
	if got != profile || enumeration.err == nil {
		t.Fatalf("listing failure: profile kept = %v, err = %v; want the profile and an error", got == profile, enumeration.err)
	}
}

// These tests enforce the rule stated on EnvelopeSampling
// (status.go): a sample the daemon's authoritative event
// consumer takes runs on the drain goroutine, so it may block only on Session.mu
// and the execution-frontier leaf, whose listener never takes Session.mu.
//
// Session.mu is exempt because the emit path re-acquires it, which makes
// "held across an emit" a self-deadlock rather than a convention
// (session_emit_lock_guard_test.go). Apart from the frontier leaf, every mutex here is treated as
// forbidden whether or not it is held across an emit TODAY — four of them are
// (responseSideEffectsMu, queueEventsMu, queuePersistMu, subagent.mu), and for
// the rest nothing would announce it if a future emit moved inside their
// critical section. A sampler that takes one is one refactor away from wedging
// the daemon, and the refactor would be in a different file from the sampler.
//
// Boundary, stated rather than implied: these tests classify sync.Mutex and
// sync.RWMutex fields. A sync.Once whose body emitted would be the same hazard
// through a different primitive (taskStoreOnce and goalStoreOnce are both
// reachable from a sampler); the cb1k audit verified neither body emits, and
// there is no way to park inside a Once from outside it, so that half is
// carried by that audit rather than by this file.

// samplerBudget bounds one sampling call. A healthy sample reads memory, or at
// worst one small file, so this is a wedge detector with four orders of
// magnitude of headroom rather than a latency assertion. It bounds how long a
// FAILING run holds a goroutine; it never decides whether a value was produced.
const samplerBudget = 10 * time.Second

// envelopeSamplingLock is one lock an envelope sample must not block on, with a
// way to hold it. owner/field name the struct field so the classification test
// can prove the table still covers every mutex those structs declare.
type envelopeSamplingLock struct {
	owner string
	field string
	hold  func(*Session) (release func())
}

func (l envelopeSamplingLock) String() string { return l.owner + "." + l.field }

// envelopeSamplingForbiddenLocks is every agent mutex an envelope sample must
// never block on. eventStream.mu is held as a READER because that is what the emit
// path holds at the blocking send; a sampler taking it for reading is harmless,
// one taking it for writing wedges exactly like the rest.
var envelopeSamplingForbiddenLocks = []envelopeSamplingLock{
	{owner: "childCommittedSendState", field: "mu", hold: func(s *Session) func() {
		s.childCommittedSend.mu.Lock()
		return s.childCommittedSend.mu.Unlock
	}},
	{owner: "closeDeadline", field: "budgetMu", hold: func(s *Session) func() {
		s.shutdown.budgetMu.Lock()
		return s.shutdown.budgetMu.Unlock
	}},
	{owner: "eventStream", field: "mu", hold: func(s *Session) func() {
		s.stream.mu.RLock()
		return s.stream.mu.RUnlock
	}},
	{owner: "goalRuntime", field: "mu", hold: func(s *Session) func() {
		return s.goal.HoldLock()
	}},
	{owner: "notesRuntime", field: "mu", hold: func(s *Session) func() {
		return s.notes.HoldLock()
	}},
	{owner: "Session", field: "metaSaveMu", hold: func(s *Session) func() {
		s.metaSaveMu.Lock()
		return s.metaSaveMu.Unlock
	}},
	{owner: "memoryRuntime", field: "mu", hold: func(s *Session) func() {
		return s.memory.HoldLock()
	}},
	{owner: "Session", field: "modelSwitchPublishMu", hold: func(s *Session) func() {
		s.modelSwitchPublishMu.Lock()
		return s.modelSwitchPublishMu.Unlock
	}},
	{owner: "Session", field: "responseSideEffectsMu", hold: func(s *Session) func() {
		s.responseSideEffectsMu.Lock()
		return s.responseSideEffectsMu.Unlock
	}},
	{owner: "admissionRuntime", field: "queueEventsMu", hold: func(s *Session) func() {
		return s.admission.HoldQueueEventsLock()
	}},
	{owner: "admissionRuntime", field: "queuePersistMu", hold: func(s *Session) func() {
		return s.admission.HoldQueuePersistLock()
	}},
	{owner: "Session", field: "clientMutationsInitMu", hold: func(s *Session) func() {
		s.clientMutationsInitMu.Lock()
		return s.clientMutationsInitMu.Unlock
	}},
	{owner: "Session", field: "uploadsInitMu", hold: func(s *Session) func() {
		s.uploadsInitMu.Lock()
		return s.uploadsInitMu.Unlock
	}},
	{owner: "jobNotificationState", field: "mu", hold: func(s *Session) func() {
		s.jobNotifs.mu.Lock()
		return s.jobNotifs.mu.Unlock
	}},
	{owner: "Session", field: "readFilesMu", hold: func(s *Session) func() {
		s.readFilesMu.Lock()
		return s.readFilesMu.Unlock
	}},
	{owner: "Session", field: "attentionMu", hold: func(s *Session) func() {
		s.attentionMu.Lock()
		return s.attentionMu.Unlock
	}},
	{owner: "Session", field: "delegateDeliveryMu", hold: func(s *Session) func() {
		s.delegateDeliveryMu.Lock()
		return s.delegateDeliveryMu.Unlock
	}},
	{owner: "Session", field: "turnNameRetryMu", hold: func(s *Session) func() {
		s.turnNameRetryMu.Lock()
		return s.turnNameRetryMu.Unlock
	}},
	{owner: "Session", field: "releaseRetryMu", hold: func(s *Session) func() {
		s.releaseRetryMu.Lock()
		return s.releaseRetryMu.Unlock
	}},
	{owner: "Session", field: "delegateAttentionWarnMu", hold: func(s *Session) func() {
		s.delegateAttentionWarnMu.Lock()
		return s.delegateAttentionWarnMu.Unlock
	}},
	{owner: "Session", field: "externalSessionStartMu", hold: func(s *Session) func() {
		s.externalSessionStartMu.Lock()
		return s.externalSessionStartMu.Unlock
	}},
	{owner: "Session", field: "outputReductionMu", hold: func(s *Session) func() {
		s.outputReductionMu.Lock()
		return s.outputReductionMu.Unlock
	}},
	{owner: "children.Drain", field: "Mutex", hold: func(s *Session) func() {
		s.delegateDrain.Lock()
		return s.delegateDrain.Unlock
	}},
	{owner: "laneEvidenceState", field: "mu", hold: func(s *Session) func() {
		s.laneEvidence.mu.Lock()
		return s.laneEvidence.mu.Unlock
	}},
	{owner: "subagent", field: "mu", hold: func(s *Session) func() {
		sub := &subagent{id: "envelope-sampling-probe", done: make(chan struct{})}
		s.subagents.track(sub)
		sub.mu.Lock()
		return func() {
			sub.mu.Unlock()
			s.subagents.mu.Lock()
			s.subagents.children.Remove(sub.id)
			s.subagents.mu.Unlock()
		}
	}},
}

// envelopeSamplingPermittedLocks are the locks a sample MAY block on, each with
// the reason it is safe. Nothing belongs here without a structural argument;
// "no emit is inside it today" is not one.
var envelopeSamplingPermittedLocks = map[string]string{
	"Session.mu": "the emit path re-acquires it (emit -> activeCausalProvenance), " +
		"so holding it across an emit self-deadlocks on the first execution; its read " +
		"lock is a leaf that never emits (TestSessionReadLockIsALeaf)",
	"executionAnnouncements.mu": "the recorded listener takes only this leaf and releases it before emitting; " +
		"sampling takes Session.mu then this leaf, so no reverse edge can cycle",
	"mcpRuntime.exclusionsMu": "it guards the tool sets the delegate tool ceiling subtracts, " +
		"the MCP tool cache, and the roster decision rendered from them, which no envelope sample reads or derives " +
		"from: the exclusion is applied when a ceiling is built, never while sampling an envelope. " +
		"Every hold is a field read or write, and no I/O or channel wait happens inside one",
	"mcpRuntime.probesMu": "it guards only the in-flight workspace-key set for MCP freshness probes, " +
		"which no envelope sample reads or derives from. Every hold is a map lookup, insert, or delete, " +
		"with no I/O, emit, or channel wait inside one",
}

// TestEnvelopeSamplingNeverBlocksOnAnEmitHeldLock runs every method the daemon's
// sampling surface declares while each forbidden lock is held, and requires them
// all to return.
//
// A facet author adding a value to EnvelopeSampling gets this coverage with no
// test edit: the method set is read off the interface type, so a method added
// tomorrow is exercised tomorrow.
func TestEnvelopeSamplingNeverBlocksOnAnEmitHeldLock(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if sess.subagents == nil {
		t.Fatal("test session has no subagent manager; the subagent.mu case cannot be set up")
	}

	methods := envelopeSamplingMethodNames()
	if len(methods) == 0 {
		t.Fatal("EnvelopeSampling declares no methods; this test has stopped checking anything")
	}
	// Descendant installation is not an envelope consumer, but its atomic pair
	// accessor owes the identical Session.mu then frontier-leaf safety proof.
	methods = append(methods, "LatestExecutionFrontier")

	for _, lock := range envelopeSamplingForbiddenLocks {
		func() {
			release := lock.hold(sess)
			defer release()
			for _, method := range methods {
				if !callSamplerUnderHeldLock(t, sess, method, lock.String()) {
					// The next method would just spend another budget parking on
					// the same lock; one wedge names the problem.
					return
				}
			}
		}()
	}
}

func TestEnvelopeSamplingUsesAtomicPendingAskSnapshot(t *testing.T) {
	t.Parallel()
	iface := reflect.TypeFor[EnvelopeSampling]()
	if _, ok := iface.MethodByName("PendingAskSnapshot"); !ok {
		t.Fatal("EnvelopeSampling does not exercise the atomic pending-ask accessor")
	}
	for _, separate := range []string{"PendingQuestion", "PendingAskCalls"} {
		if _, ok := iface.MethodByName(separate); ok {
			t.Errorf("EnvelopeSampling exposes separate %s read instead of the atomic pair", separate)
		}
	}
	if _, ok := iface.MethodByName("AwaitingAnswerState"); !ok {
		t.Fatal("EnvelopeSampling does not exercise the atomic awaiting-answer accessor")
	}
	for _, separate := range []string{"AwaitingAnswer", "AwaitingAnswerTurnID"} {
		if _, ok := iface.MethodByName(separate); ok {
			t.Errorf("EnvelopeSampling exposes separate %s read instead of the atomic pair", separate)
		}
	}
}

// TestEverySamplingRelevantMutexIsClassified is the completeness half. The test
// above can only check the locks the table names, so a mutex added to Session or
// subagent must be classified as permitted or forbidden before it can be
// silently uncovered.
func TestEverySamplingRelevantMutexIsClassified(t *testing.T) {
	t.Parallel()
	forbidden := map[string]bool{}
	for _, lock := range envelopeSamplingForbiddenLocks {
		forbidden[lock.String()] = true
	}

	owners := []struct {
		name string
		typ  reflect.Type
	}{
		{"Session", reflect.TypeFor[Session]()},
		{"childCommittedSendState", reflect.TypeFor[childCommittedSendState]()},
		{"closeDeadline", reflect.TypeFor[closeDeadline]()},
		{"children.Drain", reflect.TypeFor[children.Drain]()},
		{"eventStream", reflect.TypeFor[eventStream]()},
		{"executionAnnouncements", reflect.TypeFor[conversation.ExecutionAnnouncements]()},
		{"admissionRuntime", reflect.TypeFor[admission.Runtime]()},
		{"goalRuntime", reflect.TypeFor[goal.Runtime]()},
		{"jobNotificationState", reflect.TypeFor[jobNotificationState]()},
		{"laneEvidenceState", reflect.TypeFor[laneEvidenceState]()},
		{"mcpRuntime", reflect.TypeFor[mcp.Runtime]()},
		{"memoryRuntime", reflect.TypeFor[memoryview.Runtime]()},
		{"notesRuntime", reflect.TypeFor[notes.Runtime]()},
		{"subagent", reflect.TypeFor[subagent]()},
	}

	declared := map[string]bool{}
	for _, owner := range owners {
		for _, field := range mutexFieldNames(owner.typ) {
			key := owner.name + "." + field
			declared[key] = true
			if forbidden[key] {
				continue
			}
			if _, ok := envelopeSamplingPermittedLocks[key]; ok {
				continue
			}
			t.Errorf("%s is a mutex no envelope-sampling rule classifies: add it to "+
				"envelopeSamplingForbiddenLocks, or to envelopeSamplingPermittedLocks with the "+
				"structural reason a sample may block on it", key)
		}
	}

	for key := range forbidden {
		if !declared[key] {
			t.Errorf("envelopeSamplingForbiddenLocks names %s, which is not a mutex field on that "+
				"struct any more: the table has drifted and is holding nothing", key)
		}
	}
	for key := range envelopeSamplingPermittedLocks {
		if !declared[key] {
			t.Errorf("envelopeSamplingPermittedLocks names %s, which is not a mutex field on that "+
				"struct any more: the exemption is stale", key)
		}
	}
}

// callSamplerUnderHeldLock invokes one sampling method and reports whether it
// returned inside the budget. It never touches t from the sampling goroutine, so
// a wedged sampler that finishes after the test cannot log into a finished test.
func callSamplerUnderHeldLock(t *testing.T, sess *Session, method, lockName string) bool {
	t.Helper()
	type outcome struct{ panicked any }
	done := make(chan outcome, 1)
	go func() {
		var out outcome
		defer func() {
			out.panicked = recover()
			done <- out
		}()
		callEnvelopeSamplingMethod(sess, method)
	}()

	select {
	case out := <-done:
		if out.panicked != nil {
			t.Errorf("EnvelopeSampling.%s panicked while %s was held: %v", method, lockName, out.panicked)
		}
		return true
	case <-time.After(samplerBudget):
		t.Errorf("EnvelopeSampling.%s did not return within %s while %s was held.\n\n"+
			"That is the daemon wedge: this method runs on the authoritative consumer's drain "+
			"goroutine, so a sample that waits on a lock an emitter holds stops the drain, fills "+
			"the event buffer, blocks the emitter inside that same critical section, and leaves "+
			"the session unclosable (the blocked send holds eventStream.mu.RLock; Close needs "+
			"eventStream.mu.Lock). Sample a value the session already published, or move the read out "+
			"from under %s.\n\n%s", method, samplerBudget, lockName, lockName, goroutineDump())
		return false
	}
}

// envelopeSamplingMethodNames reads the sampling surface off the interface type
// rather than a list, so the coverage tracks the contract.
func envelopeSamplingMethodNames() []string {
	iface := reflect.TypeFor[EnvelopeSampling]()
	names := make([]string, 0, iface.NumMethod())
	for method := range iface.Methods() {
		names = append(names, method.Name)
	}
	return names
}

// callEnvelopeSamplingMethod calls method on sess with zero-valued arguments.
// Every method on the interface is a read, so the arguments only have to be
// well-typed; what is under test is whether the call returns at all.
func callEnvelopeSamplingMethod(sess *Session, method string) {
	fn := reflect.ValueOf(sess).MethodByName(method)
	args := make([]reflect.Value, fn.Type().NumIn())
	for i := range args {
		args[i] = reflect.New(fn.Type().In(i)).Elem()
	}
	if fn.Type().IsVariadic() {
		fn.CallSlice(args)
		return
	}
	fn.Call(args)
}

func mutexFieldNames(typ reflect.Type) []string {
	mutex := reflect.TypeFor[sync.Mutex]()
	rwMutex := reflect.TypeFor[sync.RWMutex]()
	// Blocking on a traced lock is blocking on the mutex it wraps.
	traced := reflect.TypeFor[locktrace.Mutex]()
	tracedRW := reflect.TypeFor[tracedRWMutex]()
	var names []string
	for field := range typ.Fields() {
		switch field.Type {
		case mutex, rwMutex, traced, tracedRW:
			names = append(names, field.Name)
		}
	}
	return names
}

// goroutineDump is the evidence a wedge failure needs: the parked goroutine's
// stack names the exact mutex and the exact frame that reached it.
//
// It grows until the whole dump fits. runtime.Stack TRUNCATES at the buffer it
// is given and reports only what it wrote, so a fixed buffer silently drops the
// tail — which in a full-package run is most of the goroutines, including the
// one being looked for. A caller searching a truncated dump concludes the
// goroutine is not there.
func goroutineDump() string {
	for size := 1 << 20; ; size *= 2 {
		buf := make([]byte, size)
		if n := runtime.Stack(buf, true); n < size {
			return string(buf[:n])
		}
	}
}

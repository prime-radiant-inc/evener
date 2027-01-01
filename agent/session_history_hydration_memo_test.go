package agent

// Behaviour pins for the per-request fold pass over an unchanged history:
// preparation must not publish a fold that folded nothing, the resident
// history keeps its stubs, and hydration of a stubbed line decodes its
// recorded bytes once for the turn that asks, releasing them at the processed
// boundary. Readers that can run between turns decode without retaining, and a
// strategy that rewrites turns in place still publishes even when the length
// is unchanged.
//
// Not parallel: the hydration open counter swaps the package-level
// transcriptview.OpenTranscriptFile seam.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/sessionlog"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// historyRevisionForTest reads the revision a fold publication advances.
func historyRevisionForTest(t *testing.T, s *Session) int {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.historyRevision
}

// residentStubCount reports how many resident turns still carry a body stub.
func residentStubCount(t *testing.T, s *Session) int {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, turn := range s.history {
		if turn.BodyStub != nil {
			n++
		}
	}
	return n
}

// residentStubs copies the resident stub turns out of the history.
func residentStubs(t *testing.T, s *Session) []schema.Turn {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	var stubs []schema.Turn
	for _, turn := range s.history {
		if turn.BodyStub != nil {
			stubs = append(stubs, turn)
		}
	}
	return stubs
}

// countTranscriptOpens swaps the transcript open seam for a counter that only
// counts opens of this session's transcript. The returned reader distinguishes
// a second open of the same line, which is what a memo serves without.
func countTranscriptOpens(t *testing.T, s *Session) func() int {
	t.Helper()
	path := s.TranscriptPath()
	var mu sync.Mutex
	opens := 0
	original := transcriptview.OpenTranscriptFile
	transcriptview.OpenTranscriptFile = func(p, root string) (io.ReadCloser, error) {
		rc, err := original(p, root)
		if err == nil && p == path {
			mu.Lock()
			opens++
			mu.Unlock()
		}
		return rc, err
	}
	t.Cleanup(func() { transcriptview.OpenTranscriptFile = original })
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return opens
	}
}

// newSweptHistorySession records turns through the durable transcript door and
// sweeps their older half into stubs, the state a request over a large history
// starts from.
func newSweptHistorySession(t *testing.T, turns []schema.Turn) *Session {
	t.Helper()
	s := newHistoryStubTestSession(t)
	if s.strategy == nil {
		t.Fatal("session built no context strategy: preparation would take the no-fold path")
	}
	recordResidentTurns(t, s, turns...)
	stubbed := sweepResidentHistory(t, s)
	if want := len(turns) - 6; stubbed != want {
		t.Fatalf("sweep stubbed %d turns, want %d: the fixture must start from a stubbed history", stubbed, want)
	}
	return s
}

// assertTurnTextsInOrder requires every source turn text to appear, in order,
// in the projected messages.
func assertTurnTextsInOrder(t *testing.T, messages []llm.Message, texts []string) {
	t.Helper()
	next := 0
	for _, message := range messages {
		if next == len(texts) {
			break
		}
		if message.Text() == texts[next] {
			next++
		}
	}
	if next != len(texts) {
		t.Fatalf("projected messages reached source turn %d of %d: turns are missing from the request or out of order", next, len(texts))
	}
}

// TestPreparationKeepsStubbedHistory pins that a preparation whose fold found
// nothing to fold leaves the resident history stubbed: the sweep's memory is
// what the session holds between requests, and publication belongs to folds
// that actually rewrote history.
func TestPreparationKeepsStubbedHistory(t *testing.T) {
	turns := plainTurns(12)
	s := newSweptHistorySession(t, turns)
	texts := turnTexts(turns)
	revision := historyRevisionForTest(t, s)

	_, first := prepareRequestHistoryRound(t, s)
	assertTurnTextsInOrder(t, first.Messages, texts)
	if got := residentStubCount(t, s); got != 6 {
		t.Fatalf("after one preparation the resident history holds %d stubs, want 6: an unchanged fold published and un-stubbed it", got)
	}
	if got := historyRevisionForTest(t, s); got != revision {
		t.Fatalf("an unchanged preparation moved historyRevision from %d to %d", revision, got)
	}

	_, second := prepareRequestHistoryRound(t, s)
	if got := residentStubCount(t, s); got != 6 {
		t.Fatalf("after two preparations the resident history holds %d stubs, want 6", got)
	}
	firstJSON, err := json.Marshal(first)
	if err != nil {
		t.Fatalf("marshal first request: %v", err)
	}
	secondJSON, err := json.Marshal(second)
	if err != nil {
		t.Fatalf("marshal second request: %v", err)
	}
	if !bytes.Equal(firstJSON, secondJSON) {
		t.Fatalf("two preparations of the same history built different model requests:\nfirst:  %s\nsecond: %s", firstJSON, secondJSON)
	}
}

// TestPreparationDecodesEachStubbedLineOncePerTurn pins the memo's turn scope:
// the turn's first preparation decodes each stubbed line exactly once, later
// preparations in the same turn open the transcript for none of them, and the
// first preparation after a processed boundary decodes them again.
func TestPreparationDecodesEachStubbedLineOncePerTurn(t *testing.T) {
	turns := plainTurns(12)
	turns[1] = stringToolResultTurn("call-1", "tool output")
	s := newSweptHistorySession(t, turns)
	stubs := residentStubCount(t, s)
	opens := countTranscriptOpens(t, s)

	prepareRequestHistoryRound(t, s)
	if got := opens(); got != stubs {
		t.Fatalf("the turn's first preparation opened the transcript %d times, want %d: one decode per stubbed line", got, stubs)
	}
	prepareRequestHistoryRound(t, s)
	if got := opens(); got != stubs {
		t.Fatalf("the turn's second preparation opened the transcript %d more times, want none: a recorded line's decoded payload was served from no memo", got-stubs)
	}
	if refreshed := sweepResidentHistory(t, s); refreshed != 0 {
		t.Fatalf("the sweep stubbed %d turns on an already-stubbed history, want 0: the fixture must cross the boundary without minting", refreshed)
	}
	prepareRequestHistoryRound(t, s)
	if got := opens(); got != 2*stubs {
		t.Fatalf("the next turn's first preparation opened the transcript %d more times, want %d: hydration did not re-decode after the processed boundary", got-stubs, stubs)
	}
}

// TestStubSweepClearsTheHydrationMemo pins the memory claim behind keeping
// history stubbed: a preparation warms the memo, and the sweep at the processed
// boundary releases every decoded payload before it mints the next turn's
// stubs, so between turns the session holds stubs and no bodies.
func TestStubSweepClearsTheHydrationMemo(t *testing.T) {
	turns := plainTurns(12)
	turns[1] = stringToolResultTurn("call-1", "tool output")
	s := newSweptHistorySession(t, turns)
	stubs := residentStubCount(t, s)
	opens := countTranscriptOpens(t, s)
	prepareRequestHistoryRound(t, s)
	if got := opens(); got != stubs {
		t.Fatalf("a preparation over a stubbed history opened the transcript %d times, want %d: this pin would pass without a memo", got, stubs)
	}
	prepareRequestHistoryRound(t, s)
	if got := opens(); got != stubs {
		t.Fatalf("the turn's second preparation opened the transcript %d more times, want none: the first preparation did not warm the memo", got-stubs)
	}
	sweepResidentHistory(t, s)
	prepareRequestHistoryRound(t, s)
	if got := opens(); got != 2*stubs {
		t.Fatalf("the processed-boundary sweep left decoded payloads resident: the next preparation opened the transcript %d times, want %d new opens", got-stubs, stubs)
	}
}

// TestMetadataReadDoesNotRetainHydration pins that a between-turn reader decodes
// without filling the memo: the metadata autosave reads the stubbed first user
// input after the sweep, and that read must not leave a body resident.
func TestMetadataReadDoesNotRetainHydration(t *testing.T) {
	turns := plainTurns(12)
	s := newSweptHistorySession(t, turns)
	stubs := residentStubCount(t, s)
	opens := countTranscriptOpens(t, s)
	if got, want := s.extractOriginalPrompt(), turns[0].Message.Text(); got != want {
		t.Fatalf("original prompt = %q, want the recorded first input %q", got, want)
	}
	if got := opens(); got != 1 {
		t.Fatalf("the metadata read opened the transcript %d times, want 1", got)
	}
	prepareRequestHistoryRound(t, s)
	if got := opens(); got != 1+stubs {
		t.Fatalf("the metadata read left decoded payloads resident: the next preparation opened the transcript %d more times, want %d", got-1, stubs)
	}
}

// TestManualCompactionDoesNotRetainHydration pins that a manual compaction of a
// stubbed history decodes what it summarizes without filling the memo: the
// compaction runs outside a model turn, so its bodies must not outlive it.
func TestManualCompactionDoesNotRetainHydration(t *testing.T) {
	s := newSweptHistorySession(t, plainTurns(12))
	stubs := residentStubs(t, s)
	if len(stubs) == 0 {
		t.Fatal("the fixture left no stub for manual compaction to read")
	}
	opens := countTranscriptOpens(t, s)
	before := historyRevisionForTest(t, s)
	if err := s.requestForceCompact(""); err != nil {
		t.Fatalf("request force compact: %v", err)
	}
	s.applyPendingForceCompact(context.Background())
	if got := historyRevisionForTest(t, s); got == before {
		t.Fatal("manual compaction published nothing: the pin would pass without hydrating")
	}
	if got := opens(); got == 0 {
		t.Fatal("manual compaction opened the transcript no times: the pin would pass without hydrating")
	}
	beforeHydrate := opens()
	if _, err := s.hydration.HydrateTurn(context.Background(), s.TranscriptPath(), s.stateDir, stubs[0], true); err != nil {
		t.Fatalf("hydrate a line manual compaction decoded: %v", err)
	}
	if got := opens(); got != beforeHydrate+1 {
		t.Fatalf("hydrating a line manual compaction decoded opened the transcript %d times, want 1: a between-turn fold retained bodies", got-beforeHydrate)
	}
}

// TestPreparationPublishesAnInPlaceStrategyRewrite pins that a strategy which
// replaces a turn without changing history length still publishes. OODA's
// orientation banner is swapped one-for-one on every round, so its net delta is
// zero while the banner content changes; discarding the rewrite leaves the stale
// banner resident.
func TestPreparationPublishesAnInPlaceStrategyRewrite(t *testing.T) {
	turns := plainTurns(12)
	s := newSweptHistorySession(t, turns)
	log, err := sessionlog.NewSessionLog(schema.SessionLogPath(s.StateDir(), s.ID()))
	if err != nil {
		t.Fatalf("open session log: %v", err)
	}
	if err := log.Append(sessionlog.SessionLogEntry{Turn: 1, Action: "assistant", Summary: "started", Outcome: "success"}); err != nil {
		t.Fatalf("seed session log: %v", err)
	}
	ooda, err := contextmgr.NewOODAStrategy(s.contextMgr, &ctxHost{s})
	if err != nil {
		t.Fatalf("build ooda strategy: %v", err)
	}
	s.strategy = ooda
	// The opening user turn captured the in-flight boundary before the fold
	// ran, so the banner OODA appends sits at or after it: a later one-for-one
	// swap reports a zero net delta.
	s.mu.Lock()
	s.turnBaselineCaptured = true
	s.turnBoundaries.InFlight = len(s.history)
	s.mu.Unlock()

	prepareRequestHistoryRound(t, s)
	s.mu.Lock()
	if got, want := len(s.history), len(turns)+1; got != want {
		s.mu.Unlock()
		t.Fatalf("the first preparation left %d turns, want %d: no orientation banner was installed", got, want)
	}
	first := s.history[len(s.history)-1]
	s.mu.Unlock()
	if first.Kind != schema.TurnSteering {
		t.Fatalf("last turn kind %q, want a steering banner", first.Kind)
	}

	prepareRequestHistoryRound(t, s)
	s.mu.Lock()
	defer s.mu.Unlock()
	if got, want := len(s.history), len(turns)+1; got != want {
		t.Fatalf("the second preparation left %d turns, want %d: a swap must not change the length", got, want)
	}
	second := s.history[len(s.history)-1]
	if second.Kind != schema.TurnSteering || second.Timestamp.Equal(first.Timestamp) {
		t.Fatal("the second preparation kept the previous orientation banner: a zero-delta strategy rewrite was not published")
	}
}

// TestHydrationMemoServesTheRecordedBytes pins that a memo hit hands back
// exactly what a fresh decode of the recorded range holds, so a memo serving
// stale bytes fails here.
func TestHydrationMemoServesTheRecordedBytes(t *testing.T) {
	turns := plainTurns(12)
	turns[1] = stringToolResultTurn("call-1", "tool output")
	s := newSweptHistorySession(t, turns)
	prepareRequestHistoryRound(t, s)
	prepareRequestHistoryRound(t, s)

	stubs := residentStubs(t, s)
	if len(stubs) != 6 {
		t.Fatalf("resident history holds %d stubs, want 6", len(stubs))
	}
	for _, stub := range stubs {
		fresh, err := transcriptview.ReadTranscriptEntryAt(context.Background(), s.TranscriptPath(), s.stateDir, stub.Stored.Offset, stub.Stored.Length)
		if err != nil {
			t.Fatalf("read recorded line at %d+%d: %v", stub.Stored.Offset, stub.Stored.Length, err)
		}
		hydrated, err := s.hydration.HydrateTurn(context.Background(), s.TranscriptPath(), s.stateDir, stub, true)
		if err != nil {
			t.Fatalf("hydrate stubbed turn: %v", err)
		}
		if hydrated.BodyStub != nil {
			t.Fatal("a hydrated turn still carries its body stub")
		}
		want := fresh.Turn.Message.Content
		if len(hydrated.Message.Content) != len(want) {
			t.Fatalf("hydrated %d parts, recorded line holds %d", len(hydrated.Message.Content), len(want))
		}
		for i := range want {
			got := hydrated.Message.Content[i]
			if got.Kind != want[i].Kind {
				t.Fatalf("part %d kind %q, recorded kind %q", i, got.Kind, want[i].Kind)
			}
			switch got.Kind {
			case llm.ContentText:
				if got.Text != want[i].Text {
					t.Fatalf("part %d text %q, recorded text %q", i, got.Text, want[i].Text)
				}
			case llm.ContentToolResult:
				if got.ToolResult == nil || want[i].ToolResult == nil {
					t.Fatalf("part %d tool result missing on one side", i)
				}
				if got.ToolResult.ToolCallID != want[i].ToolResult.ToolCallID {
					t.Fatalf("part %d tool call %q, recorded tool call %q", i, got.ToolResult.ToolCallID, want[i].ToolResult.ToolCallID)
				}
				if !reflect.DeepEqual(got.ToolResult.Content, want[i].ToolResult.Content) {
					t.Fatalf("part %d content %#v, recorded content %#v", i, got.ToolResult.Content, want[i].ToolResult.Content)
				}
				if !bytes.Equal(got.ToolResult.ToolState, want[i].ToolResult.ToolState) {
					t.Fatalf("part %d tool state %s, recorded tool state %s", i, got.ToolResult.ToolState, want[i].ToolResult.ToolState)
				}
			}
		}
	}
}

// TestPreparationKeepsTheInputMeasurement pins that an unchanged preparation
// leaves the request measurement valid: historyRevision does not move, so the
// prefix the provider priced is still the one resident, which keeps the
// token-estimate memo and the read-before-write guard armed.
func TestPreparationKeepsTheInputMeasurement(t *testing.T) {
	s := newSweptHistorySession(t, plainTurns(12))
	prepareRequestHistoryRound(t, s)

	s.mu.Lock()
	measurement := s.requestMeasurement
	capturedLen := len(s.history)
	revision := s.historyRevision
	s.mu.Unlock()
	prepareRequestHistoryRound(t, s)

	s.mu.Lock()
	resident := append([]schema.Turn{}, s.history...)
	currentRevision := s.historyRevision
	currentSystemPrompt := s.cachedSystemPrompt
	currentToolDefsGen := s.toolAdvert.Generation
	s.mu.Unlock()
	stale := measurement
	if _, _, ok := stale.Settle(resident, currentRevision+1, currentSystemPrompt, currentToolDefsGen); ok {
		t.Fatal("settlement accepted a stale revision: preparation left no request measurement to settle against")
	}
	appended := append(resident, schema.NewTurn(schema.TurnUserInput, llm.User("turn appended after preparation")))
	settled := measurement
	length, _, ok := settled.Settle(appended, currentRevision, currentSystemPrompt, currentToolDefsGen)
	if !ok {
		t.Fatalf("a second preparation of the same history invalidated the first request's input measurement: revision %d, historyRevision %d", revision, currentRevision)
	}
	if length != capturedLen {
		t.Fatalf("settlement returned prefix %d, want the captured %d-turn prefix: the first measurement no longer covers the resident prefix", length, capturedLen)
	}
}

// newStubBenchSession builds a session whose older history is swept into
// stubs, the state a request over a session that outgrew its context window
// starts from.
func newStubBenchSession(b *testing.B, turns int) *Session {
	b.Helper()
	s, err := NewSession(benchClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(b.TempDir()), SessionConfig{
		StateDir:         b.TempDir(),
		AgentsDocPath:    filepath.Join(b.TempDir(), "no-personal-AGENTS.md"),
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		b.Fatalf("NewSession: %v", err)
	}
	b.Cleanup(s.Close)
	for _, turn := range plainTurns(turns) {
		s.recordTurn(turn, turn)
	}
	s.attentionMu.Lock()
	s.mu.Lock()
	stubbed := s.stubResidentHistoryLocked(s.profile.Resolved())
	s.mu.Unlock()
	s.attentionMu.Unlock()
	if stubbed == 0 {
		b.Fatal("sweep stubbed no turns: the fixture would measure the all-resident path")
	}
	return s
}

// BenchmarkPrepareModelRequestHistoryStubMemo measures a steady-state
// preparation over a swept history: the turn's first preparation decodes every
// stubbed line, and this lane measures what a later request in the same turn
// pays — the fold pass and the request clone over stubs served from the memo.
func BenchmarkPrepareModelRequestHistoryStubMemo(b *testing.B) {
	for _, turns := range []int{150, 1024} {
		b.Run(strconv.Itoa(turns), func(b *testing.B) {
			s := newStubBenchSession(b, turns)
			prepareRequestHistoryRound(b, s)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				prepareRequestHistoryRound(b, s)
			}
		})
	}
}

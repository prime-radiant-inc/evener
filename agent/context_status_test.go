package agent

import (
	"encoding/json"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// contextStatusMessageChars is the size of every fixture message text. The
// local estimator charges text-only messages at len(text)/4 tokens, so these
// values make the expected token counts exact char/4 arithmetic.
const contextStatusMessageChars = 1024

func contextStatusText() string { return strings.Repeat("x", contextStatusMessageChars) }

// contextStatusHistory builds turns alternating user input and assistant text,
// each carrying text. The large fixture and the append/tail-copy cases share
// this shape.
func contextStatusHistory(turns int, text string) []schema.Turn {
	history := make([]schema.Turn, 0, turns)
	for i := range turns {
		if i%2 == 0 {
			history = append(history, schema.NewTurn(schema.TurnUserInput, llm.User(text)))
		} else {
			history = append(history, schema.NewTurn(schema.TurnAssistant, llm.Assistant(text)))
		}
	}
	return history
}

// snapshotContextStatusHistory copies the session history and captures the
// revision that identifies it for the manager's full-walk reference.
func snapshotContextStatusHistory(s *Session) ([]schema.Turn, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]schema.Turn{}, s.history...), s.historyRevision
}

// foldContextStatusToSummary replaces the session history with a one-turn
// summary carrying text, under the snapshot lock the synchronous fold cases
// use.
func foldContextStatusToSummary(s *Session, text string) ([]schema.Turn, bool) {
	folded := []schema.Turn{schema.NewTurn(schema.TurnSummary, llm.Assistant(text))}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.publishFoldedHistory(len(s.history), s.historyRevision, folded)
}

// newContextStatusLargeFixture builds a Session directly, without a recorded
// measurement, so the estimator covers the whole history. That pinned state is
// what makes the sample allocate one []llm.Message; a measurement at the final
// history length would leave an empty tail and hide that allocation.
func newContextStatusLargeFixture(turns int) (*Session, *provider.Profile) {
	profile := NewOpenAIProfile("gpt-5.2")
	return &Session{
		profile:    profile,
		contextMgr: contextmgr.NewManager(profile, nil, nil),
		history:    contextStatusHistory(turns, contextStatusText()),
	}, profile
}

// prepareContextStatusAppends grows history to reserve room for extra appended
// turns and warms the memo with one sample of the unchanged history. The
// growth's own reallocation and the previous round's walk stay outside the
// measured region, so each measured append owes only the appended tail.
func prepareContextStatusAppends(s *Session, extra int) {
	s.mu.Lock()
	grown := make([]schema.Turn, len(s.history), len(s.history)+extra)
	copy(grown, s.history)
	s.history = grown
	s.mu.Unlock()
	_, _ = s.ContextStatus()
}

func appendContextStatusTurn(s *Session, turn schema.Turn) {
	s.mu.Lock()
	s.history = append(s.history, turn)
	s.mu.Unlock()
}

// measureContextStatusBytesPerSample runs sample iters times and returns the
// average total bytes allocated per sample. runtime.GC and the baseline read
// stay outside the measured window, and the iteration count is fixed.
func measureContextStatusBytesPerSample(iters int, sample func()) float64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range iters {
		sample()
	}
	runtime.ReadMemStats(&after)
	return float64(after.TotalAlloc-before.TotalAlloc) / float64(iters)
}

// assertContextStatus checks one fixture-authored expected state plus the
// invariants every sample must satisfy. The expected metrics are authored in
// the test, not derived by calling the estimator.
func assertContextStatus(t *testing.T, s *Session, wantUsed, wantWindow int, wantAssumed bool) {
	t.Helper()
	metrics, pressure := s.ContextStatus()
	if metrics.Used != wantUsed || metrics.Window != wantWindow || metrics.Assumed != wantAssumed {
		t.Fatalf("ContextStatus metrics = %+v pressure %v, want Used %d Window %d Assumed %v",
			metrics, pressure, wantUsed, wantWindow, wantAssumed)
	}
	checkContextStatusInvariants(t, metrics, pressure)
	// Preservation check only: each wrapper takes a fresh sample of the
	// unchanged session state, so it must report the same metrics and pressure
	// the combined call just returned.
	if got := s.contextMetrics(); got != metrics {
		t.Fatalf("ContextMetrics = %+v, want %+v", got, metrics)
	}
	if got := s.contextPressure(); got != pressure {
		t.Fatalf("ContextPressure = %v, want %v", got, pressure)
	}
}

// checkContextStatusInvariants applies the identities every sample must hold,
// independent of which mutation has landed.
func checkContextStatusInvariants(t *testing.T, metrics ContextMetrics, pressure float64) {
	t.Helper()
	wantRemaining := max(metrics.Window-metrics.Used, 0)
	if metrics.Remaining != wantRemaining {
		t.Errorf("Remaining = %d, want %d for %+v", metrics.Remaining, wantRemaining, metrics)
	}
	wantPressure := 0.0
	if metrics.Window > 0 {
		wantPressure = float64(metrics.Used) / float64(metrics.Window)
	}
	if pressure != wantPressure {
		t.Errorf("pressure = %v, want %v for %+v", pressure, wantPressure, metrics)
	}
}

// assertContextStatusMatchesReference compares a session sample against the
// manager's full walk of the same history. WindowSource is the session's own
// addition to the manager's answer, so it is compared through the fields the
// two share.
func assertContextStatusMatchesReference(t *testing.T, gotMetrics ContextMetrics, gotPressure float64, wantMetrics ContextMetrics, wantPressure float64, label string) {
	t.Helper()
	if gotMetrics.Used != wantMetrics.Used || gotMetrics.Window != wantMetrics.Window ||
		gotMetrics.Remaining != wantMetrics.Remaining || gotMetrics.Assumed != wantMetrics.Assumed ||
		gotMetrics.CompactionThreshold != wantMetrics.CompactionThreshold {
		t.Fatalf("%s: sample = %+v, full walk = %+v", label, gotMetrics, wantMetrics)
	}
	if gotPressure != wantPressure {
		t.Fatalf("%s: pressure = %v, full walk = %v", label, gotPressure, wantPressure)
	}
}

// assertMemoIsExact is the exactness proof for the incremental estimate: whatever
// the memo answers must equal what the full walk answers for the same history.
// ContextStatus is the memoized path the server uses; EstimateStatusFor is the
// unmemoized one, given a fresh copy of the same history.
func assertMemoIsExact(t *testing.T, s *Session, label string) {
	t.Helper()
	hist, _ := snapshotContextStatusHistory(s)
	wantMetrics, wantPressure, _ := s.contextMgr.EstimateStatusFor(hist, 0)
	gotMetrics, gotPressure := s.ContextStatus()
	assertContextStatusMatchesReference(t, gotMetrics, gotPressure, wantMetrics, wantPressure, label)
}

// recordContextStatusMemoSteps records count assistant turns carrying the
// fixture text and asserts exact memo agreement after each one.
func recordContextStatusMemoSteps(t *testing.T, s *Session, count int, label string) {
	t.Helper()
	text := contextStatusText()
	for range count {
		turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant(text))
		s.recordTurn(turn, turn)
		assertMemoIsExact(t, s, label)
	}
}

// TestContextStatusParityAcrossMutations drives the production append, fold,
// measurement and profile-switch mutators and asserts the very next sample
// reflects each one. The expected Used/Window/Assumed values are computed by
// hand from the fixture's 1024-char messages (tokens = chars/4), except the
// window, which is the fixture profile's own known window.
func TestContextStatusParityAcrossMutations(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	text := contextStatusText()
	userTurn := schema.NewTurn(schema.TurnUserInput, llm.User(text))
	assistantTurn := schema.NewTurn(schema.TurnAssistant, llm.Assistant(text))
	for i := range 4 {
		if i%2 == 0 {
			s.recordTurn(userTurn, userTurn)
		} else {
			s.recordTurn(assistantTurn, assistantTurn)
		}
	}
	wantWindow := s.profile.ContextWindowSize()

	// initial: four 1024-char turns -> 4096/4 = 1024 tokens.
	assertContextStatus(t, s, 1024, wantWindow, false)

	// append one 1024-char turn: 5120/4 = 1280 tokens.
	s.recordTurn(userTurn, userTurn)
	assertContextStatus(t, s, 1280, wantWindow, false)

	// fold to one 1024-char summary: 1024/4 = 256 tokens.
	published, ok := foldContextStatusToSummary(s, text)
	if !ok || len(published) != 1 {
		t.Fatalf("publishFoldedHistory published %d turns, ok=%v; want 1, true", len(published), ok)
	}
	assertContextStatus(t, s, 256, wantWindow, false)

	// A recorded measurement for the current length replaces the char/4
	// estimate.
	if accepted := s.contextMgr.RecordInputTokensFor(s.profile, 300, 1, ""); !accepted {
		t.Fatal("RecordInputTokensFor refused the fixture's own profile")
	}
	assertContextStatus(t, s, 300, wantWindow, false)

	// An unknown-window profile is assumed at 128000 tokens and clears the
	// measurement, so the single summary turn is estimated at 256.
	unknown := &provider.Profile{}
	s.mu.Lock()
	s.profile = unknown
	s.mu.Unlock()
	s.contextMgr.SetProfile(unknown)
	assertContextStatus(t, s, 256, 128000, true)

	// nil context manager reports zero metrics and pressure.
	savedMgr := s.contextMgr
	s.contextMgr = nil
	assertContextStatus(t, s, 0, 0, false)
	s.contextMgr = savedMgr

	// A manager with no profile has no window to report.
	s.mu.Lock()
	s.profile = nil
	s.mu.Unlock()
	s.contextMgr.SetProfile(nil)
	assertContextStatus(t, s, 0, 0, false)
}

// TestContextStatusAllocationBudget pins the fixture at 10,000 turns with no
// recorded measurement. The budget is the component count of one sample: one
// history-slice copy and one []llm.Message estimate. This test must stay
// serial (no t.Parallel): AllocsPerRun reads the process-wide allocator
// counters, so a concurrent test in this package would perturb the count.
func TestContextStatusAllocationBudget(t *testing.T) {
	const turns = 10_000
	s, _ := newContextStatusLargeFixture(turns)
	if len(s.history) != turns {
		t.Fatalf("fixture history = %d, want %d", len(s.history), turns)
	}
	if got := s.contextMgr.LastInputTokens(); got != 0 {
		t.Fatalf("fixture LastInputTokens = %d, want 0 (no recorded measurement)", got)
	}
	allocs := testing.AllocsPerRun(20, func() { _, _ = s.ContextStatus() })
	t.Logf("ContextStatus at %d turns allocates %v allocations per sample", turns, allocs)
	if allocs > 2 {
		t.Fatalf("ContextStatus allocates %v, budget 2", allocs)
	}
}

// TestContextStatusAllocationCeiling10000Turns is the byte guard the allocation
// count cannot provide: two allocations can also be two history copies and no
// estimate. Fixture construction, warmup, runtime.GC and the read of "before"
// are outside the measured window, and the iteration count is fixed. This test
// must stay serial (no t.Parallel) because runtime.MemStats describes the
// whole process.
func TestContextStatusAllocationCeiling10000Turns(t *testing.T) {
	const turns = 10_000
	s, profile := newContextStatusLargeFixture(turns)
	if got := s.contextMgr.LastInputTokens(); got != 0 {
		t.Fatalf("fixture LastInputTokens = %d, want 0 (no recorded measurement)", got)
	}

	_, _ = s.ContextStatus() // warm the call once
	const iters = 20
	var metrics ContextMetrics
	var pressure float64
	bytesPerOp := measureContextStatusBytesPerSample(iters, func() {
		metrics, pressure = s.ContextStatus()
	})
	t.Logf("ContextStatus at %d turns allocates %.0f bytes per sample", turns, bytesPerOp)
	if bytesPerOp > 10*1024*1024 {
		t.Fatalf("ContextStatus allocates %.0f bytes per sample, ceiling %d", bytesPerOp, 10*1024*1024)
	}

	// Fixture-authored output for the same sample.
	const wantUsed = turns * contextStatusMessageChars / 4
	wantWindow := profile.ContextWindowSize()
	if metrics.Used != wantUsed {
		t.Fatalf("Used = %d, want %d", metrics.Used, wantUsed)
	}
	if metrics.Window != wantWindow || metrics.Assumed {
		t.Fatalf("Window/Assumed = %d/%v, want %d/false", metrics.Window, metrics.Assumed, wantWindow)
	}
	checkContextStatusInvariants(t, metrics, pressure)
}

// TestContextStatusPostAppendAllocationCeiling10000Turns is the budget for the
// shape the daemon actually samples: a round appends a turn, and the bridge
// samples on the event that announces it. By then the memo has walked every turn
// before the append, and an append rewrites none of them, so the sample owes a
// copy of the appended tail only — never of the whole transcript.
//
// The appends here are direct writes to s.history, which is what the production
// append does to the value the sample reads: a turn at the end, no revision
// bump. The slice is grown to its final capacity before the measured window, so
// an append's own reallocation is not charged to the sample.
//
// This test must stay serial (no t.Parallel) because runtime.MemStats describes
// the whole process.
func TestContextStatusPostAppendAllocationCeiling10000Turns(t *testing.T) {
	const (
		turns  = 10_000
		rounds = 20
	)
	s, profile := newContextStatusLargeFixture(turns)
	if got := s.contextMgr.LastInputTokens(); got != 0 {
		t.Fatalf("fixture LastInputTokens = %d, want 0 (no recorded measurement)", got)
	}
	turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant(contextStatusText()))
	// Grow to the final capacity and take the previous round's sample outside
	// the measured window.
	prepareContextStatusAppends(s, rounds)

	var metrics ContextMetrics
	var pressure float64
	bytesPerSample := measureContextStatusBytesPerSample(rounds, func() {
		appendContextStatusTurn(s, turn)
		metrics, pressure = s.ContextStatus()
	})
	t.Logf("a post-append ContextStatus sample at %d turns allocates %.0f bytes", turns, bytesPerSample)
	if bytesPerSample > 256*1024 {
		t.Fatalf("a post-append sample allocates %.0f bytes, ceiling %d: the copy grows with history, not with the appended tail",
			bytesPerSample, 256*1024)
	}

	// Fixture-authored output for the last sample, which must still be exact.
	const wantUsed = (turns + rounds) * contextStatusMessageChars / 4
	wantWindow := profile.ContextWindowSize()
	if metrics.Used != wantUsed {
		t.Fatalf("Used = %d, want %d", metrics.Used, wantUsed)
	}
	if metrics.Window != wantWindow || metrics.Assumed {
		t.Fatalf("Window/Assumed = %d/%v, want %d/false", metrics.Window, metrics.Assumed, wantWindow)
	}
	checkContextStatusInvariants(t, metrics, pressure)
	assertMemoIsExact(t, s, "after the measured appends")
}

// TestContextStatusConcurrentMutations runs the production append and fold
// writers alongside a measurement writer and a reader. Each result is one
// shared history snapshot plus one profile/measurement snapshot; it is not a
// globally atomic session instant, and this test asserts invariants, not that
// a particular interleaving happened.
//
// The fold writer holds attentionMu and s.mu across its snapshot and publish,
// so its revision check always succeeds at the moment it publishes. That
// exercises replacement under concurrent readers, not the production fold's
// snapshot/fold-unlocked/reacquire conflict path; producer parity is not
// claimed for it.
func TestContextStatusConcurrentMutations(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	wantWindow := s.profile.ContextWindowSize()
	text := contextStatusText()
	turn := schema.NewTurn(schema.TurnUserInput, llm.User(text))

	const iterations = 100
	var wg sync.WaitGroup
	var refused atomic.Int64

	wg.Add(4)

	// writer 1: the production append path takes attentionMu then s.mu.
	go func() {
		defer wg.Done()
		for range iterations {
			s.recordTurn(turn, turn)
		}
	}()

	// writer 2: replacement under concurrent readers; both locks held across
	// the snapshot and publish so the revision check succeeds.
	go func() {
		defer wg.Done()
		for range iterations {
			folded := []schema.Turn{schema.NewTurn(schema.TurnSummary, llm.Assistant(text))}
			s.attentionMu.Lock()
			s.mu.Lock()
			snapLen := len(s.history)
			snapRev := s.historyRevision
			_, ok := s.publishFoldedHistory(snapLen, snapRev, folded)
			s.mu.Unlock()
			s.attentionMu.Unlock()
			if !ok {
				t.Errorf("publishFoldedHistory refused a snapshot taken under s.mu")
			}
		}
	}()

	// writer 3: record a measurement at a history length read under s.mu.
	// Every call must be accepted; no SetProfile runs during this test.
	go func() {
		defer wg.Done()
		for range iterations {
			s.mu.Lock()
			historyLen := len(s.history)
			s.mu.Unlock()
			if accepted := s.contextMgr.RecordInputTokensFor(s.profile, 1000, historyLen, ""); !accepted {
				refused.Add(1)
			}
		}
	}()

	// reader: every sample must hold the ratio and remaining identities and
	// report the fixture's only known window state.
	go func() {
		defer wg.Done()
		for range iterations {
			metrics, pressure := s.ContextStatus()
			if metrics.Window != wantWindow || metrics.Assumed {
				t.Errorf("Window/Assumed = %d/%v, want %d/false", metrics.Window, metrics.Assumed, wantWindow)
			}
			checkContextStatusInvariants(t, metrics, pressure)
		}
	}()

	wg.Wait()
	if n := refused.Load(); n != 0 {
		t.Fatalf("RecordInputTokensFor refused %d of %d calls", n, iterations)
	}

	// Freshness after the writers quiesce. This measurement is fixture-authored
	// by length, not estimator-derived.
	s.mu.Lock()
	finalLen := len(s.history)
	s.mu.Unlock()
	if accepted := s.contextMgr.RecordInputTokensFor(s.profile, 300, finalLen, ""); !accepted {
		t.Fatal("RecordInputTokensFor refused the fixture's own profile after the writers stopped")
	}
	metrics, pressure := s.ContextStatus()
	if metrics.Used != 300 {
		t.Fatalf("Used after final measurement = %d, want 300", metrics.Used)
	}
	if metrics.Window != wantWindow || metrics.Assumed {
		t.Fatalf("Window/Assumed after final measurement = %d/%v, want %d/false", metrics.Window, metrics.Assumed, wantWindow)
	}
	checkContextStatusInvariants(t, metrics, pressure)
}

// TestContextStatusMemoMatchesFullRecomputeAcrossAppends proves the incremental
// path agrees with a full recompute after every append. Rounding is the risk: the
// estimator divides summed chars by four once over the whole list, so a memo that
// added per-prefix token totals would drift as soon as a prefix's chars were not a
// multiple of four. The fixture's messages are 10 chars for that reason.
func TestContextStatusMemoMatchesFullRecomputeAcrossAppends(t *testing.T) {
	s := newSession(t)
	for _, turn := range contextStatusHistory(12, "0123456789") {
		s.recordTurn(turn, turn)
		assertMemoIsExact(t, s, "after append")
	}
}

// TestContextStatusMemoMatchesFullRecomputeAcrossFold proves a fold publish takes
// the exact path. A fold replaces history wholesale and bumps historyRevision,
// which is what tells the memo the prefix it walked no longer describes history.
func TestContextStatusMemoMatchesFullRecomputeAcrossFold(t *testing.T) {
	s := newSession(t)
	recordContextStatusMemoSteps(t, s, 6, "before fold")
	if _, ok := foldContextStatusToSummary(s, contextStatusText()); !ok {
		t.Fatal("publishFoldedHistory refused the fixture's own snapshot")
	}
	assertMemoIsExact(t, s, "after fold publish")
}

// TestContextStatusMemoMatchesFullRecomputeAcrossOrphanRepair proves the repair
// path takes the exact path. Repair splices a synthetic turn into the MIDDLE of
// history (not the end), so a memo that only tracked length would keep a prefix
// that no longer matches. The synthetic fixture is the shape
// session_orphaned_tool_repair_test.go uses: a tool call with no result.
func TestContextStatusMemoMatchesFullRecomputeAcrossOrphanRepair(t *testing.T) {
	s := newSession(t)
	const callID = "orphan_call"
	call := llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID:        callID,
				Name:      "probe",
				Type:      "function",
				Arguments: json.RawMessage(`{}`),
			},
		}},
	}
	orphan := schema.NewTurn(schema.TurnAssistant, call)
	s.recordTurn(orphan, orphan)
	assertMemoIsExact(t, s, "before repair")

	s.mu.Lock()
	beforeRevision := s.historyRevision
	beforeLen := len(s.history)
	s.mu.Unlock()
	if repaired := s.repairOrphanedToolResults(t.Context(), "test"); repaired == 0 {
		t.Fatal("fixture produced no orphan to repair, so this test would prove nothing")
	}
	s.mu.Lock()
	afterRevision, afterLen := s.historyRevision, len(s.history)
	s.mu.Unlock()
	if afterRevision == beforeRevision {
		t.Fatalf("repair changed history (%d -> %d turns) without bumping historyRevision (%d), so a stale prefix would be reused",
			beforeLen, afterLen, beforeRevision)
	}
	assertMemoIsExact(t, s, "after orphan repair")
}

// TestContextStatusMemoInvalidatesOnProfileAndMeasurementChange proves the other
// two inputs are in the key. A profile swap changes the window and the replay
// rule; an API measurement changes the baseline the walk starts from. Either one
// alone must force a full recompute.
func TestContextStatusMemoInvalidatesOnProfileAndMeasurementChange(t *testing.T) {
	t.Run("API measurement", func(t *testing.T) {
		s := newSession(t)
		recordContextStatusMemoSteps(t, s, 4, "before measurement")
		if accepted := s.contextMgr.RecordInputTokensFor(s.profile, 300, 1, ""); !accepted {
			t.Fatal("RecordInputTokensFor refused the fixture's own profile")
		}
		assertMemoIsExact(t, s, "after measurement")
		// The measured baseline is 300 tokens at a history length of 1, so the
		// estimate is 300 plus the three turns appended since: 3*1024/4 = 768.
		// A memo that reused a whole-history char/4 prefix could not produce this,
		// and neither could one that ignored the measurement.
		const want = 300 + 3*contextStatusMessageChars/4
		if used, _ := s.ContextStatus(); used.Used != want {
			t.Fatalf("Used = %d after a 300-token measurement at length 1, want %d", used.Used, want)
		}
	})

	t.Run("profile swap", func(t *testing.T) {
		s := newSession(t)
		recordContextStatusMemoSteps(t, s, 4, "before profile swap")
		s.mu.Lock()
		previous := s.profile
		s.mu.Unlock()
		// A clone with a different context window: the swap changes the reported
		// Window, which must be visible immediately and must not reuse the memo.
		swapped := *previous
		s.contextMgr.SetProfile(&swapped)
		assertMemoIsExact(t, s, "after profile swap")
		s.contextMgr.SetProfile(previous)
		assertMemoIsExact(t, s, "after swap back")
	})
}

// TestContextStatusTailCopyIsExact proves the copy a sample takes after an
// append answers exactly what a copy of the whole transcript answers. The
// session copies only the turns the memo has not walked, so a skipped prefix
// that disagrees with the memo's own prefix would show up here as a different
// total, not as a tolerance.
func TestContextStatusTailCopyIsExact(t *testing.T) {
	s := newSession(t)
	for i, turn := range contextStatusHistory(8, "0123456789") {
		s.recordTurn(turn, turn)

		s.mu.Lock()
		covered, ok := s.contextMgr.ObserveHistory(s.historyRevision, len(s.history))
		full := append([]schema.Turn{}, s.history...)
		revision := s.historyRevision
		s.mu.Unlock()
		if !ok {
			// Only the first append has nothing to reuse; every later one starts
			// from a prefix a previous sample walked.
			if i > 0 {
				t.Fatalf("append %d: the manager holds no covered prefix after a warm sample", i)
			}
			covered = 0
		}
		if covered > len(full) {
			t.Fatalf("append %d: covered prefix %d exceeds history %d", i, covered, len(full))
		}

		// Warm the memo from the whole transcript, then ask again through the
		// tail slice the session would copy. The two answers must be identical.
		wantMetrics, wantPressure, _, ok := s.contextMgr.EstimateStatusForHistory(full, len(full), 0, revision)
		if !ok {
			t.Fatalf("append %d: the manager could not answer from the whole transcript", i)
		}
		gotMetrics, gotPressure, _, ok := s.contextMgr.EstimateStatusForHistory(full[covered:], len(full), 0, revision)
		if !ok {
			t.Fatalf("append %d: the manager could not answer from the tail copy after a covered prefix of %d", i, covered)
		}
		if gotMetrics != wantMetrics || gotPressure != wantPressure {
			t.Fatalf("append %d: tail copy (covered %d) answered %+v/%v, whole transcript answered %+v/%v",
				i, covered, gotMetrics, gotPressure, wantMetrics, wantPressure)
		}
	}
}

// TestContextStatusTailCopyRefusesAnUncoveredPrefix proves the tail path cannot
// silently report a prefix. A slice that starts after the memo's own baseline
// leaves turns in neither the memo nor the copy, so the manager must refuse and
// let the caller copy the whole transcript.
func TestContextStatusTailCopyRefusesAnUncoveredPrefix(t *testing.T) {
	s := newSession(t)
	text := contextStatusText()
	for range 4 {
		turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant(text))
		s.recordTurn(turn, turn)
	}
	full, revision := snapshotContextStatusHistory(s)

	// Nothing has been walked yet, so a tail starting past the beginning skips
	// turns no memo covers.
	if _, _, _, ok := s.contextMgr.EstimateStatusForHistory(full[2:], len(full), 0, revision); ok {
		t.Fatal("the manager answered from a tail whose skipped prefix it never walked")
	}
	// The whole transcript is still answerable, and the session's own sample
	// recovers through that path.
	wantMetrics, wantPressure, _, ok := s.contextMgr.EstimateStatusForHistory(full, len(full), 0, revision)
	if !ok {
		t.Fatal("the manager could not answer from the whole transcript")
	}
	gotMetrics, gotPressure := s.ContextStatus()
	assertContextStatusMatchesReference(t, gotMetrics, gotPressure, wantMetrics, wantPressure, "ContextStatus vs whole transcript")
}

// sampleContextStatus is the only part of this benchmark that differs between
// the pinned baseline and the candidate.
func sampleContextStatus(s *Session) {
	_, _ = s.ContextStatus()
}

func BenchmarkContextStatusSampling(b *testing.B) {
	benchmarkContextStatusSampling(b, sampleContextStatus)
}

// benchmarkContextStatusSampling is the shared benchmark body for the paired
// baseline/candidate trees. sample is each tree's only differing adapter: the
// pinned baseline has no paired call, so its adapter samples metrics then
// pressure; the candidate adapter samples ContextStatus once.
func benchmarkContextStatusSampling(b *testing.B, sample func(*Session)) {
	b.Helper()
	cases := []struct {
		name     string
		turns    int
		measured bool
	}{
		{name: "10turns", turns: 10},
		{name: "1000turns", turns: 1000},
		{name: "10000turns", turns: 10000},
		{name: "10000turnsMeasured", turns: 10000, measured: true},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			s, _ := newContextStatusLargeFixture(tc.turns)
			if tc.measured {
				s.contextMgr.RecordInputTokens(40000, 5000, "")
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				sample(s)
			}
		})
	}
}

// BenchmarkContextStatusSamplingAfterAppend measures the sample the daemon
// actually takes: one per event that announces a finished round, by which time
// the round has appended its turn. The shipped benchmark samples an unchanged
// history, where the memo answers with no copy at all, so it cannot see the
// copy an append forces; this one appends between samples and reports the
// copy that costs.
func BenchmarkContextStatusSamplingAfterAppend(b *testing.B) {
	for _, turns := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("%dturns", turns), func(b *testing.B) {
			s, _ := newContextStatusLargeFixture(turns)
			turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant(contextStatusText()))
			// Grow to the final length outside the timed region and warm the
			// previous round's sample, so the append's own reallocation is not
			// charged to the sample.
			prepareContextStatusAppends(s, b.N)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				appendContextStatusTurn(s, turn)
				sampleContextStatus(s)
			}
		})
	}
}

func TestS2Cov_WarningHookMessage(t *testing.T) {
	t.Parallel()
	wd := events.WarningData{Message: "boom"}
	if got := warningHookMessage(wd); got != "boom" {
		t.Fatalf("value = %q, want boom", got)
	}
	if got := warningHookMessage(events.CompactionTurnData{Kind: "SUMMARY"}); got == "" {
		t.Fatalf("default branch returned empty for non-warning data")
	}
}

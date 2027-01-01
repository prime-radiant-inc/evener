package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestSessionAwaitingStringIsWireAwaiting(t *testing.T) {
	t.Parallel()
	// The string is load-bearing: SessionProcessing is "active", and every
	// status switch on the wire journey defaults unknown strings to idle.
	if got := string(SessionAwaiting); got != "awaiting" {
		t.Fatalf("SessionAwaiting = %q, want %q", got, "awaiting")
	}
}

// TestMeta_CreatedAtStableAcrossCalls pins the WS2 A2 fix: Meta().CreatedAt
// must reflect the session's true creation time and stay stable across
// repeated calls (i.e. across autosaves), not get re-stamped to "now" every
// time Meta() is called. UpdatedAt, by contrast, is expected to keep tracking
// the clock.
func TestMeta_CreatedAtStableAcrossCalls(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withConfig(SessionConfig{clock: clk}))

	first := sess.Meta()

	clk.Advance(time.Hour)

	second := sess.Meta()

	if !second.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("CreatedAt changed across Meta() calls: first=%v second=%v", first.CreatedAt, second.CreatedAt)
	}
	if !second.UpdatedAt.After(first.UpdatedAt) {
		t.Fatalf("UpdatedAt did not advance: first=%v second=%v", first.UpdatedAt, second.UpdatedAt)
	}
}

// TestRestoreSeedsMetricsIntoMeta pins the WS2 A3 K2-seeding-half fix: restoring
// a session from a SessionMeta carrying persisted WorkMillis/CumulativeUsage
// must seed those totals into the live session so Meta(), read immediately
// after restore (before any autosave has a chance to run), reflects the
// persisted values rather than a freshly constructed session's zeroes.
func TestRestoreSeedsMetricsIntoMeta(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())

	meta := schema.SessionMeta{
		ID:         "01RESTOREMETRICSSEED0001",
		ProfileID:  "openai",
		Model:      "gpt-5.2",
		CreatedAt:  time.Now().UTC(),
		WorkMillis: 5000,
		CumulativeUsage: schema.CumulativeUsage{
			InputTokens:     100,
			OutputTokens:    200,
			CacheReadTokens: 50,
			TotalTokens:     300,
		},
	}

	sess, err := RestoreSessionFromMeta(c, NewOpenAIProfile("gpt-5.2"), env, meta, "")
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer sess.Close()

	got := sess.Meta()
	if got.WorkMillis != 5000 {
		t.Fatalf("Meta().WorkMillis = %d, want 5000", got.WorkMillis)
	}
	if got.CumulativeUsage != meta.CumulativeUsage {
		t.Fatalf("Meta().CumulativeUsage = %+v, want %+v", got.CumulativeUsage, meta.CumulativeUsage)
	}
}

// TestActiveTurnStartedAtMillis_MidTurnVsIdle pins the WS2 A7 accessor: an idle
// session reports 0, while a session mid-turn (SessionProcessing with a
// stamped turnStartedAt) reports that instant as a Unix timestamp in
// milliseconds — the wire contract for EvenerThread.ActiveTurnStartedAt, which
// the web reducer reads as epoch-ms. Directly sets the unexported
// state/turnStartedAt fields to simulate mid-turn without driving a real model
// call, mirroring TestWorkMillis_CloseMidTurnCounts' established idiom in
// session_workmillis_test.go.
func TestActiveTurnStartedAtMillis_MidTurnVsIdle(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withConfig(SessionConfig{clock: clk}))

	if got := sess.ActiveTurnStartedAtMillis(); got != 0 {
		t.Fatalf("idle ActiveTurnStartedAtMillis() = %d, want 0", got)
	}

	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.turnStartedAt = clk.Now()
	sess.mu.Unlock()

	if want, got := clk.Now().UnixMilli(), sess.ActiveTurnStartedAtMillis(); got != want {
		t.Fatalf("mid-turn ActiveTurnStartedAtMillis() = %d, want %d", got, want)
	}
}

// TestWorkMillisSnapshot_MatchesAccumulatedWork pins the WS2 A7 accessor:
// WorkMillisSnapshot reads the same accumulated total Meta().WorkMillis
// reports, without requiring a full Meta() call.
func TestWorkMillisSnapshot_MatchesAccumulatedWork(t *testing.T) {
	t.Parallel()
	sess := newSession(t)

	sess.mu.Lock()
	sess.workMillis = 4200
	sess.mu.Unlock()

	if got := sess.WorkMillisSnapshot(); got != 4200 {
		t.Fatalf("WorkMillisSnapshot() = %d, want 4200", got)
	}
}

// TestCumulativeUsageSnapshot_MatchesContextManagerTotal pins the WS2 A7
// accessor: CumulativeUsageSnapshot mirrors the context manager's running
// total directly (the same source Meta().CumulativeUsage derives from).
func TestCumulativeUsageSnapshot_MatchesContextManagerTotal(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	want := llm.Usage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30}
	sess.contextMgr.SetCumulativeUsage(want)

	got := sess.CumulativeUsageSnapshot()
	if got.InputTokens != want.InputTokens || got.OutputTokens != want.OutputTokens || got.TotalTokens != want.TotalTokens {
		t.Fatalf("CumulativeUsageSnapshot() = %+v, want %+v", got, want)
	}
}

// TestResumedSubagentMetaSurvivesAutosave pins that a bare `serve --resume
// <delegate-id>` keeps the whole persisted lineage pair — is_subagent AND
// parent_session_id. That restore leaves the spawn carrier empty (spawn is
// json:"-", never persisted), so a Meta() deriving either field from cfg.spawn
// alone rewrites the delegate as a parentless root on the next autosave. The
// pair has to hold together: the hub's tree hides is_subagent rows from the
// top level and nests them under their parent, so a delegate saved with the
// flag but no parent id disappears from both views.
func TestResumedSubagentMetaSurvivesAutosave(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	const parentID = "spawning-root"
	meta := schema.SessionMeta{
		ID:              "resumed-delegate",
		ProfileID:       "openai",
		Model:           "gpt-5.2",
		IsSubagent:      true,
		ParentSessionID: parentID,
		Config:          (SessionConfig{}).toSnapshot(),
	}
	// restoreCfg.spawn intentionally left zero: the bare-resume case.
	sess, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()

	if sess.cfg.spawn.parentSessionID != "" {
		t.Fatalf("test setup: spawn carrier not empty (%q) — the case under test requires it empty", sess.cfg.spawn.parentSessionID)
	}
	live := sess.Meta()
	if !live.IsSubagent {
		t.Error("Meta().IsSubagent = false right after resuming a delegate, want true")
	}
	if live.ParentSessionID != parentID {
		t.Errorf("Meta().ParentSessionID = %q right after resuming a delegate, want %q", live.ParentSessionID, parentID)
	}

	sess.maybeAutoSave()
	saved, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if !saved.IsSubagent {
		t.Error("autosave rewrote is_subagent to false for a resumed delegate")
	}
	if saved.ParentSessionID != parentID {
		t.Errorf("autosave rewrote parent_session_id to %q for a resumed delegate, want %q", saved.ParentSessionID, parentID)
	}
	if saved.DivergenceTurn != 0 {
		t.Errorf("autosave invented a divergence turn (%d) for a spawned delegate, want 0", saved.DivergenceTurn)
	}
}

// TestMeta_VisionModelSurvivesRoundTrip pins that the SessionMeta population
// path in agent/session_state.go carries cfg.VisionModel through to the wire
// form with the correct JSON tag.
func TestMeta_VisionModelSurvivesRoundTrip(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{VisionModel: "anthropic/claude-haiku-4-5"}))

	meta := sess.Meta()
	if meta.VisionModel != "anthropic/claude-haiku-4-5" {
		t.Fatalf("Meta().VisionModel = %q, want %q", meta.VisionModel, "anthropic/claude-haiku-4-5")
	}

	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	if !strings.Contains(string(data), `"vision_model":"anthropic/claude-haiku-4-5"`) {
		t.Fatalf("meta JSON missing vision_model: %s", data)
	}
}

// Queued input or a pending notification means the session still has work of
// its own, even while it rests idle.
func TestAutonomyInFlightCountsQueuedInputAndPendingNotifications(t *testing.T) {
	t.Parallel()
	if (&Session{state: SessionIdle}).autonomyInFlight() {
		t.Fatal("an idle session with nothing pending reported work in flight")
	}
	notified := &Session{state: SessionIdle}
	notified.enqueueJobNotification(delivery.JobNotification{JobID: "pending"})
	if !notified.autonomyInFlight() {
		t.Fatal("a pending notification was not reported as work in flight")
	}
	queued := &Session{state: SessionIdle}
	queued.inbox.PrependInput(queuedInput{})
	if !queued.autonomyInFlight() {
		t.Fatal("queued input was not reported as work in flight")
	}
}

func TestCumulativeUsageSnapshotCarriesCacheReads(t *testing.T) {
	t.Parallel()
	cache := 3
	got := cumulativeUsageSnapshot(llm.Usage{InputTokens: 10, OutputTokens: 4, TotalTokens: 14, CacheReadTokens: &cache})
	want := schema.CumulativeUsage{InputTokens: 10, OutputTokens: 4, CacheReadTokens: 3, TotalTokens: 14}
	if got != want {
		t.Fatalf("snapshot = %+v, want %+v", got, want)
	}
	if got := cumulativeUsageSnapshot(llm.Usage{InputTokens: 10}); got.CacheReadTokens != 0 {
		t.Fatalf("cache reads without a reported count = %d, want 0", got.CacheReadTokens)
	}
}

// A session without a context manager reports no context pressure.
func TestContextPressureIsZeroWithoutAContextManager(t *testing.T) {
	t.Parallel()
	if got := (&Session{}).contextPressure(); got != 0 {
		t.Fatalf("context pressure = %v, want 0", got)
	}
}

// Once a session is closing, no state change reopens it.
func TestSetStateIfOpenLockedLeavesAClosingSessionAlone(t *testing.T) {
	t.Parallel()
	closing := &Session{closing: true, state: SessionIdle}
	closing.setStateIfOpenLocked(SessionProcessing)
	if closing.state != SessionIdle {
		t.Fatalf("state = %q, want a closing session left idle", closing.state)
	}
	open := &Session{state: SessionIdle}
	open.setStateIfOpenLocked(SessionProcessing)
	if open.state != SessionProcessing {
		t.Fatalf("state = %q, want an open session moved to processing", open.state)
	}
}

// A turn's wall-clock is added to the session's work time once, and a clock that
// reads before the turn started adds nothing.
func TestAccumulateWorkLockedClampsNegativeDurations(t *testing.T) {
	t.Parallel()
	now := time.Unix(20, 0)
	skewed := &Session{turnStartedAt: now.Add(time.Second)}
	if got := skewed.accumulateWorkLocked(now); got != 0 || skewed.workMillis != 0 {
		t.Fatalf("skewed turn added %d ms (total %d), want 0", got, skewed.workMillis)
	}
	timed := &Session{turnStartedAt: now.Add(-1500 * time.Millisecond)}
	if got := timed.accumulateWorkLocked(now); got != 1500 || timed.workMillis != 1500 {
		t.Fatalf("timed turn added %d ms (total %d), want 1500", got, timed.workMillis)
	}
	if got := timed.accumulateWorkLocked(now); got != 0 {
		t.Fatalf("the same turn counted twice: %d ms", got)
	}
}

// A closing session aborts every guarded step with context.Canceled.
func TestClosingGuardsReportCancellation(t *testing.T) {
	t.Parallel()
	closing := &Session{closing: true}
	if err := closing.abortIfClosing(context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatalf("abortIfClosing = %v, want context.Canceled", err)
	}
	if err := closing.errIfClosing(); !errors.Is(err, context.Canceled) {
		t.Fatalf("errIfClosing = %v, want context.Canceled", err)
	}
	open := &Session{}
	if err := open.abortIfClosing(context.Background()); err != nil {
		t.Fatalf("abortIfClosing on an open session = %v", err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := open.abortIfClosing(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("abortIfClosing with a cancelled context = %v, want context.Canceled", err)
	}
	if err := open.errIfClosing(); err != nil {
		t.Fatalf("errIfClosing on an open session = %v", err)
	}
}

// A metadata save that fails during autosave surfaces as one warning event
// instead of being dropped.
func TestMaybeAutoSave_FailureEmitsWarning(t *testing.T) {
	t.Parallel()
	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	profile := NewOpenAIProfile("gpt-5")
	s := &Session{
		id:         "autosave",
		stateDir:   blocker,
		profile:    profile,
		contextMgr: contextmgr.NewManager(profile, nil, newAuxCaller(nil)),
		clock:      agenttest.NewFakeClock(),
		stream:     newEventStream(1),
	}
	s.maybeAutoSave()
	select {
	case ev := <-s.Events():
		if ev.Kind != events.EventWarning {
			t.Fatalf("event kind = %v, want warning", ev.Kind)
		}
	default:
		t.Fatal("failed autosave emitted no warning")
	}
}

// TestContextPressure_NilContextMgr covers the nil contextMgr path (line
// 200-201).
func TestContextPressure_NilContextMgr(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if got := s.contextPressure(); got != 0 {
		t.Fatalf("expected 0, got %f", got)
	}
}

// TestClosingOrClosedLocked covers the closing/closed check.
func TestClosingOrClosedLocked(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if s.closingOrClosedLocked() {
		t.Fatal("expected false for non-closing, non-closed session")
	}
	s.closing = true
	if !s.closingOrClosedLocked() {
		t.Fatal("expected true for closing session")
	}
	s.closing = false
	s.state = SessionClosed
	if !s.closingOrClosedLocked() {
		t.Fatal("expected true for closed session")
	}
}

// TestSetStateIfOpenLocked covers the setStateIfOpenLocked function (lines
// 213-218).
func TestSetStateIfOpenLocked(t *testing.T) {
	t.Parallel()
	s := &Session{state: SessionIdle}
	s.setStateIfOpenLocked(SessionProcessing)
	if s.state != SessionProcessing {
		t.Fatalf("state = %v, want SessionProcessing", s.state)
	}

	// Should be a no-op when closing.
	s.closing = true
	s.setStateIfOpenLocked(SessionIdle)
	if s.state != SessionProcessing {
		t.Fatalf("state changed while closing: %v", s.state)
	}
}

package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func seedSelfCompactHistory(sess *Session, n int) []schema.Turn {
	hist := makeSteeringSeed(n)
	sess.mu.Lock()
	sess.history = hist
	sess.mu.Unlock()
	return hist
}

// An elicited note pins once and suppresses repeat elicitation for the cycle.
func TestMaybeElicitNoteBeforeCompaction_PinsElicitedNote(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	drainSessionEvents(sess)
	// Force "compaction imminent" and a non-empty foldable prefix.
	sess.contextMgr.CheckpointThreshold = 0
	sess.contextMgr.PreserveRecentTurns = 0
	hist := seedSelfCompactHistory(sess, 3)

	var gotFoldable int
	sess.elicitNoteFn = func(_ context.Context, foldable []schema.Turn) (string, error) {
		gotFoldable = len(foldable)
		return "KEEP_THIS_VERBATIM", nil
	}
	sess.maybeElicitNoteBeforeCompaction(context.Background(), hist, 0)
	if gotFoldable != 3 {
		t.Fatalf("foldable len = %d, want 3", gotFoldable)
	}
	if got := sess.pinnedNote(); got != "KEEP_THIS_VERBATIM" {
		t.Fatalf("PinnedNote = %q, want elicited note", got)
	}

	// A second call is a no-op: the note is already pinned (per-cycle latch).
	sess.elicitNoteFn = func(_ context.Context, _ []schema.Turn) (string, error) {
		t.Fatal("elicit must not run when a note is already pinned")
		return "", nil
	}
	sess.maybeElicitNoteBeforeCompaction(context.Background(), hist, 0)
}

func TestMaybeElicitNoteBeforeCompaction_ErrorWarns(t *testing.T) {
	t.Parallel()
	warningFor := func(err error, source diagnostic.Source) string {
		t.Helper()
		sess := newSession(t)
		warnings := newChanCollector()
		go warnings.drain(sess)
		sess.contextMgr.CheckpointThreshold = 0
		sess.contextMgr.PreserveRecentTurns = 0
		hist := seedSelfCompactHistory(sess, 2)
		calls := 0
		sess.elicitNoteFn = func(_ context.Context, foldable []schema.Turn) (string, error) {
			calls++
			if len(foldable) != len(hist) {
				t.Errorf("elicited over %d turns, want %d", len(foldable), len(hist))
			}
			return "", err
		}
		sess.maybeElicitNoteBeforeCompaction(context.Background(), hist, 0)
		if note := sess.pinnedNote(); calls != 1 || note != "" {
			t.Errorf("elicitation calls = %d, pinned note = %q; want one failed attempt and no note", calls, note)
		}
		sess.Close()
		<-warnings.done
		got := warnings.warnings()
		if len(got) != 1 {
			t.Fatalf("want one %s warning, got %+v", source, got)
		}
		w := got[0]
		if w.Source != string(source) || strings.TrimSpace(w.Message) == "" ||
			strings.TrimSpace(w.Title) == "" || strings.TrimSpace(w.Hint) == "" {
			t.Fatalf("want a structured %s warning, got %+v", source, w)
		}
		return w.Message
	}
	generic := warningFor(errors.New("boom"), diagnostic.SourceEvener)
	timeout := warningFor(llm.NewRequestTimeoutError("fixture-note-provider", "fixture-note-timeout", nil), diagnostic.SourceProvider)
	if generic != timeout {
		t.Error("the bare elicitation warning changed with the error cause")
	}
}

func TestMaybeElicitNoteBeforeCompaction_FiresWhenEnabledAndHighPressure(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	// on by default (no flag needed)
	s.elicitNoteFn = func(ctx context.Context, h []schema.Turn) (string, error) { return "STUB elicited note", nil }
	seedSessionHistory(t, s, 10)
	forcePressureAbove(t, s, s.contextMgr.CheckpointThreshold)

	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	if got := s.pinnedNote(); got != "STUB elicited note" {
		t.Fatalf("expected elicited note pinned, got %q", got)
	}
}

func TestMaybeElicitNoteBeforeCompaction_NoopWhenLowPressure(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.elicitNoteFn = func(ctx context.Context, h []schema.Turn) (string, error) { return "SHOULD NOT FIRE", nil }
	seedSessionHistory(t, s, 10)

	// low pressure (below CheckpointThreshold) — no compaction imminent
	s.contextMgr.RecordInputTokens(1, len(currentHistory(t, s)), "") // ~0 pressure
	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	if s.pinnedNote() != "" {
		t.Fatal("low pressure: no compaction imminent, should not elicit")
	}
}

func TestMaybeElicitNoteBeforeCompaction_AttentionResolutionDoesNotCreateFoldableHistory(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	called := false
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
		called = true
		return "should not be elicited", nil
	}
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("must stay")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent answer")),
	}
	for i := range 6 {
		marker := delegateAttentionResolutionTurn(fmt.Sprintf("private-%d", i), attentionfold.Consumed)
		history = append(history, marker)
	}
	history = append(history, schema.NewTurn(schema.TurnUserInput, llm.User("latest")))
	s.contextMgr.RecordInputTokens(s.contextMgr.EstimateUsage(nil, 0).Window, len(history), "")
	s.maybeElicitNoteBeforeCompaction(context.Background(), history, 0)
	if called {
		t.Fatal("private resolution markers created a lossy foldable prefix")
	}
}

// TestMaybeElicitNoteBeforeCompaction_SkipsWhenNoteAlreadySet proves the
// don't-overwrite rule: with a note already set (e.g. the agent's compact-tool
// note), high pressure must NOT trigger elicitation — the agent's note wins, and
// the side LLM call is skipped (the per-compaction latch).
func TestMaybeElicitNoteBeforeCompaction_SkipsWhenNoteAlreadySet(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	called := false
	s.elicitNoteFn = func(ctx context.Context, h []schema.Turn) (string, error) {
		called = true
		return "ELICITED — SHOULD NOT REPLACE", nil
	}
	s.setPinnedNote("AGENT'S OWN NOTE")
	seedSessionHistory(t, s, 10)
	forcePressureAbove(t, s, s.contextMgr.CheckpointThreshold)

	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	if called {
		t.Fatal("elicitor must not be called when a note is already set")
	}
	if got := s.pinnedNote(); got != "AGENT'S OWN NOTE" {
		t.Fatalf("agent note must be preserved, got %q", got)
	}
}

// TestMaybeNudgeSelfCompact_NudgesOnceThenLatches covers the WarnThreshold
// nudge and its per-compaction latch.
func TestMaybeNudgeSelfCompact_NudgesOnceThenLatches(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	drainSessionEvents(sess)
	sess.contextMgr.WarnThreshold = 0
	seedSelfCompactHistory(sess, 2)

	if !sess.maybeNudgeSelfCompact(0) {
		t.Fatal("first nudge did not fire")
	}
	if sess.maybeNudgeSelfCompact(0) {
		t.Fatal("second nudge fired despite latch")
	}
	steered := sess.drainSteering()
	if len(steered) != 1 || !strings.Contains(steered[0].Text, "compact_context") {
		t.Fatalf("steered = %+v, want a single self-compact nudge naming compact_context", steered)
	}
}

func TestNudge_FiresOnceUntilCompaction(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	forcePressureAbove(t, s, s.contextMgr.WarnThreshold)

	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge should fire when pressure crosses WarnThreshold and latch is clear")
	}
	// The nudge must reach the model: it is queued as steering, which the round
	// loop drains into history before the next model call.
	if got := s.SteeringQueueSnapshot(); len(got) != 1 || !strings.Contains(got[0].Text, "compact_context") {
		t.Fatalf("nudge did not queue a steering message naming the compact_context tool: %+v", got)
	}
	if s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge must not re-fire until after a compaction")
	}

	// A compaction resets the latch.
	if err := s.requestForceCompact(""); err != nil {
		t.Fatal(err)
	}
	s.applyPendingForceCompact(context.Background())
	forcePressureAbove(t, s, s.contextMgr.WarnThreshold)
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge should fire again after a compaction reset the latch")
	}
}

// TestNudge_ResetsOnSessionCompact verifies Session.Compact (the idle/explicit
// path, distinct from applyPendingForceCompact) also clears the latch so the
// nudge can fire again afterward.
func TestNudge_ResetsOnSessionCompact(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	forcePressureAbove(t, s, s.contextMgr.WarnThreshold)
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge should fire on first crossing")
	}
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	forcePressureAbove(t, s, s.contextMgr.WarnThreshold)
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge should fire again after Session.Compact reset the latch")
	}
}

// TestNudge_ResetsOnAutomaticCompaction verifies that the nudge latch resets via
// the shared compactionEmitFunc path — the same emit site used by ALL compaction
// paths (auto ManageContext, content-filter recovery, and both force paths).
// Driving the shared emit site directly is the correct test: it proves the reset
// is wired to the mechanism that every path flows through, not just the force paths.
func TestNudge_ResetsOnAutomaticCompaction(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	// Arm the latch as if a nudge already fired.
	s.mu.Lock()
	s.nudgedSinceCompact = true
	s.mu.Unlock()

	// Invoke compactionEmitFunc and fire EventContextCompaction through it.
	// This is the shared emit site that all compaction paths (auto, content-filter,
	// and force) route through; the latch reset must live here.
	hist := makeSteeringSeed(2)
	_, emitFn, flush, _ := s.compactionEmitFunc(context.Background(), &hist)
	emitFn(events.EventContextCompaction, events.ContextCompactionData{Layer: "test"})
	flush()

	s.mu.Lock()
	stuck := s.nudgedSinceCompact
	s.mu.Unlock()
	if stuck {
		t.Fatal("nudge latch must reset when EventContextCompaction flows through compactionEmitFunc (auto-compaction path)")
	}
}

// TestNudge_SilentBelowThreshold verifies no nudge fires when pressure is below
// WarnThreshold and the latch stays clear.
func TestNudge_SilentBelowThreshold(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge must not fire below WarnThreshold")
	}
	s.mu.Lock()
	latched := s.nudgedSinceCompact
	s.mu.Unlock()
	if latched {
		t.Fatal("latch must stay clear when pressure is below threshold")
	}
}

// TestSelfCompactWithoutContextManagerDoesNothing covers the guard for a
// session that has no context manager: nothing is elicited or nudged.
func TestSelfCompactWithoutContextManagerDoesNothing(t *testing.T) {
	t.Parallel()
	sess := &Session{}
	sess.maybeElicitNoteBeforeCompaction(context.Background(), nil, 0)
	if got := sess.pinnedNote(); got != "" {
		t.Fatalf("PinnedNote = %q, want empty", got)
	}
	if sess.maybeNudgeSelfCompact(0) {
		t.Fatal("nudged a session with no context manager")
	}
}

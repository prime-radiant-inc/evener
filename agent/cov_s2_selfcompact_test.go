package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func s2cov_seedHistory(sess *Session, n int) []schema.Turn {
	hist := make([]schema.Turn, 0, n)
	for range n {
		hist = append(hist, schema.NewTurn(schema.TurnUserInput, llm.User("turn")))
	}
	sess.mu.Lock()
	sess.history = hist
	sess.mu.Unlock()
	return hist
}

// TestS2Cov_MaybeElicitNoteBeforeCompaction_PinsElicitedNote drives the forced-
// note elicitation happy path, the already-pinned skip, and the elicit-error
// warning branch.
func TestS2Cov_MaybeElicitNoteBeforeCompaction_PinsElicitedNote(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	go func() {
		for range sess.Events() {
		}
	}()
	// Force "compaction imminent" and a non-empty foldable prefix.
	sess.contextMgr.CheckpointThreshold = 0
	sess.contextMgr.PreserveRecentTurns = 0
	hist := s2cov_seedHistory(sess, 3)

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

func TestS2Cov_MaybeElicitNoteBeforeCompaction_ErrorWarns(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	mu := newChanCollector()
	go mu.drain(sess)

	sess.contextMgr.CheckpointThreshold = 0
	sess.contextMgr.PreserveRecentTurns = 0
	hist := s2cov_seedHistory(sess, 2)
	sess.elicitNoteFn = func(_ context.Context, _ []schema.Turn) (string, error) {
		return "", errors.New("boom")
	}
	sess.maybeElicitNoteBeforeCompaction(context.Background(), hist, 0)
	if got := sess.pinnedNote(); got != "" {
		t.Fatalf("PinnedNote = %q, want empty after elicit error", got)
	}
	sess.Close()
	<-mu.done // wait for the drain goroutine to consume every event before asserting
	if !mu.contains("note elicitation failed") {
		t.Fatalf("no elicitation-failed warning; warnings = %v", mu.messages())
	}
}

// TestS2Cov_MaybeNudgeSelfCompact_NudgesOnceThenLatches covers the WarnThreshold
// nudge and its per-compaction latch.
func TestS2Cov_MaybeNudgeSelfCompact_NudgesOnceThenLatches(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	go func() {
		for range sess.Events() {
		}
	}()
	sess.contextMgr.WarnThreshold = 0
	s2cov_seedHistory(sess, 2)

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

// TestS2Cov_SelfCompactWithoutContextManagerDoesNothing covers the guard for a
// session that has no context manager: nothing is elicited or nudged.
func TestS2Cov_SelfCompactWithoutContextManagerDoesNothing(t *testing.T) {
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

// chanCollector accumulates warning messages from a session's event stream.
// done closes when drain has consumed every event (after the session's Events
// channel closes on Close), so a test can wait for all warnings to be recorded
// before asserting rather than racing the drain goroutine.
type chanCollector struct {
	mu       sync.Mutex
	msgs     []string
	warnData []events.WarningData
	done     chan struct{}
}

// newChanCollector returns a collector whose done channel is ready, so a test
// can Close the session and then wait on done for drain to finish before it
// asserts on the accumulated warnings.
func newChanCollector() *chanCollector {
	return &chanCollector{done: make(chan struct{})}
}

func (c *chanCollector) drain(sess *Session) {
	for ev := range sess.Events() {
		if ev.Kind == events.EventWarning {
			if w, ok := ev.Data.(events.WarningData); ok {
				c.mu.Lock()
				c.msgs = append(c.msgs, w.Message)
				c.warnData = append(c.warnData, w)
				c.mu.Unlock()
			}
		}
	}
	close(c.done)
}

func (c *chanCollector) contains(sub string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.msgs {
		if strings.Contains(m, sub) {
			return true
		}
	}
	return false
}

func (c *chanCollector) messages() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.msgs...)
}

// warnings returns the full WarningData payloads seen so far, for assertions
// that need a warning's title or hint rather than its message text.
func (c *chanCollector) warnings() []events.WarningData {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]events.WarningData(nil), c.warnData...)
}

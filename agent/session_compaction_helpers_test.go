package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// makeSteeringSeed builds ordinary user turns with no steering metadata.
func makeSteeringSeed(n int) []schema.Turn {
	turns := make([]schema.Turn, n)
	for i := range turns {
		turns[i] = schema.NewTurn(schema.TurnUserInput, llm.User("turn"))
	}
	return turns
}

// countSteering counts TurnSteering turns whose text contains substr.
func countSteering(history []schema.Turn, substr string) int {
	n := 0
	for _, t := range history {
		if t.Kind == schema.TurnSteering && strings.Contains(t.Message.Text(), substr) {
			n++
		}
	}
	return n
}

// These fixtures have no other source of steering. An extra untagged turn
// would deliver a second message even if the typed handoff count were right.
func requireNoteHandoffs(t *testing.T, turns []schema.Turn, note string, want int) {
	t.Helper()
	count := 0
	for _, turn := range turns {
		text := turn.Message.Text()
		if turn.Kind != schema.TurnSteering && turn.SteeringKind != events.SteeringKindNoteHandoff && !strings.Contains(text, note) {
			continue
		}
		if turn.Kind != schema.TurnSteering || turn.SteeringKind != events.SteeringKindNoteHandoff {
			t.Fatalf("unexpected handoff: turn=%q steering=%q text=%q", turn.Kind, turn.SteeringKind, text)
		}
		frame, payload, ok := strings.Cut(text, "\n")
		if !ok || strings.TrimSpace(frame) == "" || strings.Contains(frame, note) || payload != note {
			t.Fatalf("want a frame followed by the exact note %q, got %q", note, text)
		}
		count++
	}
	if count != want {
		t.Fatalf("note handoffs = %d, want %d", count, want)
	}
}

// seedSessionHistory appends n ordinary TurnUserInput turns to s.history under
// s.mu. This gives the compaction layers enough history to exercise the
// checkpoint path (checkpoint preserves only the recent PreserveRecentTurns).
func seedSessionHistory(t *testing.T, s *Session, n int) {
	t.Helper()
	s.mu.Lock()
	s.history = append(s.history, makeSteeringSeed(n)...)
	s.mu.Unlock()
}

// seedNumberedSessionHistory appends n distinctly-numbered TurnUserInput turns
// (text "turn 0".."turn N-1") to s.history under s.mu. Unlike
// seedSessionHistory's identical placeholder turns, the unique text lets a
// test locate one specific pre-fold turn's actual post-fold position by
// content — ground truth — instead of trusting a hand-derived index formula
// for it (issue #634's baseline math has a checkpoint/summarize interaction
// subtle enough that a formula is easy to get wrong).
func seedNumberedSessionHistory(t *testing.T, s *Session, n int) {
	t.Helper()
	s.mu.Lock()
	for i := range n {
		s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("turn %d", i))))
	}
	s.mu.Unlock()
}

// indexOfTurnText returns the index of the first turn whose message text
// equals want, or -1 if none matches.
func indexOfTurnText(history []schema.Turn, want string) int {
	for i, t := range history {
		if t.Message.Text() == want {
			return i
		}
	}
	return -1
}

// currentHistory returns a snapshot of s.history under s.mu.
func currentHistory(t *testing.T, s *Session) []schema.Turn {
	t.Helper()
	s.mu.Lock()
	turns := append([]schema.Turn{}, s.history...)
	s.mu.Unlock()
	// A turn past the preserve tail carries a stub between turns, so a fold's
	// assertions read the history hydrated.
	return s.hydration.HydrateTurnsBestEffort(s.TranscriptPath(), s.stateDir, turns)
}

// forcePressureAbove drives the context manager's reported pressure to at least
// frac by recording a large exact input-token count for the current history
// length. The compaction layers reset lastInputTokens to 0, so this must be
// re-applied after each compaction to re-arm pressure.
func forcePressureAbove(t *testing.T, s *Session, frac float64) {
	t.Helper()
	cw := s.contextMgr.EstimateUsage(nil, 0).Window
	if cw <= 0 {
		t.Fatalf("context window size is %d; cannot force pressure", cw)
	}
	s.mu.Lock()
	histLen := len(s.history)
	s.mu.Unlock()
	tokens := int(frac*float64(cw)) + 1
	s.contextMgr.RecordInputTokens(tokens, histLen, "")
	if got := s.contextMgr.Pressure(currentHistory(t, s), 0); got < frac {
		t.Fatalf("forcePressureAbove: pressure %.3f < target %.3f", got, frac)
	}
}

// muteNoteElicitation replaces the note elicitor with a no-op so tests that script
// exact model steps are not perturbed by the default-on elicitation call.
func muteNoteElicitation(s *Session) {
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "", nil }
}

// turnTexts returns each turn's message text, in order, for an equality check
// between a resumed history and the live session's history.
func turnTexts(turns []schema.Turn) []string {
	out := make([]string, 0, len(turns))
	for _, t := range turns {
		out = append(out, t.Message.Text())
	}
	return out
}

// forceRealRoundSummaryFold arms a real model request to run its ManageContext
// summarize layer and park on the cheap-model call, so a test can record a
// turn while the fold is in flight. The deterministic checkpoint layer is
// disabled, and no pre-fold turns are kept, so the fold's own marker + replay
// copies are the whole shape the transcript is expected to have. pressureAt
// must clear summarizeThreshold but stay under the model's max_input budget:
// a fold that fails to compact leaves the history (and its token estimate) at
// the forced pressure, and the request must still dispatch.
func forceRealRoundSummaryFold(t *testing.T, s *Session, summarizeThreshold, pressureAt float64) {
	t.Helper()
	muteNoteElicitation(s)
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual fold
	s.contextMgr.CheckpointThreshold = 2.0
	s.contextMgr.SummarizeThreshold = summarizeThreshold
	forcePressureAbove(t, s, pressureAt)
	s.contextMgr.PreserveRecentTurns = 0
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

func retainedNoteCount(turns []schema.Turn) int {
	n := 0
	for _, turn := range turns {
		if turn.SteeringKind == events.SteeringKindNoteHandoff {
			n++
		}
	}
	return n
}

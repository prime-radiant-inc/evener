package agent

// Tests pinning round preparation: the configuration an in-flight round keeps
// from dispatch, and what the fold phase of prepareModelRequestWithError
// leaves for the history phase — the in-flight boundary and its fold
// adjustments.

import (
	"context"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// barrierFallbackAdapter is a scripted provider at the LLM boundary for the
// CORE-02 regression: the primary model call blocks until released and then
// returns a permanent (403) error, while every other model answers normally.
// Stream is unsupported so callModel takes the Complete path.
type barrierFallbackAdapter struct {
	name string

	entered chan struct{}
	release chan struct{}
	once    sync.Once

	mu     sync.Mutex
	models []string
}

func (a *barrierFallbackAdapter) Name() string { return a.name }

func (a *barrierFallbackAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *barrierFallbackAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	a.models = append(a.models, req.Model)
	a.mu.Unlock()
	if req.Model == "primary" {
		a.once.Do(func() { close(a.entered) })
		select {
		case <-a.release:
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		}
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 403, "no access", nil, nil)
	}
	return llm.Response{Provider: a.name, Model: req.Model, Message: llm.Assistant("fallback answered")}, nil
}

func (a *barrierFallbackAdapter) Models() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.models...)
}

// TestSession_FallbackUsesDispatchSnapshot pins CORE-02: a round that is
// already in flight must keep using the fallback configuration it was
// dispatched with, even when a concurrent SetModel revalidates and rewrites
// s.cfg.ModelFallbacks while the primary call is outstanding. Reading the live
// slice inside the fallback chain let that write both race the read and empty
// the in-flight round's chain: a cross-surface switch drops the same-surface
// fallback entry, and this round then loses its fallback entirely.
func TestSession_FallbackUsesDispatchSnapshot(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	adapter := &barrierFallbackAdapter{
		name:    "openai",
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	c.Register(adapter)
	c.Register(&fakeAdapter{name: "anthropic"})

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, NewOpenAIProfile("primary"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
		ResolveProfile: testResolver,
		// A cross-instance, same-surface entry: valid against the openai
		// profile now, dropped once the session switches to anthropic.
		ModelFallbacks: []string{"openai/gpt-fallback"},
		testOnly:       testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	drainSessionEvents(sess)

	ctx := tripwireCtx(t)

	req := llm.Request{Provider: "openai", Model: "primary", Messages: []llm.Message{llm.User("hi")}}
	type outcome struct {
		resp sessionModelResponse
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		resp, _, _, _, callErr := sess.callModelWithFallback(ctx, directPreparedModelCall(sess, NewOpenAIProfile("primary"), req, nil, ""))
		done <- outcome{resp: resp, err: callErr}
	}()

	// Wait until the primary call is genuinely in flight before switching.
	select {
	case <-adapter.entered:
	case <-ctx.Done():
		t.Fatal("primary model call never started")
	}

	// Cross-surface switch: revalidates and drops the now-invalid fallback
	// entry from s.cfg.ModelFallbacks. The in-flight round must not see that.
	if err := sess.SetModel("", "anthropic/claude-opus-4-6"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if len(sess.cfg.ModelFallbacks) != 0 {
		t.Fatalf("cfg.ModelFallbacks after cross-surface switch = %v, want empty", sess.cfg.ModelFallbacks)
	}

	close(adapter.release)

	res := <-done
	if res.err != nil {
		t.Fatalf("in-flight round error = %v, want the dispatch-time fallback to answer", res.err)
	}
	if got := res.resp.Response.Text(); !strings.Contains(got, "fallback answered") {
		t.Fatalf("round text = %q, want the fallback's answer", got)
	}
	if got := adapter.Models(); len(got) != 2 || got[0] != "primary" || got[1] != "gpt-fallback" {
		t.Fatalf("attempted models = %v, want [primary gpt-fallback]", got)
	}
}

func prepareRound(t *testing.T, s *Session, round int) {
	t.Helper()
	var rt events.RoundTimings
	if _, err := s.prepareModelRequestWithError(context.Background(), round, &rt); err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
}

func baselineAndHistoryLen(s *Session) (baseline, historyLen int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.turnBoundaries.InFlight, len(s.history)
}

// With no context strategy there is no fold phase, so round zero must
// establish the in-flight boundary at the end of the live history itself.
func TestPrepareModelRequest_RoundZeroWithoutStrategyBoundsInFlightAtHistoryEnd(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.strategy = nil
	seedNumberedSessionHistory(t, s, 5)

	prepareRound(t, s, 0)

	if baseline, n := baselineAndHistoryLen(s); baseline != n {
		t.Fatalf("replay.Boundaries.InFlight = %d, want the live history length %d", baseline, n)
	}
}

// A later round that wins a fold translates the existing boundary past the
// removed turns instead of resetting it: a boundary at the old history end
// lands at the folded history's end.
func TestPrepareModelRequest_LaterRoundFoldShiftsBoundaryWithRemovedTurns(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	seedNumberedSessionHistory(t, s, 12)
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "", nil }
	forcePressureAbove(t, s, 0.92)
	s.mu.Lock()
	before := len(s.history)
	s.turnBoundaries.InFlight = before
	s.mu.Unlock()

	prepareRound(t, s, 1)

	baseline, n := baselineAndHistoryLen(s)
	if n >= before {
		t.Fatalf("test setup: fold removed nothing (%d -> %d turns)", before, n)
	}
	if baseline != n {
		t.Fatalf("replay.Boundaries.InFlight = %d, want %d: the boundary must follow the removed turns", baseline, n)
	}
}

// TestTurnBoundaries_FoldAdjustments pins the paired boundary arithmetic
// through shrink, grow, and the filtered-fold rebase (#7719). The per-boundary
// injected corrections and divergent starting positions matter after a
// quota-wait model switch moves inFlight while image stays at the opening turn.
func TestTurnBoundaries_FoldAdjustments(t *testing.T) {
	t.Parallel()
	t.Run("shrink applies each boundary's own injected count", func(t *testing.T) {
		t.Parallel()
		b := replay.Boundaries{InFlight: 5, Image: 3}
		// A marker removed between the image boundary (3) and the replay
		// boundary (5) shifts only the replay boundary.
		b.Shrink(10, 10, replay.Boundaries{InFlight: 1})
		if b.InFlight != 4 || b.Image != 3 {
			t.Fatalf("boundaries = (in-flight %d, image %d), want (4, 3)", b.InFlight, b.Image)
		}
	})

	t.Run("grow counts restored rows before each boundary", func(t *testing.T) {
		t.Parallel()
		b := replay.Boundaries{InFlight: 5, Image: 3}
		b.Grow([]int{1, 4}, false)
		if b.InFlight != 7 || b.Image != 4 {
			t.Fatalf("boundaries = (in-flight %d, image %d), want (7, 4)", b.InFlight, b.Image)
		}
	})

	t.Run("rebase shifts drops, applies per-boundary correction and grows restored rows", func(t *testing.T) {
		t.Parallel()
		b := replay.Boundaries{InFlight: 7, Image: 4}
		b.RebaseAfterFilteredFold([]int{1, 3, 5}, 10, 10, replay.Boundaries{InFlight: 1}, []int{0})
		// Drops shift in-flight 7→4 and image 4→2; the in-flight-only injected
		// correction shrinks in-flight 4→3; restored row at 0 grows both to 4, 3.
		if b.InFlight != 4 || b.Image != 3 {
			t.Fatalf("boundaries = (in-flight %d, image %d), want (4, 3)", b.InFlight, b.Image)
		}
	})
}

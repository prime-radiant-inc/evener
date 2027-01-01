package agent

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/llm"
)

// This file drives the attempt boundary directly: consumeModelStream's
// phase/stats classification via the newSessionStreamAccumulator seam and a
// llm.NewChanStream-fed fake stream — the same seam job_supervision_test.go
// uses — and emitModelRetry's retry-chip attempt accounting. Every
// classification scenario here pre-loads its events and closes the stream
// before calling consumeModelStream, so no goroutine/synchronization is
// needed.

func TestConsumeModelStream_Observation_ReasoningThenError(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	req := llm.Request{Provider: "openai", Model: "gpt-5.2"}
	st := llm.NewChanStream(nil)
	st.Send(llm.StreamEvent{Type: llm.StreamEventReasoningDelta, ReasoningDelta: "thinking hard"})
	wantErr := errors.New("boom")
	st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: wantErr})
	st.CloseSend()

	_, obs, err := sess.consumeModelStream(context.Background(), req, st)

	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if obs.Phase != llm.PhaseConsume {
		t.Fatalf("Phase = %v, want PhaseConsume", obs.Phase)
	}
	if obs.SalvagedBytes != 0 {
		t.Fatalf("SalvagedBytes = %d, want 0 (reasoning is never salvaged)", obs.SalvagedBytes)
	}
	if obs.Partial == nil {
		t.Fatalf("Partial = nil, want a snapshot (reasoning is a content event)")
	}
	if got := obs.Partial.Text(); got != "" {
		t.Fatalf("Partial.Text() = %q, want empty", got)
	}
}

func TestConsumeModelStream_Observation_TextThenError(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	req := llm.Request{Provider: "openai", Model: "gpt-5.2"}
	st := llm.NewChanStream(nil)
	const text = "hello world"
	st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
	st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: text})
	wantErr := errors.New("boom")
	st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: wantErr})
	st.CloseSend()

	_, obs, err := sess.consumeModelStream(context.Background(), req, st)

	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if obs.Phase != llm.PhaseConsume {
		t.Fatalf("Phase = %v, want PhaseConsume", obs.Phase)
	}
	if obs.SalvagedBytes != len(text) {
		t.Fatalf("SalvagedBytes = %d, want %d", obs.SalvagedBytes, len(text))
	}
	if obs.Partial == nil || obs.Partial.Text() != text {
		t.Fatalf("Partial = %+v, want text %q", obs.Partial, text)
	}
}

// TestConsumeModelStream_Observation_ToolArgsThenError pins the other half of
// "text + tool-arg bytes" salvage (spec: reasoning is never salvaged, but
// tool-call argument deltas are, exactly like text).
func TestConsumeModelStream_Observation_ToolArgsThenError(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	req := llm.Request{Provider: "openai", Model: "gpt-5.2"}
	st := llm.NewChanStream(nil)
	const args = `{"path":"/tmp/x"}`
	st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: "call_1", Name: "read_file"}})
	st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallDelta, ToolCall: &llm.ToolCallData{ID: "call_1", Arguments: []byte(args)}})
	wantErr := errors.New("boom")
	st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: wantErr})
	st.CloseSend()

	_, obs, err := sess.consumeModelStream(context.Background(), req, st)

	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if obs.Phase != llm.PhaseConsume {
		t.Fatalf("Phase = %v, want PhaseConsume", obs.Phase)
	}
	if obs.SalvagedBytes != len(args) {
		t.Fatalf("SalvagedBytes = %d, want %d", obs.SalvagedBytes, len(args))
	}
	if obs.Partial == nil {
		t.Fatalf("Partial = nil, want a snapshot")
	}
	calls := obs.Partial.ToolCalls()
	if len(calls) != 1 || string(calls[0].Arguments) != args {
		t.Fatalf("ToolCalls = %+v, want args %q", calls, args)
	}
}

// TestConsumeModelStream_Observation_ToolCallEndOnlyThenError pins the
// google adapter's emission shape:
// a complete functionCall arrives on ToolCallEnd with no preceding
// ToolCallDelta at all. Those bytes must count as a content event, not just
// as salvage — otherwise a dropped connection right after a full tool call
// classifies as PhaseFastReject/PhaseSilentStall (zero content seen) while
// still reporting nonzero SalvagedBytes, which is self-contradictory and
// makes the early-stop streak transparent to exactly the failure shape this
// component exists to catch.
func TestConsumeModelStream_Observation_ToolCallEndOnlyThenError(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	req := llm.Request{Provider: "google", Model: "gemini-3-pro"}
	st := llm.NewChanStream(nil)
	const args = `{"path":"/tmp/x"}`
	st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: "call_1", Name: "read_file"}})
	st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &llm.ToolCallData{ID: "call_1", Arguments: []byte(args)}})
	wantErr := errors.New("boom")
	st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: wantErr})
	st.CloseSend()

	_, obs, err := sess.consumeModelStream(context.Background(), req, st)

	if !errors.Is(err, wantErr) {
		t.Fatalf("err = %v, want %v", err, wantErr)
	}
	if obs.SalvagedBytes != len(args) {
		t.Fatalf("SalvagedBytes = %d, want %d", obs.SalvagedBytes, len(args))
	}
	if obs.Phase != llm.PhaseConsume {
		t.Fatalf("Phase = %v, want PhaseConsume (SalvagedBytes=%d implies a content event was seen)", obs.Phase, obs.SalvagedBytes)
	}
}

// TestConsumeModelStream_Observation_ZeroContentPhases covers the two
// zero-content arms of the three-way error classification: a stall signal
// (ErrSSEReadTimeout) resolves as PhaseSilentStall, and any other zero-content
// failure resolves fast as PhaseFastReject. Table-driven so every case gets
// the full Phase/SalvagedBytes/Partial assertion set — a scenario can't be
// added here without also covering all three.
func TestConsumeModelStream_Observation_ZeroContentPhases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		err            error
		wantPhase      llm.AttemptPhase
		wantBytes      int
		wantPartialNil bool
	}{
		{
			name:           "SilentStall",
			err:            fmt.Errorf("read: %w", llm.ErrSSEReadTimeout),
			wantPhase:      llm.PhaseSilentStall,
			wantBytes:      0,
			wantPartialNil: true,
		},
		{
			name:           "ResponseIdleSilentStall",
			err:            fmt.Errorf("read: %w", llm.ErrResponseIdleTimeout),
			wantPhase:      llm.PhaseSilentStall,
			wantBytes:      0,
			wantPartialNil: true,
		},
		{
			name:           "FastReject",
			err:            errors.New("400 bad request"),
			wantPhase:      llm.PhaseFastReject,
			wantBytes:      0,
			wantPartialNil: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := newSession(t)
			req := llm.Request{Provider: "openai", Model: "gpt-5.2"}
			st := llm.NewChanStream(nil)
			st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: tc.err})
			st.CloseSend()

			_, obs, err := sess.consumeModelStream(context.Background(), req, st)

			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if obs.Phase != tc.wantPhase {
				t.Fatalf("Phase = %v, want %v", obs.Phase, tc.wantPhase)
			}
			if obs.SalvagedBytes != tc.wantBytes {
				t.Fatalf("SalvagedBytes = %d, want %d", obs.SalvagedBytes, tc.wantBytes)
			}
			if (obs.Partial == nil) != tc.wantPartialNil {
				t.Fatalf("Partial = %+v, want nil=%v", obs.Partial, tc.wantPartialNil)
			}
		})
	}
}

// TestConsumeModelStream_Observation_ContentWindowExcludesPrefixGap pins
// ContentWindow to the span between content events, not wall-clock attempt
// duration — an implementation that instead reports time.Since(attemptStart)
// would pass every other test in this file (each has zero or one content
// event, where the two spans coincide) but fails here: the deltas are
// separated by a real gap, preceded by a real, larger padding gap during
// which nothing is sent. A wall-clock implementation reports pad+gap
// (>= padDelay); the correct one reports only gap (< padDelay).
//
// The content-event window itself is measured with the injected
// contentWindowClock, so the correct implementation's value is the scripted
// gap rather than real elapsed time. Measuring that window with the wall
// clock is what made this test flaky: on a loaded -race runner the consumer
// could be scheduled late enough that two real sends 40ms apart read as a
// 500ms+ window (issue #2924). The real pad sleep stays because it is what
// catches a wall-clock implementation, whose reported span still includes it.
// The sends still run concurrently with consumeModelStream so that window is
// observed in-band, not queued ahead of it in the buffered channel.
func TestConsumeModelStream_Observation_ContentWindowExcludesPrefixGap(t *testing.T) {
	t.Parallel()

	const padDelay = 200 * time.Millisecond // before the first content event
	const gapDelay = 40 * time.Millisecond  // between the two content events

	// noteContent reads the clock once per content event (text/reasoning delta
	// or tool-arg bytes) on the consumer goroutine, so a call-order script hands
	// the first delta `base` and the second `base+gapDelay` deterministically.
	base := time.Unix(0, 0)
	steps := []time.Time{base, base.Add(gapDelay)}
	calls := 0
	contentClock := func() time.Time {
		now := steps[calls]
		if calls < len(steps)-1 {
			calls++
		}
		return now
	}

	sess := newSession(t)
	sess.cfg.testOnly.contentWindowClock = contentClock
	req := llm.Request{Provider: "openai", Model: "gpt-5.2"}
	st := llm.NewChanStream(nil)

	type outcome struct {
		obs model.AttemptObservation
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		_, obs, err := sess.consumeModelStream(context.Background(), req, st)
		done <- outcome{obs, err}
	}()

	time.Sleep(padDelay)
	st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
	st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: "a"})
	time.Sleep(gapDelay)
	st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: "b"})
	wantErr := errors.New("boom")
	st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: wantErr})
	st.CloseSend()

	var got outcome
	select {
	case got = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("consumeModelStream did not finish")
	}

	if !errors.Is(got.err, wantErr) {
		t.Fatalf("err = %v, want %v", got.err, wantErr)
	}
	if got.obs.ContentWindow <= 0 {
		t.Fatalf("ContentWindow = %v, want > 0", got.obs.ContentWindow)
	}
	if got.obs.ContentWindow >= padDelay {
		t.Fatalf("ContentWindow = %v, want < padDelay (%v): a wall-clock-since-attempt-start "+
			"implementation would include the pre-first-content padding and fail this bound",
			got.obs.ContentWindow, padDelay)
	}
}

// nilResponseAccumulator is a stream accumulator that never assembles a
// response, so a stream that finishes leaves nothing to return.
type nilResponseAccumulator struct{}

func (*nilResponseAccumulator) Process(llm.StreamEvent)        {}
func (*nilResponseAccumulator) Response() *llm.Response        { return nil }
func (*nilResponseAccumulator) PartialResponse() *llm.Response { return nil }

// Not parallel: this test swaps the package-level newSessionStreamAccumulator,
// which every concurrent consumeModelStream reads.
//
// A closed session refuses steering. A stream that ends empty under a cancelled
// context reports the cancellation, and a stream that finishes without an
// assembled response is an error rather than an empty success.
func TestConsumeModelStream_ClosedSessionCancelledStreamAndMissingResponse(t *testing.T) {
	closed := &Session{state: SessionClosed}
	if closed.trySteerWithProvenanceAndNotify("steer", nil, "") {
		t.Fatal("closed session accepted steering")
	}

	open := &Session{}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	truncated := llm.NewChanStream(nil)
	truncated.CloseSend()
	if _, _, err := open.consumeModelStream(cancelled, llm.Request{}, truncated); !errors.Is(err, context.Canceled) {
		t.Fatalf("truncated cancelled stream error = %v, want context.Canceled", err)
	}

	previous := newSessionStreamAccumulator
	newSessionStreamAccumulator = func() sessionStreamAccumulator { return &nilResponseAccumulator{} }
	t.Cleanup(func() { newSessionStreamAccumulator = previous })
	finished := llm.NewChanStream(nil)
	finished.Send(llm.StreamEvent{Type: llm.StreamEventFinish})
	finished.CloseSend()
	if _, _, err := open.consumeModelStream(context.Background(), llm.Request{}, finished); err == nil {
		t.Fatal("a stream that finished without a response succeeded")
	}
}

// newRetryEmitTestSession builds a session with no registered adapter — these
// tests call emitModelRetry directly and never reach the network, so nothing
// here needs a working client.
func newRetryEmitTestSession(t *testing.T) *Session {
	t.Helper()
	dir := t.TempDir()
	sess, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

// nextModelRetryEvent reads until the next EventModelRetry, skipping the
// SessionStart envelope NewSession emits on every fresh session.
func nextModelRetryEvent(t *testing.T, sess *Session) events.ModelRetryData {
	t.Helper()
	for {
		select {
		case ev := <-sess.Events():
			if ev.Kind != events.EventModelRetry {
				continue
			}
			data, ok := ev.Data.(events.ModelRetryData)
			if !ok {
				t.Fatalf("event data = %T, want events.ModelRetryData", ev.Data)
			}
			return data
		case <-time.After(30 * time.Second):
			t.Fatal("timed out waiting for EventModelRetry")
			return events.ModelRetryData{}
		}
	}
}

// kata (task 10): the chip's denominator must reflect the early-stop rule that
// will actually govern this group. A group that has only failed at stream
// open (no consume-phase failure yet) can still ride the whole policy budget.
func TestEmitModelRetry_AttemptCapIsPolicyBudgetBeforeConsumePhaseFailure(t *testing.T) {
	t.Parallel()
	sess := newRetryEmitTestSession(t)
	policy := llm.RetryPolicy{MaxRetries: 10}
	req := llm.Request{Model: "gpt-5.2"}
	group := &model.Group{}
	group.Observe(model.Attempt{Phase: llm.PhaseOpen, Err: errors.New("429")}, nil)
	group.Observe(model.Attempt{Phase: llm.PhaseOpen, Err: errors.New("429")}, nil)

	onRetry := sess.emitModelRetry(policy, req, group)
	onRetry(errors.New("429"), 2, time.Second)

	got := nextModelRetryEvent(t, sess)
	if want := policy.MaxRetries + 1; got.AttemptCap != want {
		t.Errorf("AttemptCap = %d, want %d (policy.MaxRetries+1, no consume-phase failure yet)", got.AttemptCap, want)
	}
}

// A single consume-phase failure (the stream opened, then died mid-flight)
// puts the group under the streak rule's early-stop bound: the chip must stop
// promising a budget the streak rule will cut short.
func TestEmitModelRetry_AttemptCapDropsToFailFastAfterOnConsumePhaseFailure(t *testing.T) {
	t.Parallel()
	sess := newRetryEmitTestSession(t)
	policy := llm.RetryPolicy{MaxRetries: 10}
	req := llm.Request{Model: "gpt-5.2"}
	group := &model.Group{}
	group.Observe(model.Attempt{Phase: llm.PhaseConsume, Err: errors.New("truncated")}, nil)

	onRetry := sess.emitModelRetry(policy, req, group)
	onRetry(errors.New("truncated"), 1, time.Second)

	got := nextModelRetryEvent(t, sess)
	if got.AttemptCap != modelRetryFailFastAfter {
		t.Errorf("AttemptCap = %d, want %d (FailFastAfter) once a consume-phase failure is recorded", got.AttemptCap, modelRetryFailFastAfter)
	}
}

// PhaseSilentStall counts toward the streak rule exactly like PhaseConsume —
// the spec's streak rule counts both phases toward the 4-streak, so a group
// that has only stalled silently is capped at 4 in reality and the chip must
// not promise more just because no byte was ever delivered.
func TestEmitModelRetry_AttemptCapDropsToFailFastAfterOnSilentStall(t *testing.T) {
	t.Parallel()
	sess := newRetryEmitTestSession(t)
	policy := llm.RetryPolicy{MaxRetries: 10}
	req := llm.Request{Model: "gpt-5.2"}
	group := &model.Group{}
	group.Observe(model.Attempt{Phase: llm.PhaseSilentStall, Err: errors.New("stalled")}, nil)

	onRetry := sess.emitModelRetry(policy, req, group)
	onRetry(errors.New("stalled"), 1, time.Second)

	got := nextModelRetryEvent(t, sess)
	if got.AttemptCap != modelRetryFailFastAfter {
		t.Errorf("AttemptCap = %d, want %d (FailFastAfter) once a silent-stall consume-phase failure is recorded", got.AttemptCap, modelRetryFailFastAfter)
	}
}

func TestEmitModelRetry_WallBudgetedRateLimitReportsNoAttemptDenominator(t *testing.T) {
	t.Parallel()
	sess := newRetryEmitTestSession(t)
	policy := llm.RetryPolicy{MaxRetries: 10, RateLimitWallBudget: 30 * time.Minute}
	req := llm.Request{Model: "gpt-5.2"}
	err429 := llm.ErrorFromHTTPStatus("bedrock", 429, "Too many tokens", nil, nil)
	group := &model.Group{}
	group.Observe(model.Attempt{Phase: llm.PhaseOpen, Err: err429}, nil)

	onRetry := sess.emitModelRetry(policy, req, group)
	onRetry(err429, 14, time.Minute)

	got := nextModelRetryEvent(t, sess)
	if got.AttemptCap != 0 || got.MaxAttempts != 0 {
		t.Fatalf("wall-budgeted retry denominators = (%d, %d), want (0, 0)", got.AttemptCap, got.MaxAttempts)
	}
	if got.Attempt != 14 {
		t.Fatalf("Attempt = %d, want 14", got.Attempt)
	}
}

func TestEmitModelRetry_NonRateLimitKeepsAttemptDenominatorUnderWallBudget(t *testing.T) {
	t.Parallel()
	sess := newRetryEmitTestSession(t)
	policy := llm.RetryPolicy{MaxRetries: 10, RateLimitWallBudget: 30 * time.Minute}
	req := llm.Request{Model: "gpt-5.2"}
	err503 := llm.ErrorFromHTTPStatus("bedrock", 503, "unavailable", nil, nil)
	group := &model.Group{}
	group.Observe(model.Attempt{Phase: llm.PhaseOpen, Err: err503}, nil)

	onRetry := sess.emitModelRetry(policy, req, group)
	onRetry(err503, 2, time.Second)

	got := nextModelRetryEvent(t, sess)
	if want := policy.MaxRetries + 1; got.AttemptCap != want || got.MaxAttempts != want {
		t.Fatalf("non-rate-limit retry denominators = (%d, %d), want (%d, %d)", got.AttemptCap, got.MaxAttempts, want, want)
	}
}

// GroupElapsedMS is wall-clock time since the group's first attempt, not a
// fixed value — a chip stuck at "0s" across successive retries would be as
// dishonest as the wrong denominator.
func TestEmitModelRetry_GroupElapsedMSIsMonotonic(t *testing.T) {
	t.Parallel()
	sess := newRetryEmitTestSession(t)
	policy := llm.RetryPolicy{MaxRetries: 10}
	req := llm.Request{Model: "gpt-5.2"}
	group := &model.Group{}

	onRetry := sess.emitModelRetry(policy, req, group)
	onRetry(errors.New("429"), 1, time.Second)
	first := nextModelRetryEvent(t, sess)

	time.Sleep(5 * time.Millisecond)
	onRetry(errors.New("429"), 2, time.Second)
	second := nextModelRetryEvent(t, sess)

	if second.GroupElapsedMS <= first.GroupElapsedMS {
		t.Errorf("GroupElapsedMS not monotonic: first=%d second=%d", first.GroupElapsedMS, second.GroupElapsedMS)
	}
}

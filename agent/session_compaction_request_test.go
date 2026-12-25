package agent

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// gatedSummarizer answers the compaction summarizer once released, or with the
// call's context error when that context ends first.
type gatedSummarizer struct {
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (g *gatedSummarizer) Name() string { return "gated-summarizer" }

func (g *gatedSummarizer) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	g.calls.Add(1)
	g.entered <- struct{}{}
	select {
	case <-g.release:
		return llm.Response{Provider: g.Name(), Model: req.Model, Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\ndone\n[END SUMMARY]")}, nil
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
}

func (g *gatedSummarizer) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func newGatedCompactionSession(t *testing.T, opts ...sessionOpt) (*Session, *gatedSummarizer) {
	t.Helper()
	summarizer := &gatedSummarizer{entered: make(chan struct{}, 8), release: make(chan struct{})}
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai"))
	client.Register(summarizer)
	s := newSession(t, append(opts, withClient(client), withStateDir(t.TempDir()),
		withProfile(WithCheapModel(NewOpenAIProfile("gpt-5.2"), summarizer.Name()+"/model")))...)
	seedNumberedSessionHistory(t, s, 12)
	return s, summarizer
}

// awaitValue receives from ch, failing the test when nothing ever arrives.
func awaitValue[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-tripwireCtx(t).Done():
		t.Fatalf("never happened: %s", what)
		panic("unreachable")
	}
}

func holdsSummary(t *testing.T, s *Session) bool {
	t.Helper()
	return slices.ContainsFunc(currentHistory(t, s), func(turn schema.Turn) bool { return turn.Kind == schema.TurnSummary })
}

// A request is answered while its compaction runs, and the thread is reported as
// compacting by then. A session has at most one requested compaction at a time.
func TestCompactionRequestIsAnsweredWhileItRuns(t *testing.T) {
	t.Parallel()
	s, summarizer := newGatedCompactionSession(t)
	reports := make(chan bool, 4)
	s.SetCompactionRunningFunc(func(on bool) { reports <- on })

	answered := make(chan struct{})
	go func() {
		defer close(answered)
		for _, which := range []string{"the first", "a second"} {
			if err := s.RequestCompaction(); err != nil {
				t.Errorf("%s request: %v", which, err)
			}
		}
	}()
	// The summary is held until both are answered. The limit stays below the
	// 30 seconds after which a client gives up on a request.
	select {
	case <-answered:
	case <-time.After(10 * time.Second):
		close(summarizer.release)
		t.Fatal("a request waited for the compaction")
	}
	select {
	case on := <-reports:
		if !on {
			t.Fatal("the compaction reported itself ended before it ran")
		}
	default:
		t.Fatal("the request was answered before the compaction was reported")
	}
	awaitValue(t, summarizer.entered, "the summarizer call")
	// The session names itself from a landed summary over the same route, so the
	// calls are counted while the summary is still being written.
	if calls := summarizer.calls.Load(); calls != 1 {
		t.Errorf("two requests made %d summarizer calls, want 1", calls)
	}

	close(summarizer.release)
	if awaitValue(t, reports, "the end report") {
		t.Fatal("the compaction reported a second start")
	}
	if !holdsSummary(t, s) {
		t.Fatal("the compaction did not land")
	}
}

// The answer came before the outcome, so every client of the session learns of a
// failure, once.
func TestRequestedCompactionFailureIsPublishedOnce(t *testing.T) {
	t.Parallel()
	s, summarizer := newGatedCompactionSession(t)
	warnings, drained := 0, make(chan struct{})
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if _, ok := ev.Data.(events.WarningData); ok {
			warnings++
		}
	}, func() { close(drained) })
	for range 2 {
		if err := s.RequestCompaction(); err != nil {
			t.Fatal(err)
		}
	}
	awaitValue(t, summarizer.entered, "the summarizer call")
	// A transcript that takes no entry refuses the finished fold.
	if err := s.closeAttachedTranscript(); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	running := s.requestedCompaction
	s.mu.Unlock()
	close(summarizer.release)
	awaitValue(t, running.done, "the end of the compaction")
	if holdsSummary(t, s) {
		t.Fatal("the refused compaction landed")
	}
	s.Close()
	awaitValue(t, drained, "the last event")
	if warnings != 1 {
		t.Errorf("the failure was published %d times, want 1", warnings)
	}
}

// A request that cannot start one says so itself, and nothing starts.
func TestCompactionRequestRefusal(t *testing.T) {
	t.Parallel()
	asking := newSession(t, withAdapter(newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(askUserCall("ask1", askUserArgsValid()))
	})))
	runAskRound(t, asking)
	closed, _ := newGatedCompactionSession(t)
	closed.Close()
	for name, s := range map[string]*Session{"a pending question": asking, "a closed session": closed} {
		s.SetCompactionRunningFunc(func(bool) { t.Errorf("a compaction ran with %s", name) })
		if err := s.RequestCompaction(); err == nil {
			t.Errorf("a request was accepted with %s", name)
		}
	}
}

// Stop, Clear and Close each end a requested compaction, leave the history as it
// was, publish no failure of it, and return only once nothing of it runs.
func TestStopAndCloseEndARequestedCompaction(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		end  func(*testing.T, *Session)
	}{
		{"stop", func(t *testing.T, s *Session) {
			cancelled := false
			if _, err := s.InterruptClientMutation(tripwireCtx(t), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() { cancelled = true }); err != nil {
				t.Fatalf("Stop: %v", err)
			}
			if !cancelled {
				t.Error("Stop left the turn runner alone")
			}
		}},
		{"close", func(_ *testing.T, s *Session) { s.Close() }},
		{"clear", func(_ *testing.T, s *Session) { s.CloseWithReason("clear") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, summarizer := newGatedCompactionSession(t)
			before := len(currentHistory(t, s))
			var mu sync.Mutex
			var reports []bool
			s.SetCompactionRunningFunc(func(on bool) { mu.Lock(); reports = append(reports, on); mu.Unlock() })
			var warnings []events.WarningData
			drained := make(chan struct{})
			s.ConsumeEventsLossless(func(ev events.SessionEvent) {
				if warning, ok := ev.Data.(events.WarningData); ok {
					warnings = append(warnings, warning)
				}
			}, func() { close(drained) })

			if err := s.RequestCompaction(); err != nil {
				t.Fatal(err)
			}
			awaitValue(t, summarizer.entered, "the summarizer call")
			tc.end(t, s)

			mu.Lock()
			got := slices.Clone(reports)
			mu.Unlock()
			if !slices.Equal(got, []bool{true, false}) {
				t.Errorf("running reports when %s returned = %v, want start and end", tc.name, got)
			}
			if history := currentHistory(t, s); len(history) != before || holdsSummary(t, s) {
				t.Errorf("history holds %d turns after %s, want the %d it had", len(history), tc.name, before)
			}
			s.Close()
			awaitValue(t, drained, "the last event")
			if len(warnings) != 0 {
				t.Errorf("%s was reported as a failure: %+v", tc.name, warnings)
			}
		})
	}
}

// The process stays resident for a compaction nobody waits for, and only for it.
func TestRequestedCompactionHoldsRetirement(t *testing.T) {
	t.Parallel()
	s, summarizer := newGatedCompactionSession(t)
	controller, err := NewRetirementController(time.Hour, clock.Real())
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.AttachRoot(s); err != nil {
		t.Fatal(err)
	}
	if err := s.RequestCompaction(); err != nil {
		t.Fatal(err)
	}
	awaitValue(t, summarizer.entered, "the summarizer call")

	held := func() bool {
		return slices.ContainsFunc(controller.Snapshot().Blockers, func(b RetirementBlocker) bool { return b.Category == "turn" })
	}
	if !held() {
		t.Error("the process may retire under a running compaction")
	}
	s.mu.Lock()
	running := s.requestedCompaction
	s.mu.Unlock()
	close(summarizer.release)
	awaitValue(t, running.done, "the end of the compaction")
	if held() {
		t.Error("a finished compaction still holds the process")
	}
}

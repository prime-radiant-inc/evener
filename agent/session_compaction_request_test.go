package agent

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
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

func newGatedCompactionSession(t *testing.T) (*Session, *gatedSummarizer) {
	t.Helper()
	summarizer := &gatedSummarizer{entered: make(chan struct{}, 8), release: make(chan struct{})}
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai"))
	client.Register(summarizer)
	s := newSession(t, withClient(client), withStateDir(t.TempDir()),
		withProfile(WithCheapModel(NewOpenAIProfile("gpt-5.2"), summarizer.Name()+"/model")))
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

// A compaction outlives every client that asked for it, and a session has at
// most one of them at a time.
func TestRequestedCompactionOutlivesItsClients(t *testing.T) {
	t.Parallel()
	s, summarizer := newGatedCompactionSession(t)
	running := make(chan bool, 4)
	s.SetCompactionRunningFunc(func(on bool) { running <- on })

	firstCtx, leaveFirst := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { first <- s.RequestCompaction(firstCtx) }()
	awaitValue(t, summarizer.entered, "the summarizer call")
	if !awaitValue(t, running, "the running report") {
		t.Fatal("the compaction reported itself ended before it ran")
	}

	leaveFirst()
	if err := awaitValue(t, first, "the first client's return"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a client that left was told %v", err)
	}

	// A client whose request is already dead joins and leaves at once, so the
	// live request after it can only be answered by the compaction that runs.
	if err := s.RequestCompaction(firstCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a dead second request = %v", err)
	}
	second := make(chan error, 1)
	go func() { second <- s.RequestCompaction(context.Background()) }()
	close(summarizer.release)
	if err := awaitValue(t, second, "the second client's answer"); err != nil {
		t.Fatalf("second client: %v", err)
	}
	if awaitValue(t, running, "the end report") {
		t.Fatal("the compaction reported a second start")
	}
	if !holdsSummary(t, s) {
		t.Fatal("the compaction did not land")
	}
}

func TestSecondCompactionRequestJoinsTheRunningOne(t *testing.T) {
	t.Parallel()
	s, summarizer := newGatedCompactionSession(t)
	joined := make(chan struct{}, 2)
	updateSessionTestConfig(s, func(cfg *testConfig) { cfg.compactionRequestWaiting = func() { joined <- struct{}{} } })
	var starts atomic.Int32
	s.SetCompactionRunningFunc(func(on bool) {
		if on {
			starts.Add(1)
		}
	})

	answers := make(chan error, 2)
	for range 2 {
		go func() { answers <- s.RequestCompaction(context.Background()) }()
	}
	for range 2 {
		awaitValue(t, joined, "both requests waiting")
	}
	awaitValue(t, summarizer.entered, "the summarizer call")
	// The session names itself from a landed summary over the same route, so the
	// calls are counted while the summary is still being written.
	if calls := summarizer.calls.Load(); calls != 1 {
		t.Errorf("two requests made %d summarizer calls, want 1", calls)
	}
	close(summarizer.release)
	for range 2 {
		if err := awaitValue(t, answers, "an answer"); err != nil {
			t.Fatalf("RequestCompaction: %v", err)
		}
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("two requests ran %d compactions, want 1", got)
	}
}

// A failure is told to whoever waits. With nobody left to tell, every client of
// the session learns it.
func TestUnheardCompactionFailureIsPublished(t *testing.T) {
	t.Parallel()
	s, summarizer := newGatedCompactionSession(t)
	warnings := make(chan events.WarningData, 8)
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if warning, ok := ev.Data.(events.WarningData); ok {
			warnings <- warning
		}
	}, func() {})
	clientCtx, leave := context.WithCancel(context.Background())
	gone := make(chan error, 1)
	go func() { gone <- s.RequestCompaction(clientCtx) }()
	awaitValue(t, summarizer.entered, "the summarizer call")
	leave()
	awaitValue(t, gone, "the client leaving")
	// A transcript that takes no entry refuses the finished fold.
	if err := s.closeAttachedTranscript(); err != nil {
		t.Fatal(err)
	}
	close(summarizer.release)
	awaitValue(t, warnings, "a warning")
	if holdsSummary(t, s) {
		t.Fatal("the refused compaction landed")
	}
}

// Stop and Close each end a compaction whose client is gone, leave the history
// as it was, and return only once nothing of it runs.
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
			joined := make(chan struct{}, 2)
			updateSessionTestConfig(s, func(cfg *testConfig) { cfg.compactionRequestWaiting = func() { joined <- struct{}{} } })
			var mu sync.Mutex
			var reports []bool
			s.SetCompactionRunningFunc(func(on bool) { mu.Lock(); reports = append(reports, on); mu.Unlock() })

			clientCtx, leave := context.WithCancel(context.Background())
			gone, waiting := make(chan error, 1), make(chan error, 1)
			go func() { gone <- s.RequestCompaction(clientCtx) }()
			awaitValue(t, summarizer.entered, "the summarizer call")
			go func() { waiting <- s.RequestCompaction(context.Background()) }()
			for range 2 {
				awaitValue(t, joined, "both requests waiting")
			}
			leave()
			awaitValue(t, gone, "the client leaving")

			tc.end(t, s)

			mu.Lock()
			got := slices.Clone(reports)
			mu.Unlock()
			if !slices.Equal(got, []bool{true, false}) {
				t.Errorf("running reports when %s returned = %v, want start and end", tc.name, got)
			}
			if err := awaitValue(t, waiting, "the waiting client's answer"); err == nil {
				t.Error("a client was told that an ended compaction succeeded")
			}
			if history := currentHistory(t, s); len(history) != before || holdsSummary(t, s) {
				t.Errorf("history holds %d turns after %s, want the %d it had", len(history), tc.name, before)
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
	clientCtx, leave := context.WithCancel(context.Background())
	gone := make(chan error, 1)
	go func() { gone <- s.RequestCompaction(clientCtx) }()
	awaitValue(t, summarizer.entered, "the summarizer call")
	leave()
	awaitValue(t, gone, "the client leaving")

	held := func() bool {
		return slices.ContainsFunc(controller.Snapshot().Blockers, func(b RetirementBlocker) bool { return b.Category == "turn" })
	}
	if !held() {
		t.Error("the process may retire under a running compaction")
	}
	joined := make(chan struct{}, 1)
	updateSessionTestConfig(s, func(cfg *testConfig) { cfg.compactionRequestWaiting = func() { joined <- struct{}{} } })
	done := make(chan error, 1)
	go func() { done <- s.RequestCompaction(context.Background()) }()
	awaitValue(t, joined, "the second request")
	close(summarizer.release)
	if err := awaitValue(t, done, "the answer"); err != nil {
		t.Fatal(err)
	}
	if held() {
		t.Error("a finished compaction still holds the process")
	}
}

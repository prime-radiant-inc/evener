package agent

import (
	"context"
	"errors"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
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

// A request is answered before its client gives up on it. A failure is told once
// to each request: by its answer, or by a warning to those gone or answered
// before it.
func TestCompactionRequestIsAnsweredWithinItsBound(t *testing.T) {
	t.Parallel()
	fakeClock := agenttest.NewFakeClock()
	s, summarizer := newGatedCompactionSession(t, withClock(fakeClock))
	joined := make(chan struct{}, 2)
	updateSessionTestConfig(s, func(cfg *testConfig) { cfg.compactionRequestWaiting = func() { joined <- struct{}{} } })
	warnings := make(chan string, 64)
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if warning, ok := ev.Data.(events.WarningData); ok {
			warnings <- warning.Message
		}
	}, func() {})
	var atEnd func()
	s.SetCompactionRunningFunc(func(on bool) {
		if !on && atEnd != nil {
			atEnd()
		}
	})
	request := func(ctx context.Context) <-chan error {
		answer := make(chan error, 1)
		go func() { answer <- s.RequestCompaction(ctx) }()
		awaitValue(t, joined, "the request waiting")
		return answer
	}
	// fail lets the running compaction end and returns the warnings of it.
	fail := func() []string {
		const fence = "fence"
		s.mu.Lock()
		running := s.requestedCompaction
		s.mu.Unlock()
		summarizer.release <- struct{}{}
		awaitValue(t, running.done, "the end of the compaction")
		s.emit(events.WarningData{Message: fence})
		var published []string
		for {
			message := awaitValue(t, warnings, "the fence")
			if message == fence {
				return published
			}
			published = append(published, message)
		}
	}
	// A transcript that takes no entry refuses every finished fold.
	if err := s.closeAttachedTranscript(); err != nil {
		t.Fatal(err)
	}
	patient := context.Background()

	first := request(patient)
	awaitValue(t, summarizer.entered, "the summarizer call")
	second := request(patient)
	fakeClock.Advance(compactionAnswerBound - time.Second)
	published := fail()
	failure := awaitValue(t, first, "the answer within the bound")
	if failure == nil || awaitValue(t, second, "the joined answer within the bound") == nil {
		t.Fatal("a failure within the bound was answered as accepted")
	}
	told := func(published []string) int {
		count := 0
		for _, message := range published {
			if message == failure.Error() {
				count++
			}
		}
		return count
	}
	if got := told(published); got != 0 {
		t.Fatalf("a failure every request was answered with was published %d times", got)
	}

	for _, early := range []string{"answered", "left"} {
		ctx, leave := context.WithCancel(patient)
		t.Cleanup(leave)
		first = request(ctx)
		awaitValue(t, summarizer.entered, "the summarizer call")
		fakeClock.Advance(compactionAnswerBound - time.Second)
		second = request(patient)
		if early == "left" {
			leave()
			awaitValue(t, first, "the client leaving")
		} else {
			fakeClock.Advance(time.Second)
			if err := awaitValue(t, first, "the answer at the bound"); err != nil {
				t.Fatalf("a request whose compaction goes on was told %v", err)
			}
		}
		if got := told(fail()); got != 1 {
			t.Errorf("a failure after one request %s was published %d times, want 1", early, got)
		}
		if awaitValue(t, second, "the later request's answer") == nil {
			t.Errorf("a request within its own bound was not told of the failure after another %s", early)
		}
	}

	// The bound passes while the compaction ends: the answer tells or the
	// warning does, never both or neither.
	atEnd = func() { fakeClock.Advance(compactionAnswerBound) }
	for range 50 {
		answer := request(patient)
		awaitValue(t, summarizer.entered, "the summarizer call")
		heard := told(fail())
		if awaitValue(t, answer, "the answer at the end") != nil {
			heard++
		}
		if heard != 1 {
			t.Fatalf("a failure at the bound was told %d times, want 1", heard)
		}
	}
}

// The answer comes before any client gives up on it.
func TestCompactionAnswerBoundIsBelowClientRequestLimits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		file, declaration string
		unit              time.Duration
	}{
		{"../appwire-client/typescript/client.ts", `const DEFAULT_REQUEST_TIMEOUT_MS = ([\d_]+);`, time.Millisecond},
		{"../ios/Packages/EvenerKit/Sources/AppWire/HubConnection.swift", `static var defaultTimeout: Duration \{ \.seconds\((\d+)\) \}`, time.Second},
	} {
		source, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatal(err)
		}
		match := regexp.MustCompile(tc.declaration).FindSubmatch(source)
		if match == nil {
			t.Errorf("%s no longer declares its request limit as %s", tc.file, tc.declaration)
			continue
		}
		value, err := strconv.Atoi(strings.ReplaceAll(string(match[1]), "_", ""))
		if err != nil {
			t.Fatal(err)
		}
		if limit := time.Duration(value) * tc.unit; compactionAnswerBound >= limit {
			t.Errorf("a request is answered after %v, but %s gives up after %v", compactionAnswerBound, tc.file, limit)
		}
	}
}

// Stop and Close each end a compaction whose client is gone, leave the history
// as it was, report no failed summary, and return only once nothing of it runs.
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
			failures, drained := 0, make(chan struct{})
			s.ConsumeEventsLossless(func(ev events.SessionEvent) {
				if warning, ok := ev.Data.(events.WarningData); ok && warning.SummaryFailure != nil {
					failures++
				}
			}, func() { close(drained) })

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
			s.Close()
			awaitValue(t, drained, "the last event")
			if failures != 0 {
				t.Errorf("%s was reported as %d failed summaries", tc.name, failures)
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

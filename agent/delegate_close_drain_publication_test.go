package agent

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// A best-effort stream drops a send on a full buffer, so the test can observe
// the chosen publication route without waiting for a consumer.
func newPublicationRouteSession(t *testing.T) *Session {
	t.Helper()
	s := &Session{id: "sess_route", stream: newEventStream(8)}
	t.Cleanup(s.stream.close)
	return s
}

// The runner publishes HookStart separately from the warning. Both sends need
// the cutoff so an unresponsive consumer leaves time for teardown.
func TestCloseDrainHookLifecycleTakesThePublicationBound(t *testing.T) {
	s := newPublicationRouteSession(t)

	var routes []bool
	ObserveCloseDrainPublicationRoute = func(bounded bool) { routes = append(routes, bounded) }
	defer func() { ObserveCloseDrainPublicationRoute = nil }()

	// A marked dispatch is what fireNotificationHookBounded hands the runner, so
	// this is the context a close-dispatched hook's HookStart actually runs under.
	dispatch := tripwireCtx(t)
	s.publishHookLifecycle(withPublicationBound(dispatch, dispatch), events.EventHookStart,
		events.HookStartData{Event: "Notification", HookType: "command", Matcher: "*"})

	if len(routes) != 1 {
		t.Fatalf("the lifecycle publication recorded %d route decision(s), want 1: "+
			"a hook dispatched on a bound must publish its lifecycle on that bound", len(routes))
	}
	if !routes[0] {
		t.Fatal("the close-dispatched hook's HOOK_START published on the session's ordinary path, " +
			"want the bounded path: an unresponsive consumer then holds the close drain open " +
			"on a send that has no cutoff")
	}
}

// An ordinary turn can be interrupted while the session stays open. Live
// readers still need the hook completion recorded in the transcript.
func TestOrdinaryHookLifecycleKeepsTheUnboundedRoute(t *testing.T) {
	s := newPublicationRouteSession(t)

	var routes []bool
	ObserveCloseDrainPublicationRoute = func(bounded bool) { routes = append(routes, bounded) }
	defer func() { ObserveCloseDrainPublicationRoute = nil }()

	// An ordinary dispatch: a live turn context, never marked with a bound.
	s.publishHookLifecycle(tripwireCtx(t), events.EventHookStart,
		events.HookStartData{Event: "Notification", HookType: "command", Matcher: "*"})

	if len(routes) != 1 {
		t.Fatalf("the lifecycle publication recorded %d route decision(s), want 1", len(routes))
	}
	if routes[0] {
		t.Fatal("an ordinary hook's HOOK_START published on a bounded path, want the session's " +
			"ordinary path: a turn's interruption would then drop a completion the session " +
			"recorded to its transcript")
	}
}

// A failed sync leaves a whole line, while a partial write poisons the writer.
// Both failures must reach the stream without dispatching the very Notification
// hook whose completion failed to record.
func TestBoundedHookCompletionRecordingFailureDoesNotRedispatchTheHook(t *testing.T) {
	tests := []struct {
		name string
		// arm installs the writer failure and reports whether it is the partial
		// write that poisons the writer.
		arm func(t *testing.T, s *Session) (poisoned bool)
	}{
		{
			name: "sync failure retains a whole line",
			arm: func(t *testing.T, s *Session) bool {
				t.Helper()
				fs := attachEnvironmentFailureFS(t, s)
				fs.mu.Lock()
				fs.failure = errors.New("injected transcript write failure")
				fs.rollbackFailure = errors.New("injected transcript rollback failure")
				fs.mu.Unlock()
				return false
			},
		},
		{
			name: "partial write poisons the writer",
			arm: func(t *testing.T, s *Session) bool {
				t.Helper()
				armPartialHookWrite(t, s)
				return true
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner, dispatchCount := newCountingNotificationHook(t)
			s := newQueuePersistTestSession(t, t.TempDir())
			t.Cleanup(func() { s.Close() })
			s.hookRunner = runner

			wantPoisoned := test.arm(t, s)

			s.emitHookCompletedBounded(withPublicationBound(t.Context(), t.Context()), events.HookEndData{
				Event: "Notification", HookType: "command", Matcher: "*", ExitCode: 0,
			})

			// The premise: the injected failure left the writer in the state this
			// case is about, so the warning below came from the branch under test.
			if got := s.attachedTranscript().Poisoned(); got != wantPoisoned {
				t.Fatalf("the injected failure left the transcript writer poisoned=%t, want %t: the case "+
					"did not reach the branch it names", got, wantPoisoned)
			}

			if got := dispatchCount(); got != 0 {
				t.Fatalf("a bounded hook completion's recording failure dispatched the Notification hook "+
					"%d time(s), want 0: the failure is an EventWarning, and the ordinary warning path "+
					"re-enters the dispatcher whose own send just failed", got)
			}
			if !hasEventKind(drainPendingEvents(s), events.EventWarning) {
				t.Fatal("the failed recording produced no warning event: the failure did not reach the " +
					"stream at all, so this test proves nothing about which route it took")
			}
		})
	}
}

// The hook fires on the first attempt even when the warning cannot land.
// Only the channel event is eligible for a post-removal retry.
func TestIncompleteCloseWarningDispatchesItsHookDespiteAFullBuffer(t *testing.T) {
	s := newPublicationRouteSession(t)
	s.env = execenv.NewLocalExecutionEnvironment(t.TempDir())
	runner, dispatchCount := newCountingNotificationHook(t)
	s.hookRunner = runner

	s.stream.queue = make(chan events.SessionEvent, 1)
	s.stream.queue <- events.New(events.HookStartData{Event: "occupies the only slot"})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.warnIncompleteCloseBeforeDisposal(ctx, "delegate tree", context.DeadlineExceeded)
	s.waitCloseDrainHooks()
	s.retryCloseDrainWarnings(ctx)

	if got := dispatchCount(); got != 1 {
		t.Fatalf("the incomplete-close warning dispatched its Notification hook %d time(s), want exactly 1: "+
			"a full buffer must not drop a notification the session always sent, and the retry must not duplicate it", got)
	}
}

func TestIncompleteCloseHookDispatchesOnceWhenThePublicationCutoffExpired(t *testing.T) {
	runner, dispatchCount := newCountingNotificationHook(t)
	s := &Session{id: "sess_incomplete", stream: newEventStream(8)}
	s.env = execenv.NewLocalExecutionEnvironment(t.TempDir())
	s.hookRunner = runner

	cascade := t.Context()
	expired := expiredPublicationCutoff(cascade)
	s.emitCloseDrainWarnings(expired, cascade, []events.WarningData{{
		Message: "delegate tree close incomplete",
		Source:  "delegate",
	}}, hookOnAttempt)
	s.waitCloseDrainHooks()
	s.retryCloseDrainWarnings(cascade)

	if cascade.Err() != nil {
		t.Fatalf("the cascade context ended during the test (%v): it must stay live, or a dispatch "+
			"declined here would be declined for the wrong reason", cascade.Err())
	}
	if got := dispatchCount(); got != 1 {
		t.Fatalf("the incomplete-close hook dispatched %d time(s) with an expired publication cutoff "+
			"and a live cascade, want exactly 1: a notification the session always sent must not be "+
			"skipped because the send's deadline passed, and the retry must not duplicate it", got)
	}
}

func TestIncompleteCloseHookRunsOnTheCascadeWhileItsLifecycleTakesTheCutoff(t *testing.T) {
	runner, dispatchCount := newCountingNotificationHook(t)
	s := &Session{id: "sess_incomplete_bound", stream: newEventStream(1)}
	s.stream.authoritativeConsumer = true
	s.env = execenv.NewLocalExecutionEnvironment(t.TempDir())
	s.hookRunner = runner
	s.installRunnerEventCallback(runner)

	// The runner publishes HOOK_START before invoking the command. A send on
	// the live cascade would block on this full authoritative stream.
	s.stream.queue <- events.New(events.HookStartData{Event: "occupies the only slot"})
	cascade := t.Context()
	expired := expiredPublicationCutoff(cascade)

	done := make(chan struct{})
	go func() {
		defer close(done)
		s.emitCloseDrainWarnings(expired, cascade, []events.WarningData{{
			Message: "delegate tree close incomplete",
			Source:  "delegate",
		}}, hookOnAttempt)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the incomplete-close publication never returned on a full buffer: a send in the " +
			"hook's lifecycle took the live cascade instead of the publication cutoff, so a stalled " +
			"consumer holds the drain and the worktree removals lose their budget")
	}
	s.waitCloseDrainHooks()

	if cascade.Err() != nil {
		t.Fatalf("the cascade context ended during the test (%v): it must stay live, or a dispatch "+
			"declined here would be declined for the wrong reason", cascade.Err())
	}
	if expired.Err() == nil {
		t.Fatal("the publication cutoff was live during the test: an expired cutoff is what makes " +
			"the lifecycle half of this test meaningful")
	}
	if got := dispatchCount(); got != 1 {
		t.Fatalf("the incomplete-close hook dispatched %d time(s) with a live cascade and an expired "+
			"publication cutoff, want exactly 1: the hook's own command must run on the cascade, or the "+
			"notification is declined for exactly the failure it reports", got)
	}
}

// Hold the hook in flight until publication returns. Worktree removal needs
// a live cascade, and the hook needs its publication context until it finishes.
func TestIncompleteCloseHookDoesNotHoldTheWorkAfterItsPublication(t *testing.T) {
	// Not parallel: shortenCloseCascadeBudget and ObserveCloseDrainPublication
	// are package-wide. The budget is generous because nothing here waits it out:
	// it only has to outlast this test's own bookkeeping, and a publication slice
	// that expired mid-test would be indistinguishable from a released one on the
	// error alone.
	shortenCloseCascadeBudget(t, 20*time.Second)

	gate := newGatedNotificationHookClient()
	client := llm.NewClient()
	client.Register(gate)
	runner := hooks.NewRunner(client, "gpt-5.2")
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "prompt",
		Prompt:  "report $MESSAGE",
	})

	s := &Session{id: "sess_async_hook", stream: newEventStream(8)}
	s.env = execenv.NewLocalExecutionEnvironment(t.TempDir())
	s.hookRunner = runner
	// The production policy, so the hook's lifecycle events are published the way
	// a real close publishes them.
	s.installRunnerEventCallback(runner)

	var published context.Context
	ObserveCloseDrainPublication = func(bound context.Context) { published = bound }
	defer func() { ObserveCloseDrainPublication = nil }()

	cascade := tripwireCtx(t)
	dispatched := make(chan struct{})
	go func() {
		defer close(dispatched)
		s.warnIncompleteCloseBeforeDisposal(cascade, "delegate tree", context.DeadlineExceeded)
	}()

	// The premise: the hook really reached its command, so everything below is
	// about a dispatch in flight rather than one that never happened.
	select {
	case <-gate.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the incomplete-close publication never dispatched its Notification hook")
	}

	// The publication returns while the hook is still running. A synchronous
	// dispatch cannot: the adapter stays parked until release below.
	select {
	case <-dispatched:
	case <-time.After(10 * time.Second):
		t.Fatal("the incomplete-close publication did not return while its Notification hook was still " +
			"running: a slow hook spends the cascade the worktree removals that follow need")
	}

	// The step after the publication runs on a LIVE cascade, which is the property
	// the removals rely on.
	if err := cascade.Err(); err != nil {
		t.Fatalf("the cascade ended while the hook was still running (%v): the publication spent the "+
			"budget the removals that follow need", err)
	}
	if published == nil {
		t.Fatal("the publication reported no bound context, so nothing below can say whether the hook's " +
			"own sends were made on a live deadline")
	}
	// The publication context outlives the hook it dispatched: the hook's lifecycle
	// and output sends are made through this bound, and releasing it at the
	// publication would hand them a deadline nobody expired. A release reads as
	// Canceled, which is what distinguishes it from a slice that ran out.
	if errors.Is(published.Err(), context.Canceled) {
		t.Fatal("the publication context was released while the hook it dispatched was still running: a " +
			"send that hook makes through the bound would observe a cancellation the publication promised " +
			"was live")
	}

	// And the close joins the hook: nothing below the join may run while the hook
	// can still publish.
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		s.waitCloseDrainHooks()
	}()
	select {
	case <-joined:
		t.Fatal("waitCloseDrainHooks returned while the hook it tracks was still running: the teardown " +
			"that follows the join would close a stream the hook is still publishing on")
	default:
	}

	gate.releaseHook()
	select {
	case <-joined:
	case <-time.After(10 * time.Second):
		t.Fatal("waitCloseDrainHooks did not return after the hook finished: the close would wait out " +
			"the rest of its cascade on a dispatch that is already over")
	}
	// Released exactly once, and only now: the release is what stops the context
	// from leaking for the life of the process. Canceled specifically, so an
	// expired slice cannot stand in for the release this test is asserting.
	if err := published.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("the publication context was not released after its hook finished (%v): every close "+
			"that dispatched a hook would leak one", err)
	}

	// The hook really ran to completion on that bound: its start and its end both
	// reached the stream.
	started, ended := hookLifecycleOnStream(s, plugin.HookNotification)
	if !started || !ended {
		t.Fatalf("the Notification hook's lifecycle reached the stream as start=%t end=%t, want both: "+
			"the dispatch must run the hook, not merely start one", started, ended)
	}
}

// hookLifecycleOnStream reports whether the session's channel carried a start
// and an end for the named hook event.
func hookLifecycleOnStream(s *Session, event plugin.HookEvent) (started, ended bool) {
	for len(s.Events()) > 0 {
		ev := <-s.Events()
		switch data := ev.Data.(type) {
		case events.HookStartData:
			started = started || (ev.Kind == events.EventHookStart && data.Event == string(event))
		case events.HookEndData:
			ended = ended || (ev.Kind == events.EventHookEnd && data.Event == string(event))
		}
	}
	return started, ended
}

// gatedNotificationHookClient is a prompt-hook LLM client that reports entering
// the call and then waits to be released, so a test can hold a close-dispatched
// hook in flight while it asserts what runs beside the dispatch.
type gatedNotificationHookClient struct {
	started  chan struct{}
	release  chan struct{}
	start    sync.Once
	released sync.Once
}

func newGatedNotificationHookClient() *gatedNotificationHookClient {
	return &gatedNotificationHookClient{
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (*gatedNotificationHookClient) Name() string { return "openai" }

func (c *gatedNotificationHookClient) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	c.start.Do(func() { close(c.started) })
	select {
	case <-c.release:
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
	return llm.Response{
		Provider: "openai",
		Model:    req.Model,
		Message:  llm.Assistant("the hook ran"),
		Finish:   llm.FinishReason{Reason: llm.FinishReasonStop},
	}, nil
}

func (*gatedNotificationHookClient) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

// releaseHook lets the hook's command return, exactly once.
func (c *gatedNotificationHookClient) releaseHook() {
	c.released.Do(func() { close(c.release) })
}

// Keep the stream full and the close budget live so that only the caller's
// cancellation can release the parked publication.
func TestBoundedPublicationIsReleasedByTheCallersCancellationUnderACloseBudget(t *testing.T) {
	s := &Session{id: "sess_bound", stream: newEventStream(1)}
	s.stream.authoritativeConsumer = true
	// The buffer is full, so the send below has nowhere to go and must park.
	s.stream.queue <- events.New(events.HookStartData{Event: "occupies the only slot"})

	// A close budget is published, and it is FAR from expiring. If the caller's
	// cancellation is not armed on the parked select, only this budget can
	// release the send, and the test times out instead of passing.
	cascadeStart := time.Now()
	budget := publishCloseBudgetForTest(t, s, 30*time.Second)

	entered := make(chan struct{})
	var once bool
	s.stream.testOnlyBlockedSendEntered = func() {
		if !once {
			once = true
			close(entered)
		}
	}

	// The caller's own bound: short, and the only thing this test cancels.
	callerCtx, cancelCaller := context.WithCancel(context.Background())
	defer cancelCaller()

	done := make(chan bool, 1)
	go func() {
		_, _, delivered := s.sendEventContext(callerCtx, events.WarningData{Message: "bounded"}, nil)
		done <- delivered
	}()

	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the bounded send never reached its parked select")
	}
	// Canceling the CALLER must release it, even though the close budget is
	// still live and has ~30 seconds on it.
	cancelCaller()

	select {
	case delivered := <-done:
		if delivered {
			t.Fatal("a send released before the buffer freed a slot reported delivery")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the caller's cancellation did not release the parked send: " +
			"the close budget had replaced it as the only bound, so the publication can only " +
			"be released by the end of the whole cascade")
	}
	if budget.Err() != nil {
		t.Fatal("the close budget expired during the test: it must remain live, so the release " +
			"above can only have come from the caller's cancellation")
	}
	if elapsed := time.Since(cascadeStart); elapsed >= 30*time.Second {
		t.Fatalf("the test ran %s, which is the cascade budget: the send was released by the "+
			"budget expiring, not by the caller's cancellation", elapsed)
	}
}

// A fail-closed announcement made while recording a close-dispatched hook
// completion must honour the publication bound, and must not lose the
// diagnostic when that bound declines the send.
//
// The path: a served session's transcript writer refuses a completion append, so
// recordTranscriptLocked latches a fail-closed refusal; recordTurnOn reports the
// write failure on the bound and then announces the refusal. Announced on the
// ordinary path, that ErrorData send parks on a full authoritative buffer until
// the whole cascade expires, so the diagnostic itself spends the budget worktree
// disposal needs.
//
// The fault is a PARTIAL WRITE, not a Sync failure: the writer must poison, which
// is the branch that latches fail-closed. A Sync failure reaches the rollback and
// retention branches instead and latches nothing.
//
// The call is recordHookCompletionOn -- the recording half of
// emitHookCompletedBounded -- because that is the step that latches and announces.
// Driving the whole emit would put a HOOK_END send in front of it, and that send
// would be the thing parked on the full buffer, which is a different finding.
func TestFailClosedAnnouncementTakesThePublicationBound(t *testing.T) {
	s := newQueuePersistTestSession(t, t.TempDir())
	// The stop's own retry would repair the writer on a real clock.
	s.clock = agenttest.NewFakeClock()
	// Served: failClosed only latches for a daemon-drained session.
	s.stream.authoritativeConsumer = true
	t.Cleanup(func() { s.Close() })

	// ONE slot, and the warning's own send takes it, so the announcement that
	// follows has nowhere to go. Authoritative, so the send PARKS instead of
	// dropping: a drop would let this pass for the wrong reason.
	s.stream.queue = make(chan events.SessionEvent, 1)

	armPartialHookWrite(t, s)
	cutoff := expiredPublicationCutoff(context.Background())

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		s.recordHookCompletionOn(cutoff, events.HookEndData{
			Event: "Notification", HookType: "command", Matcher: "*", ExitCode: 0,
		})
	}()

	select {
	case <-returned:
	case <-time.After(10 * time.Second):
		t.Fatal("the bounded fail-closed announcement never returned: it parked on the full " +
			"authoritative buffer instead of taking the publication bound, so a poisoned writer's " +
			"diagnostic spends the budget the worktree removals need")
	}

	// The premise: the partial write really poisoned the writer and really latched
	// a refusal, so the announcement above had something to send.
	if !s.attachedTranscript().Poisoned() {
		t.Fatal("the injected partial write did not poison the transcript writer: a Sync failure " +
			"reaches a different branch, so this test would prove nothing about the fail-closed latch")
	}
	if s.failedClosedRefusal() == nil {
		t.Fatal("the poisoned writer did not latch a fail-closed refusal: the recording did not reach " +
			"the path whose announcement is under test")
	}
	// The cutoff really was expired, so "returned" means the bound released the
	// send rather than the buffer draining.
	if cutoff.Err() == nil {
		t.Fatal("the publication cutoff was live during the test: an expired cutoff is what makes " +
			"the bounded send return undelivered")
	}
	// The send could not be delivered, so the diagnostic is PENDING: a later
	// announcement on a live bound must still report it. Taking the latch before
	// the send is what loses it.
	if s.failedClosed.stop.Load().announced.Load() {
		t.Fatal("the bounded fail-closed announcement recorded itself as announced even though the " +
			"send could not deliver it: the diagnostic is then lost to every later reader")
	}

	// And the other half: on a live path with room, the pending diagnostic is
	// still reported, and only then is it marked announced.
	<-s.Events()
	s.announceFailClosed()
	if !s.failedClosed.stop.Load().announced.Load() {
		t.Fatal("the pending fail-closed diagnostic was not announced once a slot was free: leaving " +
			"it pending must not mean dropping it")
	}
	if !hasEventKind(drainPendingEvents(s), events.EventError) {
		t.Fatal("the announced fail-closed diagnostic never reached the stream")
	}
}

// A fail-closed diagnostic a close-dispatched hook completion latched while the
// stream was full must still reach a consumer that resumes during the close.
//
// announceFailClosedOn leaves the diagnostic PENDING when its bounded send cannot
// deliver, and the latch exists so a later announcement on a live bound reports
// it. Nothing made that later announcement during a close: after the worktree
// removals the close retried its retained warnings and went straight to
// teardown, so the one diagnostic a session that can no longer record its
// history owes its operator was lost even though the cascade still had time.
func TestCloseAnnouncesAPendingFailClosedDiagnosticBeforeClosingTheStream(t *testing.T) {
	// Not parallel: shortenCloseCascadeBudget pushes the package-wide budget.
	shortenCloseCascadeBudget(t, closeDrainCascadeBudget)

	s := newQueuePersistTestSession(t, t.TempDir())
	// The stop's own retry would repair the writer on a real clock.
	s.clock = agenttest.NewFakeClock()
	// ONE slot, so a single filler event is the whole buffer. Replaced before the
	// drain is registered, so the drain is the only reader of this channel.
	s.stream.queue = make(chan events.SessionEvent, 1)

	consumer := newGatedFailClosedConsumer()
	// Served: failClosed only latches for a daemon-drained session, and a send
	// only parks for an authoritative consumer.
	s.ConsumeEventsLossless(consumer.record, func() { close(consumer.drained) })

	// Put the consumer behind and fill the only slot: it takes one filler and
	// parks, and the second filler the test sends behind it is the full buffer the
	// diagnostic will find.
	consumer.fillAndHold(t, s)

	// A failed rollback poisons the writer and latches the fail-closed refusal.
	armPartialHookWrite(t, s)

	// The completion records on the cascade's publication cutoff. The cutoff is
	// expired here, exactly as it is when a hook overran the publication half of
	// the cascade, so neither the completion's warning nor the fail-closed
	// diagnostic it latches can ride it onto the full stream.
	cutoff := expiredPublicationCutoff(t.Context())
	s.recordHookCompletionOn(cutoff, events.HookEndData{
		Event: "Notification", HookType: "command", Matcher: "*", ExitCode: 0,
	})

	// The premise: the recording poisoned the writer and latched a refusal, and
	// the diagnostic is still pending because the cutoff could not carry it.
	if !s.attachedTranscript().Poisoned() {
		t.Fatal("the injected partial write did not poison the transcript writer: this test would prove " +
			"nothing about the fail-closed latch")
	}
	if s.failedClosedRefusal() == nil {
		t.Fatal("the poisoned writer did not latch a fail-closed refusal: the recording did not reach " +
			"the path whose announcement is under test")
	}
	if s.failedClosed.stop.Load().announced.Load() {
		t.Fatal("the bounded announcement recorded itself as announced even though the cutoff could not " +
			"deliver it: the diagnostic is then lost to every later reader")
	}

	// The consumer resumes, which is what a healthy daemon does while the close is
	// still spending its cascade.
	consumer.resume()

	// The close must deliver the pending diagnostic on what the removals did not
	// need, before it closes the stream. Run Close on its own goroutine and bound
	// both waits with testwait: close's context-unaware maybeAutoSave can block
	// past any context deadline, while testwait.Receive reports the stalled close
	// itself.
	// TRIPWIRE: the close and drain complete in well under a second; testwait.Budget is the shared hang ceiling and only fires on a genuine hang.
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		s.Close()
	}()
	testwait.Receive(t, "the session to close", closed)
	testwait.Receive(t, "the served session's events to drain", consumer.drained)

	if got := consumer.failClosedDiagnostics(); got != 1 {
		t.Fatalf("the close delivered %d typed fail-closed diagnostic(s), want exactly 1: a diagnostic "+
			"left pending by a full stream must be retried on what the worktree removals did not need, "+
			"and a retry that ran twice would announce one refusal as two", got)
	}
	if !s.failedClosed.stop.Load().announced.Load() {
		t.Fatal("the diagnostic reached the stream but the session never marked it announced: the latch " +
			"must record delivery, or a later pass would announce one refusal again")
	}
}

// gatedFailClosedConsumer is a served session's authoritative consumer that
// stops after taking one event, so a test can fill the buffer behind it
// deterministically, and that counts the typed fail-closed diagnostics it
// records.
type gatedFailClosedConsumer struct {
	drained chan struct{}
	gate    chan struct{}
	held    chan struct{}
	started sync.Once
	resumed sync.Once

	mu    sync.Mutex
	diags int
}

func newGatedFailClosedConsumer() *gatedFailClosedConsumer {
	return &gatedFailClosedConsumer{
		drained: make(chan struct{}),
		gate:    make(chan struct{}),
		held:    make(chan struct{}),
	}
}

// record is the consumer callback. It accepts the first event, then parks until
// resumed: from then on the buffer behind it stays full until the test lets it
// drain, which is the shape a healthy-but-behind consumer has.
func (c *gatedFailClosedConsumer) record(ev events.SessionEvent) {
	c.started.Do(func() {
		close(c.held)
		<-c.gate
	})
	if ev.Kind != events.EventError {
		return
	}
	data, ok := ev.Data.(events.ErrorData)
	if !ok || data.Cause == nil || data.Cause.Kind != failClosedCause {
		return
	}
	c.mu.Lock()
	c.diags++
	c.mu.Unlock()
}

// fillAndHold sends the filler the consumer accepts and parks on, then fills the
// session's only slot. It returns with the consumer parked and the buffer full.
func (c *gatedFailClosedConsumer) fillAndHold(t *testing.T, s *Session) {
	t.Helper()
	s.stream.queue <- events.New(events.HookStartData{Event: "the consumer takes this one"})
	// Await the park rather than the buffer: once the consumer is parked it has
	// already taken the filler, so the slot this test fills next is the only one.
	<-c.held
	s.stream.queue <- events.New(events.HookStartData{Event: "occupies the only slot"})
}

func (c *gatedFailClosedConsumer) resume() { c.resumed.Do(func() { close(c.gate) }) }

func (c *gatedFailClosedConsumer) failClosedDiagnostics() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.diags
}

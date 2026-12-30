package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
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
			if !warningOnStream(s) {
				t.Fatal("the failed recording produced no warning event: the failure did not reach the " +
					"stream at all, so this test proves nothing about which route it took")
			}
		})
	}
}

// warningOnStream reports whether a warning event reached the session's channel,
// which is the premise this test needs before it can conclude anything about the
// route that warning took.
func warningOnStream(s *Session) bool {
	for len(s.Events()) > 0 {
		if ev := <-s.Events(); ev.Kind == events.EventWarning {
			return true
		}
	}
	return false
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

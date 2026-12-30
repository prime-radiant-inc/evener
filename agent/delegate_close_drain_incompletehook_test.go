package agent

import (
	"context"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
)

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
	expired, cancelExpired := context.WithDeadline(cascade, time.Now().Add(-time.Second))
	cancelExpired()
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
	expired, cancelExpired := context.WithDeadline(cascade, time.Now().Add(-time.Second))
	cancelExpired()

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

package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// failedReplySession is an ask session whose provider permanently refuses the
// model calls refuse selects (numbered from 0) and whose notification wakes are
// queued for the test to serve, the way the serve loop's input channel does.
type failedReplySession struct {
	*Session
	client *llm.Client
	wakes  atomic.Int32
	calls  atomic.Int32
}

func newFailedReplySession(t *testing.T, refuse func(call int) error) *failedReplySession {
	t.Helper()
	steps := []func(llm.Request) llm.Response{func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
	}}
	for range 2 {
		steps = append(steps, func(llm.Request) llm.Response { return agenttest.FinalResponse("noted") })
	}
	adapter := newFakeAdapter("openai", steps...)
	client := llm.NewClient()
	client.Register(adapter)
	f := &failedReplySession{client: client}
	client.Use(llm.MiddlewareFunc{
		Stream: func(ctx context.Context, req llm.Request, next llm.StreamFunc) (llm.Stream, error) {
			if err := refuse(int(f.calls.Add(1)) - 1); err != nil {
				return nil, err
			}
			return next(ctx, req)
		},
	})
	dir := t.TempDir()
	// The clock stands still, so no backoff timer adds a wake of its own.
	f.Session = newSession(t, withClient(client), withDir(dir), withClock(agenttest.NewFakeClock()), withConfig(SessionConfig{StateDir: dir}))
	f.SetNotifyFunc(func() { f.wakes.Add(1) })
	driveAsk(t, f.Session)
	return f
}

// restart leaves f to the next daemon, as a process killed now does.
func (f *failedReplySession) restart(t *testing.T) {
	t.Helper()
	dir, id := filepath.Join(t.TempDir(), "killed"), f.ID()
	copyCrashImage(t, f.stateDir, dir)
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	f.Session, err = RestoreSessionFromMetaWithConfig(f.client, withTestSessionNamer(f.client, NewOpenAIProfile("gpt-5.2")),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{StateDir: dir, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Close)
	f.SetNotifyFunc(func() { f.wakes.Add(1) })
}

// finishJob ends a background job and serves the wake it sends.
func (f *failedReplySession) finishJob(t *testing.T, jobID string) {
	t.Helper()
	enqueueCompletedJobNotification(t, f.Session, jobID)
	f.notify()
	f.serveWake(t)
}

// serveWake runs the notification input one queued wake starts.
func (f *failedReplySession) serveWake(t *testing.T) error {
	t.Helper()
	if f.wakes.Load() == 0 {
		t.Fatal("no notification wake is queued")
	}
	f.wakes.Store(0)
	_, err := f.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification)
	return err
}

func refusedByProvider() error {
	return llm.ErrorFromHTTPStatus("openai", 400, "refused", nil, nil)
}

// A completion whose wake the open question refused reaches the model once
// after the reply's turn fails.
func TestFailedReplyResendsNotificationWakeRefusedByAsk(t *testing.T) {
	t.Parallel()
	for _, jobs := range [][]string{{"job_a"}, {"job_a", "job_b"}} {
		t.Run(fmt.Sprintf("%d jobs", len(jobs)), func(t *testing.T) {
			t.Parallel()
			f := newFailedReplySession(t, func(call int) error {
				if call == 1 {
					return refusedByProvider()
				}
				return nil
			})
			for _, id := range jobs {
				f.finishJob(t, id)
			}
			if got := f.calls.Load(); got != 1 {
				t.Fatalf("model calls while the question is open = %d, want 1", got)
			}
			if _, err := f.ProcessInput(tripwireCtx(t), "Postgres", nil); err == nil {
				t.Fatal("the reply's turn did not fail (test setup broken)")
			}
			if err := f.serveWake(t); err != nil {
				t.Fatalf("notification turn: %v", err)
			}
			if got := f.calls.Load(); got != 3 {
				t.Errorf("model calls = %d, want 3", got)
			}
			for _, id := range jobs {
				if n := countHistoryNeedle(f.Session, fmt.Sprintf(`job_id=%q`, id)); n != 1 {
					t.Errorf("%s appears in the transcript %d times, want 1", id, n)
				}
				if n := notificationDeliveredCount(t, f.jobManager, id); n != 1 {
					t.Errorf("%s recorded delivered %d times, want 1", id, n)
				}
			}
			if f.wakes.Load() != 0 || f.peekNotifications() != 0 {
				t.Errorf("after delivery: wakes = %d, owed = %d, want none", f.wakes.Load(), f.peekNotifications())
			}
		})
	}
}

// A provider that refuses every request is asked once for the notices, and a
// later failed turn asks no more.
func TestFailedNotificationTurnSendsNoFurtherWake(t *testing.T) {
	t.Parallel()
	f := newFailedReplySession(t, func(call int) error {
		if call >= 1 {
			return refusedByProvider()
		}
		return nil
	})
	f.finishJob(t, "job_a")
	if _, err := f.ProcessInput(tripwireCtx(t), "Postgres", nil); err == nil {
		t.Fatal("the reply's turn did not fail (test setup broken)")
	}
	if err := f.serveWake(t); err == nil {
		t.Fatal("the notification turn did not fail (test setup broken)")
	}
	if got := f.wakes.Load(); got != 0 {
		t.Fatalf("wakes after the failed notification turn = %d, want 0", got)
	}
	if _, err := f.ProcessInput(tripwireCtx(t), "again", nil); err == nil {
		t.Fatal("the later turn did not fail (test setup broken)")
	}
	if got := f.wakes.Load(); got != 0 {
		t.Fatalf("wakes after a later failed turn = %d, want 0", got)
	}
}

// A delegate's report whose wake the open question refused is held in the
// transcript, not in the notification queue; the failed reply resends its wake
// too.
func TestFailedReplyResendsDelegateAttentionWakeRefusedByAsk(t *testing.T) {
	t.Parallel()
	f := newFailedReplySession(t, func(call int) error {
		if call == 1 {
			return refusedByProvider()
		}
		return nil
	})
	armOneRootAttention(t, f.Session, "dlg_a", "delegate:dlg_a/delivery/1")
	if err := f.serveWake(t); err != nil {
		t.Fatalf("refused wake: %v", err)
	}
	if _, err := f.ProcessInput(tripwireCtx(t), "Postgres", nil); err == nil {
		t.Fatal("the reply's turn did not fail (test setup broken)")
	}
	if err := f.serveWake(t); err != nil {
		t.Fatalf("notification turn: %v", err)
	}
	if f.hasPendingRootDelegateAttention() {
		t.Error("the delegate's report is still pending")
	}
	if got := f.calls.Load(); got != 3 {
		t.Errorf("model calls = %d, want 3", got)
	}
}

// A reply whose turn is cancelled starts nothing: the notice stays owed to the
// next input.
func TestCancelledReplySendsNoNotificationWake(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(tripwireCtx(t))
	defer cancel()
	f := newFailedReplySession(t, func(call int) error {
		if call == 1 {
			cancel()
			return context.Canceled
		}
		return nil
	})
	f.finishJob(t, "job_a")
	if _, err := f.ProcessInput(ctx, "Postgres", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("reply error = %v, want a cancellation", err)
	}
	if got := f.wakes.Load(); got != 0 {
		t.Fatalf("wakes after a cancelled turn = %d, want 0", got)
	}
	if got := f.peekNotifications(); got != 1 {
		t.Fatalf("owed notifications = %d, want 1", got)
	}
}

// A reply that a hook kept from the model holds back the notice whose wake the
// question refused, because the model would read that reply in the notice's turn.
// The session rests, and the notice goes out with the next input, or behind it
// when that one fails. A reply the model did read holds nothing back.
func TestReplyAHookStoppedResendsTheRefusedWakeOnlyIfTheModelReadIt(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		hook            plugin.HookEvent
		held, nextFails bool
	}{
		{name: "kept from the model", hook: plugin.HookUserPromptSubmit, held: true},
		{name: "kept from the model, and the next input fails", hook: plugin.HookUserPromptSubmit, held: true, nextFails: true},
		{name: "stopped behind the model's answer", hook: plugin.HookStop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFailedReplySession(t, func(call int) error {
				if call == 1 && tc.nextFails {
					return refusedByProvider()
				}
				return nil
			})
			f.finishJob(t, "job_a")
			f.hookRunner = stoppingHook(tc.hook)
			if _, err := f.ProcessInput(tripwireCtx(t), "Postgres", nil); err != nil {
				t.Fatalf("the stopped reply: %v", err)
			}
			f.hookRunner = nil
			if tc.held {
				if calls, wakes := f.calls.Load(), f.wakes.Load(); calls != 1 || wakes != 0 {
					t.Fatalf("behind the stopped reply: %d model calls and %d wakes, want 1 and none", calls, wakes)
				}
				if state := f.WireState(); state != string(SessionIdle) {
					t.Errorf("state = %q while nothing moves the session, want it at rest", state)
				}
				if _, err := f.ProcessInput(tripwireCtx(t), "go on", nil); (err != nil) != tc.nextFails {
					t.Fatalf("the next input ended with %v", err)
				}
			}
			if !tc.held || tc.nextFails {
				if err := f.serveWake(t); err != nil {
					t.Fatalf("notification turn: %v", err)
				}
			}
			if n := notificationDeliveredCount(t, f.jobManager, "job_a"); n != 1 {
				t.Errorf("the notice was delivered %d times, want once", n)
			}
			if f.wakes.Load() != 0 || f.peekNotifications() != 0 {
				t.Errorf("after delivery: wakes = %d, owed = %d, want none", f.wakes.Load(), f.peekNotifications())
			}
		})
	}
}

// stoppingHook runs a hook that ends the input at event.
func stoppingHook(event plugin.HookEvent) *hooks.Runner {
	runner := hooks.NewRunner(nil, "")
	runner.Add(event, plugin.RegisteredHook{
		Matcher: "*", Type: "command", Timeout: 5,
		Command: `printf '%s' '{"continue":false,"stopReason":"enough"}'`,
	})
	return runner
}

// A prompt that a hook kept from the model is not read because a job ends behind
// it: the job's notice waits for the person's next input, also over a restart.
func TestAJobThatEndsBehindAStoppedPromptWaitsForTheNextInput(t *testing.T) {
	t.Parallel()
	for name, restart := range map[string]bool{"in the same daemon": false, "after a restart": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFailedReplySession(t, func(int) error { return nil })
			f.hookRunner = stoppingHook(plugin.HookUserPromptSubmit)
			if _, err := f.ProcessInput(tripwireCtx(t), "Postgres", nil); err != nil {
				t.Fatalf("the stopped prompt: %v", err)
			}
			f.hookRunner = nil
			if restart {
				f.restart(t)
			}
			f.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {})
			f.finishJob(t, "job_a")
			if calls, wakes := f.calls.Load(), f.wakes.Load(); calls != 1 || wakes != 0 {
				t.Fatalf("behind the stopped prompt: %d model calls and %d wakes, want 1 and none", calls, wakes)
			}
			if state := f.WireState(); state != string(SessionIdle) {
				t.Errorf("state = %q while nothing moves the session, want it at rest", state)
			}
			if _, err := f.ProcessInput(tripwireCtx(t), "go on", nil); err != nil {
				t.Fatalf("the next input: %v", err)
			}
			if f.wakes.Load() != 0 {
				if err := f.serveWake(t); err != nil {
					t.Fatalf("notification turn: %v", err)
				}
			}
			if n := notificationDeliveredCount(t, f.jobManager, "job_a"); n != 1 {
				t.Errorf("the notice was delivered %d times, want once", n)
			}
			if f.wakes.Load() != 0 || f.peekNotifications() != 0 {
				t.Errorf("after delivery: wakes = %d, owed = %d, want none", f.wakes.Load(), f.peekNotifications())
			}
		})
	}
}

// A job ended behind a stopped prompt, and the turn of the next input fails before
// it tells the notice. The session wakes once for it, also when the daemon was
// started again meanwhile.
func TestANoticeBehindAStoppedPromptGoesOutWhenTheNextInputFails(t *testing.T) {
	t.Parallel()
	for name, restart := range map[string]bool{"in the same daemon": false, "after a restart": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFailedReplySession(t, func(call int) error {
				if call == 1 {
					return refusedByProvider()
				}
				return nil
			})
			f.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {})
			f.hookRunner = stoppingHook(plugin.HookUserPromptSubmit)
			if _, err := f.ProcessInput(tripwireCtx(t), "Postgres", nil); err != nil {
				t.Fatalf("the stopped prompt: %v", err)
			}
			f.hookRunner = nil
			f.finishJob(t, "job_a")
			if restart {
				f.restart(t)
				f.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {})
			}
			if calls, wakes := f.calls.Load(), f.wakes.Load(); calls != 1 || wakes != 0 {
				t.Fatalf("behind the stopped prompt: %d model calls and %d wakes, want 1 and none", calls, wakes)
			}
			if _, err := f.ProcessInput(tripwireCtx(t), "go on", nil); err == nil {
				t.Fatal("setup: the turn of the next input did not fail")
			}
			if wakes := f.wakes.Load(); wakes != 1 {
				t.Fatalf("the session woke %d times behind the failed turn, want once", wakes)
			}
			if err := f.serveWake(t); err != nil {
				t.Fatalf("notification turn: %v", err)
			}
			if n := notificationDeliveredCount(t, f.jobManager, "job_a"); n != 1 {
				t.Errorf("the notice was delivered %d times, want once", n)
			}
			if f.wakes.Load() != 0 || f.peekNotifications() != 0 {
				t.Errorf("after delivery: wakes = %d, owed = %d, want none", f.wakes.Load(), f.peekNotifications())
			}
		})
	}
}

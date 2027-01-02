package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// The session's event buffer. These tests exist to cross it, so they name it
// rather than assuming: a test that emits fewer events than the buffer holds
// proves nothing about delivery discipline, and the entire default suite is in
// that position today.
const testEventBuffer = 256

func losslessTestSession(id string) *Session {
	return &Session{id: id, stream: newEventStream(testEventBuffer)}
}

func emitN(s *Session, n int) {
	for range n {
		s.sendEvent(events.WarningData{Message: "x"}, nil)
	}
}

// awaitWithin fails loudly if fn has not returned within the budget. A wedged
// producer and a slow machine are indistinguishable to a bare receive, and only
// one of them should be allowed to consume the package timeout.
func awaitWithin(t *testing.T, budget time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(budget):
		t.Fatalf("%s did not finish within %s", what, budget)
	}
}

// registerConsumer attaches an authoritative consumer and asserts the call
// RETURNS. That is half the contract: ConsumeEventsLossless registers and then
// drains on its own goroutine, so a caller can rely on the mark being in effect
// when it comes back. An implementation that blocked instead would leave every
// test below hanging until the package timeout, which reads as a flake rather
// than as the contract being broken.
func registerConsumer(t *testing.T, s *Session, consume func(events.SessionEvent)) {
	t.Helper()
	awaitWithin(t, 10*time.Second, "ConsumeEventsLossless returning once registered", func() {
		s.ConsumeEventsLossless(consume, func() {})
	})
	if !s.stream.hasConsumer() {
		t.Fatal("ConsumeEventsLossless returned without the session marked; events emitted now would still drop")
	}
}

// TestSessionWithNoConsumerDropsRatherThanWedging is the test the previous
// design could not have: it CROSSES the buffer.
//
// Every subagent and delegate session in production has an event channel that
// nothing ever reads -- children reach their parent through synchronous
// callbacks, and no code in this package receives on the channel at all. Their
// occupancy is therefore monotonic, so a feed that waits for a reader wedges
// each of them permanently once it fills.
//
// This is deliberately the shape no other test in the repo has. The scripted
// provider the default suite runs on emits orders of magnitude fewer events
// than a real model, so a delivery discipline that wedges every subagent in
// production passes the entire suite. The threshold has to be crossed on
// purpose or it is not covered at all.
func TestSessionWithNoConsumerDropsRatherThanWedging(t *testing.T) {
	t.Parallel()
	s := losslessTestSession("no-consumer")

	awaitWithin(t, 10*time.Second, "emitting past the buffer with nobody reading", func() {
		emitN(s, testEventBuffer*3)
	})

	if got := len(s.Events()); got != testEventBuffer {
		t.Fatalf("buffered %d events, want the buffer full at %d", got, testEventBuffer)
	}
}

func TestSessionCloseReleasesBlockedAuthoritativeEmitters(t *testing.T) {
	shortenCloseCascadeBudget(t, 20*time.Millisecond)

	s := losslessTestSession("close-wedged")
	s.subagents = newSubagentManager(nil)
	s.stream.authoritativeConsumer = true
	emitN(s, testEventBuffer)
	blocked := make(chan struct{})
	var blockedOnce sync.Once
	s.stream.testOnlyBlockedSendEntered = func() { blockedOnce.Do(func() { close(blocked) }) }

	emitterDone := make(chan struct{})
	go func() {
		defer close(emitterDone)
		s.sendEvent(events.WarningData{Message: "blocked"}, nil)
	}()
	select {
	case <-blocked:
	case <-time.After(10 * time.Second):
		t.Fatal("ordinary emitter did not reach the saturated channel")
	}

	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		s.close(context.Background(), closeOptions{forceTerminal: true})
	}()

	select {
	case <-closeDone:
	case <-time.After(10 * time.Second):
		t.Fatal("close remained blocked behind a saturated authoritative event channel")
	}
	select {
	case <-emitterDone:
	case <-time.After(10 * time.Second):
		t.Fatal("ordinary authoritative emitter remained blocked after close deadline")
	}
}

// A blocked authoritative send has to observe the session lifetime too, and for
// the same structural reason the notification hook did.
//
// The send parks holding eventStream.mu.RLock, and before a close publishes its budget
// the only things it selects on are the caller's context (context.Background()
// for every ordinary emit) and closeSignal (closed by close, off the same
// budget). In the daemon the goroutine parked there can be the input loop, and
// shutdown waits for that loop before it calls CloseForShutdown -- the only
// publisher of either. So without a lifetime arm the wait and the publisher are
// each waiting on the other.
func TestBlockedAuthoritativeSendReleasedByTheSessionLifetime(t *testing.T) {
	t.Parallel()
	owner, shutdown := context.WithCancel(context.Background())
	s := losslessTestSession("lifetime-release")
	s.sessionCtx = owner
	s.stream.authoritativeConsumer = true
	emitN(s, testEventBuffer)
	blocked := make(chan struct{})
	var blockedOnce sync.Once
	s.stream.testOnlyBlockedSendEntered = func() { blockedOnce.Do(func() { close(blocked) }) }

	emitterDone := make(chan struct{})
	go func() {
		defer close(emitterDone)
		s.sendEvent(events.WarningData{Message: "blocked"}, nil)
	}()
	testwait.Receive(t, "the ordinary emitter to reach the saturated channel", blocked)

	s.shutdown.budgetMu.RLock()
	published := s.shutdown.ctx
	s.shutdown.budgetMu.RUnlock()
	if published != nil {
		t.Fatal("a close budget was already published; this test covers the window before one exists")
	}

	shutdown()
	select {
	case <-emitterDone:
	case <-time.After(10 * time.Second):
		t.Fatal("a blocked authoritative send did not observe the session lifetime ending; " +
			"shutdown's wait on the goroutine parked here can never finish")
	}
}

// The lifetime arm must not cost round 1 its bounded delivery. Once a close has
// published its budget, THAT budget governs: close cancels the session context
// as its own step 2, so a send released by the lifetime instead would drop an
// event the budget still had time to deliver -- silently truncating the tail
// shutdown exists to flush.
func TestPublishedCloseBudgetOutranksTheSessionLifetimeForBlockedSends(t *testing.T) {
	t.Parallel()
	owner, shutdown := context.WithCancel(context.Background())
	s := losslessTestSession("budget-outranks-lifetime")
	s.sessionCtx = owner
	s.stream.authoritativeConsumer = true
	emitN(s, testEventBuffer)
	blocked := make(chan struct{})
	var blockedOnce sync.Once
	s.stream.testOnlyBlockedSendEntered = func() { blockedOnce.Do(func() { close(blocked) }) }

	// A live budget: t.Context() runs out only when this test does, so the
	// window round 1 opened for a wedged bridge is genuinely still open here.
	s.shutdown.budgetMu.Lock()
	s.shutdown.ctx = t.Context()
	s.shutdown.signal = make(chan struct{})
	s.shutdown.budgetMu.Unlock()

	type sendResult struct{ delivered bool }
	results := make(chan sendResult, 1)
	go func() {
		_, _, delivered := s.sendEventContext(context.Background(), events.WarningData{Message: "waiting on the budget"}, nil)
		results <- sendResult{delivered: delivered}
	}()
	select {
	case <-blocked:
	case <-time.After(10 * time.Second):
		t.Fatal("ordinary emitter did not reach the saturated channel")
	}

	// The lifetime ends first, exactly as it does inside close. The live budget
	// must still own the decision, so the event is delivered as soon as the
	// consumer takes one.
	shutdown()
	<-s.Events()

	select {
	case got := <-results:
		if !got.delivered {
			t.Fatal("a live close budget lost a blocked authoritative event to the session lifetime; " +
				"the bounded delivery window is gone")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("blocked authoritative send never returned after the consumer drained")
	}
}

// fillEventBuffer emits until the session's buffer is exactly at capacity.
// A session built through NewSession has already emitted during construction,
// so a fixed count would either leave room or park the filler itself.
func fillEventBuffer(s *Session) {
	for len(s.Events()) < cap(s.Events()) {
		s.sendEvent(events.WarningData{Message: "fill"}, nil)
	}
}

// A send ALREADY parked when a close begins captured its lifetime channel while
// no budget existed, so the "a published budget supersedes the lifetime" rule
// cannot reach it: close publishes the budget and then cancels the session
// context a few statements later (session_lifecycle.go, step 2), and that
// cancellation would otherwise drop an event the freshly published budget still
// had time to deliver.
//
// This is not a daemon-shutdown path. Every session NewSession or restore builds
// owns a cancellable context whether or not a LifetimeContext was supplied
// (session_init.go, session_restore.go), so it covers an ordinary Close: the clear that supersedes a
// session with a send parked on its full buffer, a one-shot run's close, any
// library close. The session here is therefore a real one, not the struct
// literal the other tests in this file use -- that one has no session context at
// all, which is exactly why it cannot see this.
func TestBudgetPublishedAfterAParkStillOwnsTheEvent(t *testing.T) {
	// The fixture leaves a full buffer with nothing draining, so the close this
	// session's cleanup runs would spend the shipped budget parked on its own
	// terminal boundary. What is under test is which deadline owns the event,
	// not how long the shipped one is.
	shortenCloseCascadeBudget(t, 20*time.Millisecond)

	s := newSession(t)
	s.stream.authoritativeConsumer = true
	fillEventBuffer(s)

	parked := make(chan struct{}, 2)
	s.stream.testOnlyBlockedSendEntered = func() {
		select {
		case parked <- struct{}{}:
		default:
		}
	}
	results := make(chan bool, 1)
	go func() {
		_, _, delivered := s.sendEventContext(context.Background(), events.WarningData{Message: "parked before the close"}, nil)
		results <- delivered
	}()
	select {
	case <-parked:
	case <-time.After(10 * time.Second):
		t.Fatal("ordinary emitter did not reach the saturated channel")
	}

	// Close's own order: publish the budget, then cancel the session context.
	s.shutdown.budgetMu.Lock()
	s.shutdown.ctx = t.Context()
	s.shutdown.budgetMu.Unlock()
	s.cancelFunc()

	// The parked send must come back to the freshly published budget rather
	// than leave on the lifetime, which is observable as a second park.
	select {
	case <-parked:
	case <-time.After(10 * time.Second):
		t.Fatal("a send parked before the close did not re-park on the budget the close published; " +
			"the 30s delivery window is gone for every already-parked send")
	}

	<-s.Events()
	select {
	case delivered := <-results:
		if !delivered {
			t.Fatal("a send parked before the close lost its event to the session lifetime; " +
				"the budget that close published still had its whole window left")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("blocked authoritative send never returned after the consumer drained")
	}
}

// A Notification hook that is ALREADY running when shutdown starts has to
// observe the shutdown. The hook runs synchronously on the goroutine that
// emitted the warning -- in the daemon that is the input loop shutdown waits
// for before it closes the session (cmd/evener/serve.go) -- so a hook holding
// a context nothing cancels spends its whole timeout inside the shutdown
// budget, delaying session cleanup and the rendezvous removal behind it.
func TestNotificationHookRunningAtShutdownIsInterrupted(t *testing.T) {
	shortenCloseCascadeBudget(t, 20*time.Millisecond)

	s := newSession(t)
	marker := t.TempDir() + "/hook-running"
	runner := hooks.NewRunner(nil, "test-model")
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		// exec replaces the shell, so the process the hook's context kills IS
		// the sleep. A forked sleep would outlive the killed shell still
		// holding the command's output pipe, and the run would wait for it.
		Command: "touch " + marker + " && exec sleep 30",
		Timeout: 30,
	})
	s.hookRunner = runner

	hookDone := make(chan struct{})
	go func() {
		defer close(hookDone)
		s.fireNotificationHook("warning", "")
	}()
	testwait.Until(t, "the notification hook command to start running", func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})

	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		s.CloseForShutdown()
	}()
	select {
	case <-closeDone:
	case <-time.After(10 * time.Second):
		t.Fatal("CloseForShutdown remained blocked behind a running notification hook")
	}
	select {
	case <-hookDone:
	case <-time.After(10 * time.Second):
		t.Fatal("notification hook running when shutdown started was not interrupted")
	}
}

// The other side of the same window: once the daemon's shutdown context is
// cancelled but before a close has published its budget, a warning must not
// start a NEW hook. Nothing is left to wait for one -- shutdown is already
// past the point where it would.
//
// The marker alone cannot pin this: exec.Cmd.Start refuses an already-cancelled
// context before it spawns anything, so the command stays untouched whether the
// decline happens here or four layers down. The dispatch is the discriminator --
// runAll announces HookStart before it runs the hook -- so a decline that stops
// being taken shows up as an announced hook.
func TestNotificationHookDeclinedOnceTheSessionLifetimeIsOver(t *testing.T) {
	t.Parallel()
	owner, shutdown := context.WithCancel(context.Background())
	s := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		AgentsDocPath:    t.TempDir() + "/no-personal-AGENTS.md",
		LifetimeContext:  owner,
	}))
	shutdown()

	s.shutdown.budgetMu.RLock()
	published := s.shutdown.ctx
	s.shutdown.budgetMu.RUnlock()
	if published != nil {
		t.Fatal("a close budget was already published; this test covers the window before one exists")
	}

	marker := t.TempDir() + "/hook-started"
	runner := hooks.NewRunner(nil, "test-model")
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: "touch " + marker,
		Timeout: 30,
	})
	dispatched := make(chan struct{}, 1)
	runner.SetEventCallbackContext(func(_ context.Context, kind events.EventKind, _ events.EventData) {
		if kind != events.EventHookStart {
			return
		}
		select {
		case dispatched <- struct{}{}:
		default:
		}
	})
	s.hookRunner = runner

	s.fireNotificationHook("warning after shutdown started", "")

	if len(dispatched) != 0 {
		t.Fatal("a warning emitted after the session lifetime ended dispatched a notification hook")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("expired session lifetime started notification hook; stat error = %v", err)
	}
}

func TestNotificationHookUsesCloseContextAndSkipsExpiredClose(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	runner := hooks.NewRunner(nil, "test-model")
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: "sleep 30",
		Timeout: 30,
	})
	s.hookRunner = runner

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	awaitWithin(t, 10*time.Second, "canceled notification hook", func() {
		s.runNotificationHook(ctx, "warning", "")
	})

	marker := t.TempDir() + "/hook-started"
	runner = hooks.NewRunner(nil, "test-model")
	runner.Add(plugin.HookNotification, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: "touch " + marker,
		Timeout: 30,
	})
	s.hookRunner = runner
	s.shutdown.ctx = ctx
	s.fireNotificationHook("expired warning", "")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("expired close started notification hook; stat error = %v", err)
	}
}

// TestAuthoritativeConsumerReceivesEveryEventPastTheBuffer is the other half:
// once something is draining and would be permanently wrong if it missed an
// event, nothing may be dropped -- including well past the buffer, and
// including while the consumer is slower than the producer.
func TestAuthoritativeConsumerReceivesEveryEventPastTheBuffer(t *testing.T) {
	t.Parallel()
	s := losslessTestSession("authoritative")
	const total = testEventBuffer * 4

	var mu sync.Mutex
	seen := 0
	registerConsumer(t, s, func(events.SessionEvent) {
		mu.Lock()
		seen++
		n := seen
		mu.Unlock()
		// Be slower than the producer for the first stretch, so the buffer
		// genuinely fills and the producer genuinely has to wait. Without
		// this the test could pass on a fast consumer that never lets the
		// channel back up.
		if n < testEventBuffer/8 {
			time.Sleep(time.Millisecond)
		}
	})

	awaitWithin(t, 30*time.Second, "emitting past the buffer with a slow consumer", func() {
		emitN(s, total)
	})

	s.stream.close()

	testwait.Until(t, "the consumer to drain every event", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return seen >= total
	})

	mu.Lock()
	defer mu.Unlock()
	if seen != total {
		t.Fatalf("consumer saw %d of %d events: the authoritative feed dropped %d", seen, total, total-seen)
	}
}

// TestConsumeEventsLosslessRejectsASecondConsumer pins the one-consumer rule.
// Two receivers on one channel split the stream, so each would silently see
// part of the history and believe it saw all of it.
// TestConsumeEventsLosslessRejectsANilOnDrained pins the guard that keeps the
// teardown wait from being skippable.
//
// The wait was a returned channel first, and a returned channel can be dropped:
// Go permits ignoring a non-error return, no linter here flags it, and
// `ConsumeEventsLossless(consume)` compiled cleanly while putting the shutdown
// crash straight back. Making it a parameter fixes that -- but only while nil is
// refused, because nil is the same omission wearing a different hat.
func TestConsumeEventsLosslessRejectsANilOnDrained(t *testing.T) {
	t.Parallel()
	s := losslessTestSession("nil-ondrained")
	defer func() {
		if recover() == nil {
			t.Fatal("a nil onDrained was accepted; the drain wait is skippable again")
		}
		// The session must not be left marked by a rejected registration: a
		// mark with no drain behind it wedges every emitter at 257.
		if s.stream.hasConsumer() {
			t.Fatal("a rejected registration still marked the session")
		}
	}()
	s.ConsumeEventsLossless(func(events.SessionEvent) {}, nil)
}

func TestConsumeEventsLosslessRejectsASecondConsumer(t *testing.T) {
	t.Parallel()
	s := losslessTestSession("double")
	registerConsumer(t, s, func(events.SessionEvent) {})

	// The budget matters as much as the recover: without the rejection the
	// second call does not return an error, it registers a second drain
	// goroutine that competes for the same channel. A bare recover would let a
	// regression read as a pass.
	recovered := make(chan any, 1)
	awaitWithin(t, 10*time.Second, "a second registration", func() {
		defer func() { recovered <- recover() }()
		s.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {})
	})
	if <-recovered == nil {
		t.Fatal("a second authoritative consumer was accepted; the stream would be split silently")
	}
}

// TestConsumeEventsLosslessOnAClosedSessionReturns keeps teardown ordering from
// hanging a caller that registers during shutdown, and pins that the closed
// session does not come away MARKED.
//
// Liveness alone does not pin the guard: without it the call still returns
// promptly, because ranging a closed channel ends immediately. What the guard
// actually buys is that authoritativeConsumer never becomes true on a session
// that can no longer deliver anything, so the flag continues to mean "something
// is draining this" rather than "something once asked to".
//
// The early return owes the caller onDrained just as much as the drain does,
// and that is asserted rather than assumed. This is the one path where the
// callback is invoked by the guard instead of by the loop, so it is also the one
// path where a missed onDrained is a single deleted line -- and the caller that
// misses it does not get an error, it waits forever. serve.go's teardown is
// exactly such a caller.
func TestConsumeEventsLosslessOnAClosedSessionReturns(t *testing.T) {
	t.Parallel()
	s := losslessTestSession("closed")
	s.stream.close()

	drained := make(chan struct{})
	awaitWithin(t, 10*time.Second, "registering on a closed session", func() {
		s.ConsumeEventsLossless(func(events.SessionEvent) {}, func() { close(drained) })
	})

	// Budgeted rather than a bare park: the guard fires onDrained synchronously,
	// so this is already closed, but a regression that reroutes the closed
	// session through the drain goroutine would make it merely late rather than
	// absent, and neither should be allowed to consume the package timeout.
	select {
	case <-drained:
	case <-time.After(10 * time.Second):
		t.Fatal("registering on a closed session never ran onDrained; a caller waiting on it waits forever")
	}

	if s.stream.hasConsumer() {
		t.Fatal("a closed session was marked as having an authoritative consumer")
	}
}

// TestPreparedSubagentGetsNoAuthoritativeConsumer pins the production claim the
// whole design rests on: a child session is safe BY CONSTRUCTION, not because
// someone remembered to leave it alone.
//
// Nothing in this package receives on a child's event channel -- a child
// reaches its parent through synchronous callbacks -- so if a child were ever
// marked as having an authoritative consumer, its emitters would wedge the
// moment its buffer filled. Registering is the only thing that can set the
// mark, and the spawn path does not register.
//
// It asserts on a REAL prepared subagent rather than a hand-built Session,
// because the claim is about the spawn path, not about the struct.
func TestPreparedSubagentGetsNoAuthoritativeConsumer(t *testing.T) {
	t.Parallel()
	parent := newTestSession(t)

	prepared := prepareStableChild(t, parent, delegateArgs{Task: "child task"})
	child := prepared.sub.sess
	defer child.Close()

	marked := child.stream.hasConsumer()
	if marked {
		t.Fatal("a spawned child is marked as having an authoritative consumer; nothing reads its channel, so it would wedge")
	}

	awaitWithin(t, 10*time.Second, "a spawned child emitting past its buffer", func() {
		emitN(child, testEventBuffer*2)
	})
}

// TestPreparedSubagentForwardsEventsToRootObserver pins the live event path
// used by a root daemon to project in-process descendants without consuming a
// child's event channel. The callback is installed before construction so the
// child's SESSION_START is observable too, and it must not make the child an
// authoritative consumer: nothing drains that channel.
func TestPreparedSubagentForwardsEventsToRootObserver(t *testing.T) {
	t.Parallel()
	parent := newTestSession(t)
	var observed []events.SessionEvent
	parent.SetDescendantEventFunc(func(event events.SessionEvent) {
		observed = append(observed, event)
	})

	prepared := prepareStableChild(t, parent, delegateArgs{Task: "child task"})
	child := prepared.sub.sess
	defer child.Close()

	child.sendEvent(events.AssistantTextDeltaData{Delta: "live"}, nil)

	foundStart := false
	foundDelta := false
	for _, event := range observed {
		if event.SessionID != child.ID() {
			t.Fatalf("observed event session = %q, want child %q", event.SessionID, child.ID())
		}
		switch event.Kind {
		case events.EventSessionStart:
			foundStart = true
			start, ok := event.Data.(events.SessionStartData)
			if !ok {
				t.Fatalf("descendant SessionStart payload type = %T", event.Data)
			}
			if start.CurrentWork == nil || start.CurrentWork.Tasks == nil {
				t.Fatalf("descendant SessionStart CurrentWork = %+v, want authoritative task seed", start.CurrentWork)
			}
			if start.TaskStoreOwnerSessionID != child.ID() {
				t.Fatalf("descendant SessionStart owner = %q, want child %q", start.TaskStoreOwnerSessionID, child.ID())
			}
		case events.EventAssistantTextDelta:
			foundDelta = true
		}
	}
	if !foundStart || !foundDelta {
		t.Fatalf("observed child events: start=%v delta=%v; want both", foundStart, foundDelta)
	}
	marked := child.stream.hasConsumer()
	if marked {
		t.Fatal("descendant event observation marked the child as having an authoritative consumer")
	}
	foundBufferedDelta := false
	for len(child.Events()) > 0 {
		if event := <-child.Events(); event.Kind == events.EventAssistantTextDelta {
			foundBufferedDelta = true
		}
	}
	if !foundBufferedDelta {
		t.Fatal("descendant observation consumed the child's own event stream")
	}
}

// TestSessionConstructionStaysWellInsideTheBuffer pins the one window the
// design cannot close.
//
// A session emits SESSION_START and its construction diagnostics from inside
// NewSession, so those events necessarily precede any consumer: nothing can
// attach to a session that does not exist yet. They are not lost -- they sit in
// the buffer and are delivered the moment the daemon attaches -- but only
// because construction emits far fewer than a bufferful. That is a real
// dependency, and it is the kind that rots silently: a future feature that
// emits per plugin, per MCP server or per skill at construction could approach
// it, and the resulting loss would look like a daemon that started up missing
// its own history.
//
// The margin is asserted rather than assumed. If this fails, the fix is to
// raise the buffer or to attach earlier, not to relax the bound.
func TestSessionConstructionStaysWellInsideTheBuffer(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	buffered := len(s.Events())
	if buffered == 0 {
		t.Fatal("construction emitted nothing; this test would pass against a session that never starts")
	}
	// A quarter of the buffer is the alarm threshold, not the contract. Well
	// under it today; crossing it means the pre-attach window has become worth
	// designing around.
	if limit := testEventBuffer / 4; buffered >= limit {
		t.Fatalf("construction emitted %d events, within reach of the %d-deep buffer (alarm at %d): "+
			"events emitted before a consumer can attach are at risk", buffered, testEventBuffer, limit)
	}
}

// runServeProbes asks for accepted work the way the serve loop does before it
// waits for a wake, the start path first, until neither path has any.
func runServeProbes(t *testing.T, sess *Session) {
	t.Helper()
	sess.SetClientMutationStartWakeFunc(func() {})
	ctx := tripwireCtx(t)
	for {
		_, ran, err := sess.ProcessClientMutationStart(ctx, nil)
		if err == nil && !ran {
			_, ran, err = sess.ProcessPendingUserInput(ctx, nil)
		}
		if err != nil {
			t.Fatalf("run accepted input: %v", err)
		}
		if !ran {
			return
		}
	}
}

// answers scripts a model that gives first to its first request, if set, and
// ends every other turn at once.
func answers(first func(llm.Request) llm.Response) []func(llm.Request) llm.Response {
	done := func(llm.Request) llm.Response { return agenttest.FinalResponse("done") }
	steps := slices.Repeat([]func(llm.Request) llm.Response{done}, 8)
	if first != nil {
		steps[0] = first
	}
	return steps
}

func newOrderTestSession(t *testing.T, dir string, first func(llm.Request) llm.Response) *Session {
	t.Helper()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{StateDir: dir}), withSteps(answers(first)...))
	sess.SetClientMutationStartWakeFunc(func() {})
	return sess
}

// restoreOrderTestSession opens the session a dead daemon left in dir.
func restoreOrderTestSession(t *testing.T, dir, id string, first func(llm.Request) llm.Response) *Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("load the session: %v", err)
	}
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", answers(first)...))
	restored, err := RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta,
		RestoreSessionConfig{StateDir: dir, testOnly: sharingHostProbe(testConfig{})})
	if err != nil {
		t.Fatalf("restore the session: %v", err)
	}
	t.Cleanup(restored.Close)
	return restored
}

func startMutation(t *testing.T, sess *Session, text string) {
	t.Helper()
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-" + text,
		Input:            []appwire.InputItem{{Type: "text", Text: text}},
	}); err != nil {
		t.Fatalf("turn/start %q: %v", text, err)
	}
}

func assertRanInOrder(t *testing.T, sess *Session, want ...string) {
	t.Helper()
	var ran []string
	for _, turn := range sess.hydrateResidentTurns(func(turn schema.Turn) bool { return turn.Kind == schema.TurnUserInput }) {
		ran = append(ran, turn.Message.Text())
	}
	if !slices.Equal(ran, want) {
		t.Fatalf("messages ran in the order %q, want the order they were accepted in %q", ran, want)
	}
	if snapshot := sess.clientMutations.Snapshot(); snapshot.ActiveTurnID != "" || len(snapshot.InputQueue) != 0 || len(snapshot.PendingExecutions) != 0 {
		t.Fatalf("accepted input is left over: active=%q queue=%d pending=%d", snapshot.ActiveTurnID, len(snapshot.InputQueue), len(snapshot.PendingExecutions))
	}
}

func TestAcceptedMessagesRunInTheOrderTheyWereAccepted(t *testing.T) {
	t.Parallel()

	t.Run("a start behind the turn a dead daemon left", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		startMutation(t, crashed, "running")
		if _, err := crashed.SimulateCrashMidExecutionForTest(); err != nil {
			t.Fatalf("leave the turn running: %v", err)
		}
		queueOneMutation(t, crashed, "cm-before", "before")
		crashed.Close()

		var restored *Session
		restored = restoreOrderTestSession(t, dir, crashed.ID(), func(llm.Request) llm.Response {
			startMutation(t, restored, "start")
			queueOneMutation(t, restored, "cm-after", "after")
			queueOneMutation(t, restored, "cm-last", "last")
			return agenttest.FinalResponse("done")
		})

		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "running", "before", "start", "after", "last")
	})

	t.Run("a start beside a turn the daemon began on its own", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			queueOneMutation(t, sess, "cm-after", "after")
			return agenttest.FinalResponse("done")
		})
		enqueueCompletedJobNotification(t, sess, "finished-job")
		startMutation(t, sess, "start")

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
			t.Fatalf("run the notification: %v", err)
		}
		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "start", "after")
	})

	t.Run("an answer given while the turn that asked is ending", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
		})
		asked := false
		sess.cfg.testOnly.afterCommunicateBoundary = func(s *Session) {
			if asked {
				return
			}
			asked = true
			startMutation(t, s, "answer")
			queueOneMutation(t, s, "cm-after", "after")
		}
		startMutation(t, sess, "asks")

		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "asks", "answer", "after")
	})

	t.Run("a start behind a message still in the queue", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		queueOneMutation(t, sess, "cm-before", "before")
		startMutation(t, sess, "start")

		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "before", "start")
	})

	// A Stop parked the queue, so the message that lets it go runs ahead of it.
	t.Run("a start that releases a parked queue", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		queueOneMutation(t, sess, "cm-parked", "parked")
		if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
			t.Fatalf("stop: %v", err)
		}
		startMutation(t, sess, "start")
		queueOneMutation(t, sess, "cm-after", "after")

		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "start", "parked", "after")
	})
}

func steerMutation(t *testing.T, sess *Session, text string) {
	t.Helper()
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-" + text,
		Input:            []appwire.InputItem{{Type: "text", Text: text}},
	}); err != nil {
		t.Fatalf("turn/steer %q: %v", text, err)
	}
}

// messagesByTurn is what reached the model from outside, in the order the
// transcript recorded it and grouped by the turn that took it.
func messagesByTurn(t *testing.T, sess *Session) [][]schema.Turn {
	t.Helper()
	var turns [][]schema.Turn
	for _, entry := range transcriptTurnsOf(t, sess) {
		if entry.Kind != schema.TurnUserInput && (entry.Kind != schema.TurnSteering || entry.ClientMutationID == "") {
			continue
		}
		if last := len(turns) - 1; last >= 0 && turns[last][0].TurnID == entry.TurnID {
			turns[last] = append(turns[last], entry)
		} else {
			turns = append(turns, []schema.Turn{entry})
		}
	}
	return turns
}

// assertTurnsSaid checks what each turn took: each want is one turn's messages
// in their order.
func assertTurnsSaid(t *testing.T, sess *Session, want ...[]string) {
	t.Helper()
	var said [][]string
	for _, turn := range messagesByTurn(t, sess) {
		var texts []string
		for _, entry := range turn {
			texts = append(texts, entry.Message.Text())
		}
		said = append(said, texts)
	}
	if !slices.EqualFunc(said, want, slices.Equal[[]string]) {
		t.Fatalf("turns took the messages %q, want %q", said, want)
	}
	if snapshot := sess.clientMutations.Snapshot(); snapshot.ActiveTurnID != "" || len(snapshot.InputQueue) != 0 || len(snapshot.PendingExecutions) != 0 {
		t.Fatalf("accepted input is left over: active=%q queue=%d pending=%d", snapshot.ActiveTurnID, len(snapshot.InputQueue), len(snapshot.PendingExecutions))
	}
}

// Steering no turn took runs before what was sent after it, in a turn of its
// own, and rides in the turn of what was sent before it.
func TestLeftoverSteeringRunsInTheOrderItWasAccepted(t *testing.T) {
	t.Parallel()

	t.Run("a queue drained as steering ahead of a message queued after it", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			queueOneMutation(t, sess, "cm-waiting", "waiting")
			if _, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
				ClientMutationID:      "cm-drain",
				ExpectedQueueRevision: sess.clientMutations.Snapshot().QueueRevision,
			}); err != nil {
				t.Errorf("drain the queue: %v", err)
			}
			queueOneMutation(t, sess, "cm-after", "after")
			return agenttest.FinalResponse("done")
		})
		startMutation(t, sess, "running")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"running"}, []string{"waiting"}, []string{"after"})
	})

	t.Run("a steer between two queued messages", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			queueOneMutation(t, sess, "cm-before", "before")
			steerMutation(t, sess, "steer")
			queueOneMutation(t, sess, "cm-after", "after")
			return agenttest.FinalResponse("done")
		})
		startMutation(t, sess, "running")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"running"}, []string{"before", "steer"}, []string{"after"})
	})

	t.Run("a steer ahead of a start", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		steerMutation(t, sess, "steer")
		startMutation(t, sess, "start")
		if state := sess.WireState(); appwire.IsRestingThreadStatus(state) {
			t.Fatalf("a session with a start to run reads %q", state)
		}

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"steer"}, []string{"start"})
	})

	t.Run("a steer behind a start", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		startMutation(t, sess, "start")
		steerMutation(t, sess, "steer")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"start", "steer"})
	})

	t.Run("after a crash", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		steerMutation(t, crashed, "steer")
		queueOneMutation(t, crashed, "cm-after", "after")
		restored := restoreOrderTestCrash(t, crashed, dir)

		runServeProbes(t, restored)
		assertTurnsSaid(t, restored, []string{"steer"}, []string{"after"})
	})

	// A Stop parked everything, so the message that lets it go runs ahead of it.
	t.Run("a start that releases parked steering", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		steerMutation(t, sess, "steer")
		queueOneMutation(t, sess, "cm-parked", "parked")
		if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
			t.Fatalf("stop: %v", err)
		}
		startMutation(t, sess, "start")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"start", "steer"}, []string{"parked"})
	})

	// A store an older daemon wrote does not always say when a message was
	// accepted. The queued message then goes first, as it did for that daemon.
	for side, forget := range map[string]func(*mutationstore.Snapshot){
		"queued message": func(snapshot *mutationstore.Snapshot) {
			record := snapshot.Journal["cm-queued"]
			record.StableTurnID = ""
			snapshot.Journal["cm-queued"] = record
		},
		"steer": func(snapshot *mutationstore.Snapshot) {
			record, pending := snapshot.Journal["cm-steer"], snapshot.PendingExecutions["cm-steer"]
			record.StableTurnID, pending.TurnID = "turn_legacy", "turn_legacy"
			snapshot.Journal["cm-steer"], snapshot.PendingExecutions["cm-steer"] = record, pending
		},
	} {
		t.Run("no place saved for the "+side, func(t *testing.T) {
			t.Parallel()
			sess := newOrderTestSession(t, t.TempDir(), nil)
			steerMutation(t, sess, "steer")
			queueOneMutation(t, sess, "cm-queued", "queued")
			if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
				forget(snapshot)
				return nil
			}); err != nil {
				t.Fatalf("write the older store: %v", err)
			}

			runServeProbes(t, sess)
			assertTurnsSaid(t, sess, []string{"queued", "steer"})
		})
	}

	// Another session's message is not the person's: it opens a turn only when
	// nothing the person sent waits for one.
	t.Run("another session's message behind a message queued after it", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		acceptPeerMessageForTest(t, sess, peerMessageForTest("cm-peer", "peer"))
		queueOneMutation(t, sess, "cm-queued", "queued")

		runServeProbes(t, sess)
		turns := messagesByTurn(t, sess)
		if len(turns) != 1 || len(turns[0]) != 2 || turns[0][0].Message.Text() != "queued" || turns[0][1].SteeringSource != events.SteeringSourcePeer {
			t.Fatalf("the messages took %d turns, want one: the person's, with the other session's behind it", len(turns))
		}
	})

	// A steer the transcript holds and the store could not mark waits for no
	// turn, so nothing waits for it.
	t.Run("a recorded steer the store did not mark", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		steerMutation(t, sess, "steer")
		queueOneMutation(t, sess, "cm-queued", "queued")
		recordSteerWithFailedIncorporation(t, sess, "cm-steer")

		queued, err := sess.popQueueHeadRefusingPoison()
		if err != nil || queued.ClientMutationID != "cm-queued" {
			t.Fatalf("the message behind the recorded steer: claimed %q, %v", queued.ClientMutationID, err)
		}
	})

	// A steer the disk alone refused waits for the next wake; the message behind
	// it does not.
	t.Run("a steer the disk refused", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		refusal := refuseSteerAppends(sess, "cm-steer")
		refusal.refuse.Store(true)
		steerMutation(t, sess, "steer")
		queueOneMutation(t, sess, "cm-queued", "queued")
		if _, _, err := sess.ProcessPendingUserInput(tripwireCtx(t), nil); err == nil {
			t.Fatal("the refused steer's turn reported no failure")
		}
		if turnID, ran, err := sess.ProcessPendingUserInput(tripwireCtx(t), nil); err != nil || !ran {
			t.Fatalf("the message behind the refused steer: turn %q, ran=%v, %v", turnID, ran, err)
		}
		refusal.refuse.Store(false)
		sess.wakeForPendingSteering()

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"queued"}, []string{"steer"})
	})
}

// A start that waits is a message that waits: steering the queue takes it along
// in its place, unless it has a turn of its own to open.
func TestDrainKeepsWaitingStartsInTheOrderTheyWereAccepted(t *testing.T) {
	t.Parallel()
	const all = "before\n\nstart\n\nbetween\n\nsteer"
	sendAll := func(t *testing.T, sess *Session) {
		t.Helper()
		queueOneMutation(t, sess, "cm-before", "before")
		startMutation(t, sess, "start")
		queueOneMutation(t, sess, "cm-between", "between")
		receipt := drainMutation(t, sess, sess.clientMutations.Snapshot().QueueRevision, "steer")
		if want := []string{"cm-before", "cm-start", "cm-between"}; !slices.Equal(receipt.ConsumedClientMutationIDs, want) {
			t.Errorf("the drain reports %q as taken, want %q", receipt.ConsumedClientMutationIDs, want)
		}
	}

	t.Run("after the last model call of the turn that runs", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			sendAll(t, sess)
			return agenttest.FinalResponse("done")
		})
		startMutation(t, sess, "running")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"running"}, []string{all})
		said := messagesByTurn(t, sess)[1][0]
		if want := []string{"client:cm-before", "client:cm-between", "client:cm-drain", "client:cm-start"}; !slices.Equal(said.ConversationInputIDs, want) {
			t.Fatalf("the steered words name the messages %q, want %q", said.ConversationInputIDs, want)
		}
	})

	t.Run("into the turn that runs", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			sendAll(t, sess)
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "call-1", Name: "missing_tool", Arguments: []byte(`{}`)})
		})
		startMutation(t, sess, "running")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"running", all})
	})

	t.Run("a start with nothing ahead of it", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		startMutation(t, sess, "start")
		queueOneMutation(t, sess, "cm-after", "after")
		drainMutation(t, sess, sess.clientMutations.Snapshot().QueueRevision, "steer")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"start", "after\n\nsteer"})
	})

	t.Run("a start no turn runs ahead of", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		sendAll(t, sess)

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{all})
	})

	t.Run("the reply to a question", func(t *testing.T) {
		t.Parallel()
		reply := sysmsg.AnswersMarker + "\nyes"
		sess := newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
		})
		asked := false
		sess.cfg.testOnly.afterCommunicateBoundary = func(s *Session) {
			if asked {
				return
			}
			asked = true
			if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
				ClientMutationID: "cm-reply",
				Input:            []appwire.InputItem{{Type: "text", Text: reply}},
			}); err != nil {
				t.Errorf("answer: %v", err)
			}
			queueOneMutation(t, s, "cm-after", "after")
			drainMutation(t, s, s.clientMutations.Snapshot().QueueRevision, "steer")
		}
		startMutation(t, sess, "asks")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"asks"}, []string{reply, "after\n\nsteer"})
	})

	t.Run("a start accepted last, by a drain without words", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			queueOneMutation(t, sess, "cm-before", "before")
			startMutation(t, sess, "start")
			drainMutation(t, sess, sess.clientMutations.Snapshot().QueueRevision, "")
			return agenttest.FinalResponse("done")
		})
		startMutation(t, sess, "running")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"running"}, []string{"before\n\nstart"})
	})

	t.Run("a spoken start", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		var heard *appwire.VoicePresentationContext
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			heard = voicePresentationFixture(sess.ID())
			if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
				ClientMutationID: "cm-spoken",
				Input:            []appwire.InputItem{{Type: "text", Text: "spoken", VoicePresentation: heard}},
			}); err != nil {
				t.Errorf("speak: %v", err)
			}
			queueOneMutation(t, sess, "cm-after", "after")
			drainMutation(t, sess, sess.clientMutations.Snapshot().QueueRevision, "steer")
			return agenttest.FinalResponse("done")
		})
		startMutation(t, sess, "running")

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"running"}, []string{"spoken", "after\n\nsteer"})
		if said := messagesByTurn(t, sess)[1][0]; !reflect.DeepEqual(said.VoicePresentation, heard) {
			t.Fatalf("the spoken words carry the evidence %+v, want %+v", said.VoicePresentation, heard)
		}
	})

	// It named its turn when it was accepted, and its sender follows that turn. A
	// turn that a restarted daemon begins on its own comes first and takes nothing
	// from it.
	t.Run("a start for a session at rest", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		scheduled, err := crashed.AcceptClientMutationStart(appwire.TurnStartParams{
			ClientMutationID: "cm-scheduled",
			Input:            []appwire.InputItem{{Type: "text", Text: "scheduled"}},
			RequireIdle:      true,
		})
		if err != nil {
			t.Fatalf("start the scheduled run: %v", err)
		}
		crashed.Close()

		var restored *Session
		restored = restoreOrderTestSession(t, dir, crashed.ID(), func(llm.Request) llm.Response {
			queueOneMutation(t, restored, "cm-after", "after")
			drainMutation(t, restored, restored.clientMutations.Snapshot().QueueRevision, "steer")
			return agenttest.FinalResponse("done")
		})
		markServed(t, restored)
		restored.SetClientMutationStartWakeFunc(func() {})
		enqueueCompletedJobNotification(t, restored, "finished-job")
		if _, err := restored.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
			t.Fatalf("run the notification: %v", err)
		}
		runServeProbes(t, restored)
		assertTurnsSaid(t, restored, []string{"scheduled"}, []string{"after\n\nsteer"})
		if ran := messagesByTurn(t, restored)[0][0].TurnID; ran != scheduled.Turn.ID {
			t.Fatalf("the scheduled words ran in turn %q, want %q, which their sender follows", ran, scheduled.Turn.ID)
		}
	})
}

// A daemon can die when it has reserved the messages of a drain and has not
// steered them. The drain sent again takes them along, and each is said once.
func TestADrainCutOffWithItsDaemonIsCarriedOutWhenItIsSentAgain(t *testing.T) {
	t.Parallel()
	dir, image := t.TempDir(), t.TempDir()
	crashed := newOrderTestSession(t, dir, nil)
	queueOneMutation(t, crashed, "cm-queued", "queued")
	startMutation(t, crashed, "start")
	drain := appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "cm-drain",
		ExpectedQueueRevision: crashed.clientMutations.Snapshot().QueueRevision,
		Input:                 []appwire.InputItem{{Type: "text", Text: "steer"}},
	}
	crashed.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		copyCrashImage(t, dir, image)
		return errors.New("the daemon died")
	}
	if _, err := crashed.AcceptClientMutationDrainAsSteer(drain); err == nil {
		t.Fatal("the drain was applied, want it cut off")
	}
	crashed.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	crashed.Close()

	restored := restoreOrderTestSession(t, image, crashed.ID(), nil)
	drained, err := restored.AcceptClientMutationDrainAsSteer(drain)
	if taken := []string{"cm-queued", "cm-start"}; err != nil || !slices.Equal(drained.Receipt.ConsumedClientMutationIDs, taken) {
		t.Fatalf("the drain sent again took %q, %v, want %q", drained.Receipt.ConsumedClientMutationIDs, err, taken)
	}
	runServeProbes(t, restored)
	assertTurnsSaid(t, restored, []string{"queued\n\nstart\n\nsteer"})
}

// A start a drain took along is settled like the queued messages beside it. The
// client that sent it learns so after the daemon is gone, and its words run once.
func TestAStartTakenByADrainIsSettledForItsClientAfterARestart(t *testing.T) {
	t.Parallel()
	taken := []string{"cm-queued", "cm-start"}
	assertSettled := func(t *testing.T, receipts []appwire.MutationReceipt) {
		t.Helper()
		if len(receipts) != len(taken) {
			t.Fatalf("receipts = %+v, want one for each of %q", receipts, taken)
		}
		for i, receipt := range receipts {
			if receipt.ClientMutationID != taken[i] || receipt.Disposition != appwire.MutationDispositionApplied ||
				receipt.ProjectionState != appwire.MutationProjectionRemoved || receipt.TurnID != "" {
				t.Errorf("receipt = %+v, want %q applied and removed, with no turn of its own", receipt, taken[i])
			}
		}
	}

	for name, ran := range map[string]bool{"before the steered words ran": false, "after the steered words ran": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, image := t.TempDir(), t.TempDir()
			crashed := newOrderTestSession(t, dir, nil)
			queueOneMutation(t, crashed, "cm-queued", "queued")
			startMutation(t, crashed, "start")
			drainMutation(t, crashed, crashed.clientMutations.Snapshot().QueueRevision, "steer")
			if ran {
				runServeProbes(t, crashed)
			}
			copyCrashImage(t, dir, image)
			crashed.Close()

			saved, err := ReadPersistedClientMutationStatus(image, crashed.ID(), taken)
			if err != nil {
				t.Fatalf("read the receipts with no daemon: %v", err)
			}
			assertSettled(t, saved)

			restored := restoreOrderTestSession(t, image, crashed.ID(), nil)
			assertSettled(t, restored.ClientMutationStatus(taken))
			again, err := restored.AcceptClientMutationStart(appwire.TurnStartParams{
				ClientMutationID: "cm-start",
				Input:            []appwire.InputItem{{Type: "text", Text: "start"}},
			})
			if err != nil {
				t.Fatalf("send the start again: %v", err)
			}
			if again.Receipt.Disposition != appwire.MutationDispositionReplayed || again.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
				t.Errorf("the start sent again is answered %+v, want replayed and removed", again.Receipt)
			}

			runServeProbes(t, restored)
			assertTurnsSaid(t, restored, []string{"queued\n\nstart\n\nsteer"})
			assertSettled(t, restored.ClientMutationStatus(taken))
		})
	}
}

func TestHeadlessLeftoverSteeringRunsInTheOrderItWasAccepted(t *testing.T) {
	t.Parallel()
	actor := schema.SessionActor{Kind: "human"}
	steer := func(t *testing.T, store *HeadlessClientMutationStore) {
		t.Helper()
		if _, err := store.AcceptTurnSteer(appwire.TurnSteerParams{
			ClientMutationID: "steer", ExpectedInstanceID: headlessSessionID, Input: headlessTextInput("steer"),
		}, actor); err != nil {
			t.Fatal(err)
		}
	}
	queue := func(t *testing.T, store *HeadlessClientMutationStore) {
		t.Helper()
		if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
			ClientMutationID: "queue", ExpectedInstanceID: headlessSessionID, Input: headlessTextInput("queue"),
		}, actor); err != nil {
			t.Fatal(err)
		}
	}
	start := func(t *testing.T, store *HeadlessClientMutationStore) {
		t.Helper()
		acceptHeadlessStart(t, store, "start", "start", false)
	}
	type send = func(*testing.T, *HeadlessClientMutationStore)
	for name, tc := range map[string]struct {
		sent []send
		want []HeadlessInputKind
	}{
		"a steer before a queued message": {sent: []send{steer, queue}, want: []HeadlessInputKind{HeadlessInputSteering, HeadlessInputQueue}},
		"a steer after a queued message":  {sent: []send{queue, steer}, want: []HeadlessInputKind{HeadlessInputQueue}},
		"a steer before a start":          {sent: []send{steer, start}, want: []HeadlessInputKind{HeadlessInputSteering, HeadlessInputStart}},
		"a steer after a start":           {sent: []send{start, steer}, want: []HeadlessInputKind{HeadlessInputStart}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
			for _, message := range tc.sent {
				message(t, store)
			}
			var ran []HeadlessInputKind
			for {
				claim, ok, err := store.ClaimNextTurn(false)
				if err != nil {
					t.Fatal(err)
				}
				if !ok {
					break
				}
				ran = append(ran, claim.Kind)
				if err := store.IncorporateClaim(claim); err != nil {
					t.Fatal(err)
				}
				if err := store.CompleteTurn(claim, "terminal"); err != nil {
					t.Fatal(err)
				}
			}
			if !slices.Equal(ran, tc.want) {
				t.Fatalf("claims ran as %v, want %v", ran, tc.want)
			}
		})
	}
}

// A Stop parks what waited behind the turn it ended. A start behind a parked
// message waits with it, and behind the start that lets them all go.
func TestAStartWaitsBehindWhatAStopParked(t *testing.T) {
	t.Parallel()

	stopped := func(t *testing.T, sent ...func(*Session)) (*Session, string) {
		t.Helper()
		dir := t.TempDir()
		sess := newOrderTestSession(t, dir, nil)
		startMutation(t, sess, "running")
		if _, err := sess.SimulateCrashMidExecutionForTest(); err != nil {
			t.Fatalf("leave the turn running: %v", err)
		}
		for _, send := range sent {
			send(sess)
		}
		if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
			t.Fatalf("stop: %v", err)
		}
		return sess, dir
	}
	queued := func(sess *Session) { queueOneMutation(t, sess, "cm-parked", "parked") }
	steered := func(sess *Session) { steerMutation(t, sess, "steer") }
	started := func(sess *Session) { startMutation(t, sess, "start") }

	for name, tc := range map[string]struct {
		sent    []func(*Session)
		release func(*testing.T, *Session)
		want    [][]string
	}{
		"released by a start": {
			sent:    []func(*Session){queued, started},
			release: func(t *testing.T, sess *Session) { startMutation(t, sess, "again") },
			want:    [][]string{{"running"}, {"again"}, {"parked"}, {"start"}},
		},
		"released by a queued message": {
			sent:    []func(*Session){queued, started},
			release: func(t *testing.T, sess *Session) { queueOneMutation(t, sess, "cm-again", "again") },
			want:    [][]string{{"running"}, {"parked"}, {"start"}, {"again"}},
		},
		"behind a steer, released by a start": {
			sent:    []func(*Session){steered, started},
			release: func(t *testing.T, sess *Session) { startMutation(t, sess, "again") },
			want:    [][]string{{"running"}, {"again", "steer"}, {"start"}},
		},
		"when the parked message is cancelled": {
			sent: []func(*Session){queued, started},
			release: func(t *testing.T, sess *Session) {
				if _, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: "cancel"}); err != nil {
					t.Fatalf("cancel: %v", err)
				}
			},
			want: [][]string{{"running"}, {"start"}},
		},
	} {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restart=%t", name, restart), func(t *testing.T) {
				t.Parallel()
				sess, dir := stopped(t, tc.sent...)
				if restart {
					sess = restoreOrderTestCrash(t, sess, dir)
				}
				if state := sess.WireState(); !appwire.IsRestingThreadStatus(state) {
					t.Fatalf("a session whose input a Stop parked reads %q", state)
				}
				runServeProbes(t, sess)
				if turns := messagesByTurn(t, sess); len(turns) != 1 {
					t.Fatalf("%d turns ran before the person spoke again, want only the stopped one", len(turns))
				}

				tc.release(t, sess)
				runServeProbes(t, sess)
				assertTurnsSaid(t, sess, tc.want...)
			})
		}
	}

	t.Run("a start ahead of the parked messages runs", func(t *testing.T) {
		t.Parallel()
		sess, _ := stopped(t, started, queued)

		runServeProbes(t, sess)
		if turns := messagesByTurn(t, sess); len(turns) != 2 || turns[1][0].Message.Text() != "start" {
			t.Fatalf("%d turns ran, want the stopped one and the start's", len(turns))
		}
	})
}

func TestHeadlessStartWaitsBehindWhatAStopParked(t *testing.T) {
	t.Parallel()
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	claim := func() string {
		t.Helper()
		claimed, ok, err := store.ClaimNextTurn(false)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return ""
		}
		if err := store.IncorporateClaim(claimed); err != nil {
			t.Fatal(err)
		}
		if err := store.CompleteTurn(claimed, "terminal"); err != nil {
			t.Fatal(err)
		}
		return claimed.ClientMutationID
	}
	if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{
		ClientMutationID: "parked", ExpectedInstanceID: headlessSessionID, Input: headlessTextInput("parked"),
	}, schema.SessionActor{Kind: "human"}); err != nil {
		t.Fatal(err)
	}
	acceptHeadlessStart(t, store, "start", "start", false)
	if err := store.Store().Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.QueueHeld, snapshot.ActiveTurnID = true, ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if ran := claim(); ran != "" {
		t.Fatalf("%q ran out of a parked store", ran)
	}
	acceptHeadlessStart(t, store, "again", "again", false)
	if ran := []string{claim(), claim(), claim(), claim()}; !slices.Equal(ran, []string{"again", "parked", "start", ""}) {
		t.Fatalf("claims ran as %q", ran)
	}
}

// restoreOrderTestCrash restores crashed from the files it has written so far.
func restoreOrderTestCrash(t *testing.T, crashed *Session, dir string) *Session {
	t.Helper()
	image := t.TempDir()
	copyCrashImage(t, dir, image)
	crashed.Close()
	meta, err := schema.LoadSessionMeta(image, crashed.ID())
	if err != nil {
		t.Fatalf("load the session: %v", err)
	}
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", answers(nil)...))
	restored, err := RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(image), meta,
		RestoreSessionConfig{StateDir: image, testOnly: sharingHostProbe(testConfig{})})
	if err != nil {
		t.Fatalf("restore the session: %v", err)
	}
	t.Cleanup(restored.Close)
	return restored
}

// borrowProbeStrategy parks at AfterAction entry so a test can run an
// asynchronous attention mutation against the history it was handed, then
// reads that history. It records the exact slice it received so the test can
// assert the snapshot AfterAction saw did not move underneath it; read is the
// total text width it observed, which must match the original snapshot.
type borrowProbeStrategy struct {
	spyStrategy
	entered chan struct{}
	proceed chan struct{}
	got     []schema.Turn
	read    int
}

func (b *borrowProbeStrategy) AfterAction(_ context.Context, history []schema.Turn, _ *llm.Client) error {
	b.got = history
	close(b.entered)
	<-b.proceed
	// Read every turn. Without the snapshot copy this read races a concurrent
	// attention replacement or removal on the same backing array.
	for _, turn := range history {
		b.read += len(turn.Message.Text())
	}
	return nil
}

// newBorrowProbeSession builds a session whose sole strategy is probe.
func newBorrowProbeSession(t *testing.T, probe *borrowProbeStrategy) *Session {
	t.Helper()
	return newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{contextStrategyOverride: probe},
	}))
}

// seedResidentAttention appends a durable attention turn directly to history,
// as if it had already been delivered.
func seedResidentAttention(t *testing.T, s *Session, attentionID, stableID, text string) schema.Turn {
	t.Helper()
	turn := schema.NewTurn(schema.TurnSteering, llm.User(text))
	turn.AttentionID = attentionID
	turn.StableTurnID = stableID
	s.mu.Lock()
	s.history = append(s.history, turn)
	s.mu.Unlock()
	return turn
}

// newBorrowProbe builds a probe session and seeds the resident attention turn
// its AfterAction reads.
func newBorrowProbe(t *testing.T) (*Session, *borrowProbeStrategy, schema.Turn) {
	t.Helper()
	probe := &borrowProbeStrategy{entered: make(chan struct{}), proceed: make(chan struct{})}
	sess := newBorrowProbeSession(t, probe)
	resident := seedResidentAttention(t, sess, "a1", "s1", "attention one")
	return sess, probe, resident
}

// parkAfterAction runs notifyStrategyAfterAction until the probe holds the
// history snapshot it was handed.
func parkAfterAction(t *testing.T, sess *Session, probe *borrowProbeStrategy) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- sess.notifyStrategyAfterAction(context.Background()) }()
	<-probe.entered
	return done
}

// TestAfterAction_HistorySnapshot_AttentionReplacement proves the history an
// enabled strategy reads is a private snapshot: when asynchronous attention
// replaces a resident entry in place while AfterAction holds the slice, the
// strategy keeps seeing the original entry. Run under -race, the borrowed
// slice also races the in-place write before the snapshot copy.
func TestAfterAction_HistorySnapshot_AttentionReplacement(t *testing.T) {
	t.Parallel()
	sess, probe, resident := newBorrowProbe(t)
	done := parkAfterAction(t, sess, probe)

	// Attention delivery replaces the resident entry in place, exactly as
	// appendDelegateAttentionMessageDurably does when the durable content
	// matches a resident turn but its identity has moved on.
	//
	// Release the reader and then mutate deliberately without an intervening
	// synchronization point: the two accesses stay unordered, which is what
	// lets -race observe the borrowed-slice defect. Adding a happens-before
	// edge here (for example, mutating before the release) would mask it. The
	// assertions below read the aliased slice after the mutation, so they also
	// fail deterministically when the fix is absent.
	replacement := resident
	replacement.StableTurnID = "s2"
	close(probe.proceed)
	if err := sess.retainDelegateAttentionTurn(replacement); err != nil {
		t.Fatalf("retainDelegateAttentionTurn: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("notifyStrategyAfterAction: %v", err)
	}

	if len(probe.got) != 1 {
		t.Fatalf("AfterAction snapshot length = %d, want 1", len(probe.got))
	}
	if got := probe.got[0].StableTurnID; got != "s1" {
		t.Fatalf("AfterAction snapshot mutated by attention replacement: StableTurnID = %q, want %q", got, "s1")
	}
	if got, want := probe.read, len("attention one"); got != want {
		t.Fatalf("AfterAction read %d text bytes, want %d", got, want)
	}
}

// TestAfterAction_HistorySnapshot_AttentionRemoval covers the deletion path:
// when failed attention verification removes a resident entry, the backing
// array shifts under mu. A snapshot must not see the shift.
func TestAfterAction_HistorySnapshot_AttentionRemoval(t *testing.T) {
	t.Parallel()
	sess, probe, resident := newBorrowProbe(t)
	sess.mu.Lock()
	sess.history = append(sess.history, schema.NewTurn(schema.TurnAssistant, llm.Assistant("second")))
	sess.mu.Unlock()

	done := parkAfterAction(t, sess, probe)

	close(probe.proceed)
	// As in the replacement test, the mutation stays unordered with the
	// reader; do not sequence one before the other, which would hide the race.
	sess.removeUnverifiedDelegateAttentionTurn(resident)
	if err := <-done; err != nil {
		t.Fatalf("notifyStrategyAfterAction: %v", err)
	}

	if len(probe.got) != 2 {
		t.Fatalf("AfterAction snapshot length = %d, want 2", len(probe.got))
	}
	if got := probe.got[0].StableTurnID; got != "s1" {
		t.Fatalf("AfterAction snapshot shifted by attention removal: first StableTurnID = %q, want %q", got, "s1")
	}
	if got := probe.got[1].Message.Text(); got != "second" {
		t.Fatalf("AfterAction snapshot second turn = %q, want %q", got, "second")
	}
	if got, want := probe.read, len("attention one")+len("second"); got != want {
		t.Fatalf("AfterAction read %d text bytes, want %d", got, want)
	}
}

// The event stream is deliberately not consumed: the disk record, not a live
// notification that a disconnected Manager missed, must retain its ancestry.
func TestManagerObservationReplayCausal(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	causal := provenance.WithWatch(nil, "watch-A", "generation-A", "delivery-A", "source-A", "job-A")
	sess.replaceActiveProvenance(causal)
	if err := sess.deliverCommunicate(events.CommunicateData{CallID: "call-A", Message: "result A", EndTurn: true, EndReason: "done"}); err != nil {
		t.Fatal(err)
	}
	sess.replaceActiveProvenance(nil)
	if err := sess.deliverCommunicate(events.CommunicateData{CallID: "call-empty", Message: "result B"}); err != nil {
		t.Fatal(err)
	}
	path := sess.TranscriptPath()
	sess.Close()
	writer, entries, err := transcript.OpenWriterForSession(path, sess.id)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	seen := map[string]bool{}
	for _, entry := range entries {
		turn := entry.Turn
		if turn.Kind != schema.TurnCommunicate || turn.Communicate == nil {
			continue
		}
		encoded, err := json.Marshal(turn)
		if err != nil {
			t.Fatal(err)
		}
		var record struct {
			CausalKnown bool               `json:"causal_known"`
			Causal      *provenance.Causal `json:"causal"`
		}
		if err := json.Unmarshal(encoded, &record); err != nil {
			t.Fatal(err)
		}
		seen[turn.Communicate.CallID] = true
		if !record.CausalKnown {
			t.Fatalf("replayed %s lost known causal evidence", turn.Communicate.CallID)
		}
		want := causal
		if turn.Communicate.CallID == "call-empty" {
			want = nil
		}
		if !reflect.DeepEqual(record.Causal, want) {
			t.Fatalf("replayed %s causal = %+v, want %+v", turn.Communicate.CallID, record.Causal, want)
		}
	}
	if !seen["call-A"] || !seen["call-empty"] {
		t.Fatalf("missing communicated records: %+v", seen)
	}
}

// The emit path is how a session reports progress to every consumer, and a
// watch-driven turn — a delegate update, a notification wake — stamps its
// provenance onto every event it emits. #6413 measured that stamp at 6
// allocations and 577 B per event, on top of an emit path that allocates nothing
// when there is no provenance.
//
// These two tests pin the two halves of the fix that must both hold: the cost
// per event (a budget, not a duration, so it cannot flake on a loaded host) and
// the exact envelopes the stream carries (so a cheaper stamp can never change
// what a subscriber receives).

// emitAllocationBudget is the allocations one emitted event may spend on the
// watch-provenance stamp.
//
// One independently-owned stamp costs a Causal and one array per non-empty
// slice: the Causal itself, its WatchKeys, its Chain and its FireKeys. Nothing
// on the emit path may copy the stamp a second time — that second copy is what
// #6413 measured and what the budget forbids.
const emitAllocationBudget = 4

// TestEmitWithWatchProvenanceAllocationBudget is the measurement #6413 asks
// for: allocations per emitted event on a watch-driven turn.
//
// Not parallel: testing.AllocsPerRun counts every allocation in the process, so
// a concurrent test in this package would perturb the count.
func TestEmitWithWatchProvenanceAllocationBudget(t *testing.T) {
	watchSession := &Session{id: "session_alloc_watch", stream: newEventStream(1)}
	watchSession.replaceActiveProvenance(provenance.WithWatch(nil, "watch_alloc", "wg_1", "wd_1", "session_parent", "caller"))
	plainSession := &Session{id: "session_alloc_plain", stream: newEventStream(1)}

	// The payload's interface conversion is hoisted out of the measured region:
	// a caller boxed the payload, and the interface is reused for every emit, so
	// what the measurement reads is the emit path's own work.
	var payload events.EventData = events.AssistantTextDeltaData{Delta: "x"}

	watchAllocs := testing.AllocsPerRun(100, func() {
		watchSession.emit(payload)
		<-watchSession.Events()
	})
	t.Logf("emit under a watch provenance: %v allocations per event", watchAllocs)
	if watchAllocs > emitAllocationBudget {
		t.Fatalf("emit under a watch provenance allocates %v objects per event, budget %d: "+
			"the event's provenance stamp is being copied more than once per event", watchAllocs, emitAllocationBudget)
	}

	// The no-provenance path is the regression guard the audit named: it
	// allocates nothing, and it must stay that way.
	plainAllocs := testing.AllocsPerRun(100, func() {
		plainSession.emit(payload)
		<-plainSession.Events()
	})
	t.Logf("emit without provenance: %v allocations per event", plainAllocs)
	if plainAllocs != 0 {
		t.Fatalf("emit without provenance allocates %v objects per event, want 0", plainAllocs)
	}
}

// TestEmitStreamCarriesIdenticalEnvelopes pins the emission contract #6413 must
// not disturb: the same events, in the same order, with the same payloads and
// the same provenance content.
//
// It exercises every shape the fix touches — a plain emit, two emits under one
// watch stamp, a stamp widened mid-turn by steering, a stamp reset by fresh
// input, the diagnostic path that sends without the job fan-out, and a direct
// sendEvent — and asserts the ordered envelopes that arrive. It passed before
// the change and must pass after it unchanged.
func TestEmitStreamCarriesIdenticalEnvelopes(t *testing.T) {
	t.Parallel()
	s := &Session{id: "session_contract", stream: newEventStream(16)}

	s.emit(events.AssistantTextStartData{Model: "model-1"})
	s.replaceActiveProvenance(provenance.WithWatch(nil, "watch_A", "wg_1", "wd_1", "session_parent", "caller"))
	s.emit(events.AssistantTextDeltaData{Delta: "a"})
	s.emit(events.AssistantTextDeltaData{Delta: "b"})
	s.unionActiveProvenance(provenance.WithWatch(nil, "watch_B", "wg_2", "wd_2", "session_parent", "caller"))
	s.emit(events.CommunicateData{CallID: "call_1", Message: "hello", EndTurn: false})
	s.replaceActiveProvenance(nil)
	s.emit(events.AssistantTextEndData{Text: "ab", FinishReason: "stop", Model: "model-1"})
	watchC := provenance.WithWatch(nil, "watch_C", "wg_3", "wd_3", "session_parent", "caller")
	s.replaceActiveProvenance(watchC)
	s.emitDiagnosticWarning(events.WarningData{Message: "diagnostic"})
	s.emitWithProvenance(events.AssistantTextDeltaData{Delta: "c"}, nil)
	s.sendEvent(events.AssistantTextDeltaData{Delta: "d"}, watchC)

	watchA := provenance.WithWatch(nil, "watch_A", "wg_1", "wd_1", "session_parent", "caller")
	watchAB := provenance.Union(watchA, provenance.WithWatch(nil, "watch_B", "wg_2", "wd_2", "session_parent", "caller"))
	cases := []struct {
		name string
		kind events.EventKind
		data events.EventData
		prov *provenance.Causal
	}{
		{name: "plain emit", kind: events.EventAssistantTextStart, data: events.AssistantTextStartData{Model: "model-1"}},
		{name: "watch emit one", kind: events.EventAssistantTextDelta, data: events.AssistantTextDeltaData{Delta: "a"}, prov: watchA},
		{name: "watch emit two", kind: events.EventAssistantTextDelta, data: events.AssistantTextDeltaData{Delta: "b"}, prov: watchA},
		{name: "widened stamp", kind: events.EventCommunicate, data: events.CommunicateData{CallID: "call_1", Message: "hello", EndTurn: false}, prov: watchAB},
		{name: "reset stamp", kind: events.EventAssistantTextEnd, data: events.AssistantTextEndData{Text: "ab", FinishReason: "stop", Model: "model-1"}},
		{name: "diagnostic send", kind: events.EventWarning, prov: provenance.WithWatch(nil, "watch_C", "wg_3", "wd_3", "session_parent", "caller")},
		{name: "explicit nil stamp", kind: events.EventAssistantTextDelta, data: events.AssistantTextDeltaData{Delta: "c"}},
		{name: "direct send", kind: events.EventAssistantTextDelta, data: events.AssistantTextDeltaData{Delta: "d"}, prov: watchC},
	}
	for i, tc := range cases {
		ev := <-s.Events()
		if got := events.KindOf(ev.Data); got != tc.kind || ev.Kind != tc.kind {
			t.Fatalf("event %d (%s) kind = %q (payload %q), want %q", i, tc.name, ev.Kind, got, tc.kind)
		}
		if ev.SessionID != s.id {
			t.Fatalf("event %d (%s) session = %q, want %q", i, tc.name, ev.SessionID, s.id)
		}
		if ev.Timestamp.IsZero() {
			t.Fatalf("event %d (%s) carries no timestamp", i, tc.name)
		}
		if tc.data != nil && !reflect.DeepEqual(ev.Data, tc.data) {
			t.Fatalf("event %d (%s) payload = %#v, want %#v", i, tc.name, ev.Data, tc.data)
		}
		if !reflect.DeepEqual(ev.Provenance, tc.prov) {
			t.Fatalf("event %d (%s) provenance = %#v, want %#v", i, tc.name, ev.Provenance, tc.prov)
		}
	}
	select {
	case extra := <-s.Events():
		t.Fatalf("stream carried an extra event %q beyond the emitted sequence", extra.Kind)
	default:
	}

	// Two events stamped from one active set must not share storage: a consumer
	// that annotates or rewrites one envelope's stamp may not reach the other's.
	// This is the aliasing hazard of emitting without a per-event copy, so it is
	// asserted structurally rather than assumed.
	aliasSession := &Session{id: "session_contract_alias", stream: newEventStream(2)}
	aliasSession.replaceActiveProvenance(provenance.WithWatch(nil, "watch_D", "wg_4", "wd_4", "session_parent", "caller"))
	aliasSession.emit(events.AssistantTextDeltaData{Delta: "one"})
	aliasSession.emit(events.AssistantTextDeltaData{Delta: "two"})
	first, second := <-aliasSession.Events(), <-aliasSession.Events()
	if first.Provenance == nil || second.Provenance == nil {
		t.Fatalf("aliasing fixture lost its stamp: first=%#v second=%#v", first.Provenance, second.Provenance)
	}
	if first.Provenance == second.Provenance {
		t.Fatal("two events from one active set share one provenance pointer; " +
			"a consumer that rewrites one envelope would rewrite the other")
	}
	first.Provenance.WatchKeys[0].WatchID = "mutated"
	if !provenance.ContainsWatch(second.Provenance, "watch_D", "wg_4") {
		t.Fatalf("mutating the first event's stamp changed the second's: %#v", second.Provenance)
	}

	// The stamp is read, never consumed: the session's own active set still
	// names its watch after every emit above, and the two delta events share one
	// stamp value even though they are separate events.
	if active := s.activeCausalProvenance(); !reflect.DeepEqual(active, watchC) {
		t.Fatalf("active provenance after emitting = %#v, want %#v", active, watchC)
	}
}

// The emit path takes the session mutex on every event to read the causal
// provenance stamp (activeCausalProvenance), and ContextStatus takes the same
// mutex to copy history. These benchmarks measure that shared lock under
// concurrency, the only shape in which the cost of taking it is visible: a
// single-goroutine loop leaves it uncontended, where every lock shape costs the
// same.
//
// Every worker runs the identical loop, so all of them consume b.RunParallel's
// shared iteration budget at the same rate. Splitting workers into emitter and
// sampler roles instead would let the much faster emitter starve the sampler of
// iterations, and the reported average would then describe the emitter alone.
//
// History size is pinned per sub-benchmark because ContextStatus's copy is
// O(history) while the emitter's own work is O(1): a large history makes the
// sample's own CPU dominate the wall clock and masks the lock.
//
// Nothing consumes the event channel, and that is deliberate. The subject is the
// emitter's own work; a draining consumer would add its own session-mutex reads
// and its own backpressure to every measured operation, and both would be
// charged to the lock under test.

const (
	emitContentionHistorySmall = 32
	emitContentionHistoryLarge = 1000
	// emitContentionEmitsPerSample is how many emits each worker completes
	// between its own ContextStatus samples. A round emits on the order of 10^4
	// events while a status sample is taken a handful of times, so one sample
	// per 2^6 emits keeps both sides continuously contending without letting the
	// sample's own O(history) CPU swamp the measurement.
	emitContentionEmitsPerSample = 64
)

// newEmitContentionFixture builds the measured session outside any timed region.
// It reuses the ContextStatus fixture for history and the context manager, and
// adds the two fields emit reads.
func newEmitContentionFixture(turns int) *Session {
	s, _ := newContextStatusLargeFixture(turns)
	s.id = "bench-emit-contention"
	s.stream.queue = make(chan events.SessionEvent, 256)
	return s
}

func BenchmarkEmitContention(b *testing.B) {
	payload := events.AssistantTextDeltaData{Delta: "x"}
	governors := []struct {
		name  string
		turns int
	}{
		{name: "history32", turns: emitContentionHistorySmall},
		{name: "history1000", turns: emitContentionHistoryLarge},
	}

	// emit-only: every measured operation takes the session mutex while every
	// other emitter takes it too.
	for _, gov := range governors {
		b.Run("emit-only/"+gov.name, func(b *testing.B) {
			s := newEmitContentionFixture(gov.turns)
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					s.emit(payload)
				}
			})
		})
	}

	// sample-only: ContextStatus contending with itself, the other half of the
	// same lock.
	for _, gov := range governors {
		b.Run("sample-only/"+gov.name, func(b *testing.B) {
			s := newEmitContentionFixture(gov.turns)
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					_, _ = s.ContextStatus()
				}
			})
		})
	}

	// emit-with-sampling: one emit per iteration and one ContextStatus every
	// emitContentionEmitsPerSample, in every worker — the daemon's shape, where a
	// status sample lands while the round keeps emitting.
	for _, gov := range governors {
		b.Run("emit-with-sampling/"+gov.name, func(b *testing.B) {
			s := newEmitContentionFixture(gov.turns)
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				sinceSample := 0
				for pb.Next() {
					s.emit(payload)
					if sinceSample++; sinceSample == emitContentionEmitsPerSample {
						sinceSample = 0
						_, _ = s.ContextStatus()
					}
				}
			})
		})
	}
}

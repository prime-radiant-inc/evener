package agent

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/appwire"
)

// hubWatchTestHangGuard sits far above every wait in the hub-watch tests:
// each completes in milliseconds once its seam-scaled event fires, so this
// ceiling exists only to fail a wedged producer instead of hanging the
// suite, never to pace the test.
const hubWatchTestHangGuard = 5 * time.Second

// managerWatchSnapshot is the initial worker observation the Manager hub-watch
// fixtures serve on a fresh subscription.
func managerWatchSnapshot(ref, instance, generation string) appwire.SessionWatchUpdate {
	return appwire.SessionWatchUpdate{
		Snapshot: &appwire.ThreadReadResponse{BootGeneration: generation, Thread: appwire.Thread{Evener: appwire.EvenerThread{Ref: ref, InstanceID: instance}}},
		Metadata: appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation},
	}
}

type outageWatchOptions struct {
	retryDelay   time.Duration
	outageBudget time.Duration
	streams      int
	watches      int
	client       func(*managerRecoverClient) SessionHubClient
}

type outageWatchFixture struct {
	root     *Session
	jm       *jobManager
	base     *managerRecoverClient
	first    chan appwire.SessionWatchUpdate
	snapshot appwire.SessionWatchUpdate
	watchID  string
}

// newOutageWatchFixture starts a Manager watch over a managerRecoverClient
// whose first stream carries the worker snapshot.
func newOutageWatchFixture(t *testing.T, ref, instance, generation string, opts outageWatchOptions) outageWatchFixture {
	t.Helper()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
		cfg.Manager = true
		cfg.testOnly.hubWatchRetryDelay = opts.retryDelay
		cfg.testOnly.hubWatchStateOutageBudget = opts.outageBudget
	})
	snapshot := managerWatchSnapshot(ref, instance, generation)
	first := make(chan appwire.SessionWatchUpdate, 1)
	first <- snapshot
	base := &managerRecoverClient{
		view:         appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true},
		streams:      make(chan chan appwire.SessionWatchUpdate, opts.streams),
		watches:      make(chan struct{}, opts.watches),
		offlineReads: make(chan struct{}, 16),
		ended:        make(chan struct{}, 2),
	}
	base.streams <- first
	if opts.client != nil {
		root.SetHubClient(opts.client(base))
	} else {
		root.SetHubClient(base)
	}
	res, err := root.configureHubWatchRuntime(t.Context(), map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"communicate"}, "completion": true}})
	if err != nil {
		t.Fatal(err)
	}
	watchID := res.(tool.StateResult).State.(watch.ToolResult).WatchID
	<-base.watches
	jm := root.jobManager
	if jm == nil {
		t.Fatal("missing journal owner")
	}
	return outageWatchFixture{root: root, jm: jm, base: base, first: first, snapshot: snapshot, watchID: watchID}
}

// A binding outage must not end a watch whose connection comes back
// (job-control.md: a restored connection retains the watch). The watch stays
// armed through the outage here, and the completion observed on the restored
// connection still delivers.
func TestManagerWatchSurvivesBindingOutageUntilConnectionRestores(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	fx := newOutageWatchFixture(t, ref, instance, generation, outageWatchOptions{
		retryDelay:   time.Millisecond,
		outageBudget: 5 * time.Second,
		streams:      2,
		watches:      2,
	})
	root, base, jm, watchID := fx.root, fx.base, fx.jm, fx.watchID

	// Outage: the stream dies and every state read fails. The watch must keep
	// retrying through more failures than the old five-read limit, staying
	// armed for the whole outage window.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(fx.first)
	for range 7 {
		select {
		case <-base.offlineReads:
		case <-time.After(hubWatchTestHangGuard):
			if !jm.hubWatchPresent(watchID) {
				t.Fatal("binding outage ended the watch before the connection restored; a restored connection must retain the watch")
			}
			t.Fatal("state reads stopped failing while the binding was still offline")
		}
	}
	if !jm.hubWatchPresent(watchID) {
		t.Fatal("binding outage ended the watch before the connection restored; a restored connection must retain the watch")
	}

	// Restore: the binding is reinstalled and answers again. The signal lands
	// before any state read can succeed against the restored binding, so no
	// retry can resolve against the old binding identity and end the watch as
	// an unexpected subscription end; the watch must re-anchor and still
	// complete on the terminal observation.
	second := make(chan appwire.SessionWatchUpdate, 4)
	second <- fx.snapshot
	base.streams <- second
	root.HubBindingChanged()
	base.mu.Lock()
	base.offline = false
	base.mu.Unlock()
	awaitWithin(t, hubWatchTestHangGuard, "rebind after connection restore", func() { <-base.watches })
	accepted := true
	terminal := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "terminal:A", TurnID: "A", CausalKnown: true, TerminalAccepted: &accepted, EndTurn: true, EndReason: "done"}
	second <- appwire.SessionWatchUpdate{Event: "communicate", Metadata: terminal}

	awaitWithin(t, hubWatchTestHangGuard, "watch completion after outage recovery", func() { <-base.ended })
	if got := countWatchSends(t, jm, watchID, instance+"/"+generation+"/terminal:A:communicate:completed"); got != 1 {
		t.Fatalf("completion deliveries after outage recovery=%d, want 1", got)
	}
	if got := countWatchSends(t, jm, watchID, ref+"#interruption"); got != 0 {
		t.Fatalf("interruption notices across the in-budget outage=%d, want 0", got)
	}
}

// The outage budget's other half: a binding outage that outlasts the budget
// ends the watch durably with re-registration guidance, never an inferred
// verdict. The durable end notice is the one notice the loss delivers
// (job-control.md): the interruption frame stays silent, because recovery
// never succeeded.
func TestManagerWatchOutagePastBudgetEndsDurably(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	fx := newOutageWatchFixture(t, ref, instance, generation, outageWatchOptions{
		retryDelay:   time.Millisecond,
		outageBudget: 50 * time.Millisecond,
		streams:      1,
		watches:      1,
	})
	base, jm, watchID := fx.base, fx.jm, fx.watchID

	// The binding goes offline for the rest of the test; the outage outlasts
	// the 50ms budget, so connection recovery is exhausted.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(fx.first)
	awaitWithin(t, hubWatchTestHangGuard, "durable end after the outage outlasted the budget", func() { <-base.ended })
	if jm.hubWatchPresent(watchID) {
		t.Fatal("outage past the budget left the watch armed")
	}
	if got := countWatchSends(t, jm, watchID, ref+"#interruption"); got != 0 {
		t.Fatalf("interruption notices for the exhausted episode=%d, want 0", got)
	}
	if got := countWatchSends(t, jm, watchID, ref+"#ended"); got != 1 {
		t.Fatalf("durable end notices=%d, want 1", got)
	}
}

// failingRebindClient answers State through the base fixture but fails every
// Watch re-subscribe after the first with a retryable unavailability: the
// hub-degraded shape where the Manager binding answers while the observation
// cannot.
type failingRebindClient struct {
	*managerRecoverClient
	attempts atomic.Int32
}

func (c *failingRebindClient) Watch(ctx context.Context, request appwire.SessionWatchRequest) (<-chan appwire.SessionWatchUpdate, error) {
	if c.attempts.Add(1) > 1 {
		return nil, appwire.Unavailable("watch subscription unavailable")
	}
	return c.managerRecoverClient.Watch(ctx, request)
}

// The outage budget bounds the whole recovery episode, not only failed state
// reads: a binding that answers State while its Watch re-subscribes keep
// failing with retryable errors must still end durably with the one
// re-register notice once the failures outlast the budget (job-control.md).
func TestManagerWatchRetryableRebindFailuresExhaustTheOutageBudget(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	fx := newOutageWatchFixture(t, ref, instance, generation, outageWatchOptions{
		retryDelay:   time.Millisecond,
		outageBudget: 50 * time.Millisecond,
		streams:      1,
		watches:      1,
		client: func(base *managerRecoverClient) SessionHubClient {
			return &failingRebindClient{managerRecoverClient: base}
		},
	})
	root, base, jm, watchID := fx.root, fx.base, fx.jm, fx.watchID

	// The stream dies with the binding briefly offline so the recovery loop is
	// observably running, then the binding answers State again while every
	// rebind attempt fails with the retryable unavailability.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(fx.first)
	select {
	case <-base.offlineReads:
	case <-time.After(hubWatchTestHangGuard):
		t.Fatal("stream end did not reach the recovery loop")
	}
	root.HubBindingChanged()
	base.mu.Lock()
	base.offline = false
	base.mu.Unlock()

	// State reads now answer, so only the failing rebind attempts accrue
	// against the budget; past it the episode must end durably, with the
	// re-register notice as its one notice.
	awaitWithin(t, hubWatchTestHangGuard, "durable end after retryable rebind failures outlasted the budget", func() { <-base.ended })
	if jm.hubWatchPresent(watchID) {
		t.Fatal("retryable rebind failures past the budget left the watch armed")
	}
	if got := countWatchSends(t, jm, watchID, ref+"#interruption"); got != 0 {
		t.Fatalf("interruption notices across the exhausted episode=%d, want 0", got)
	}
	if got := countWatchSends(t, jm, watchID, ref+"#ended"); got != 1 {
		t.Fatalf("durable end notices=%d, want 1", got)
	}
}

// The outage budget's end decision must follow a fresh read, not a sleep: a
// binding that answers again inside the budget retains the watch even when its
// answer lands in the final backoff window, after the last scheduled read and
// before the deadline.
func TestManagerWatchBindingAnsweredInsideBudgetRetainsWatch(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	fx := newOutageWatchFixture(t, ref, instance, generation, outageWatchOptions{
		retryDelay:   100 * time.Millisecond,
		outageBudget: 2500 * time.Millisecond,
		streams:      2,
		watches:      2,
	})
	root, base, jm, watchID := fx.root, fx.base, fx.jm, fx.watchID

	// Outage. With the 100ms base the failed reads land at roughly 0, 100,
	// 300, 700 and 1500ms, and the next backoff would sleep well past the
	// 2.5s deadline.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(fx.first)
	for range 5 {
		select {
		case <-base.offlineReads:
		case <-time.After(hubWatchTestHangGuard):
			t.Fatal("state reads stopped failing while the binding was still offline")
		}
	}
	// A rebind signal arrives now, while the binding is still down, so the
	// loop consumes it here and every later wakeup is the backoff timer's.
	second := make(chan appwire.SessionWatchUpdate, 4)
	second <- fx.snapshot
	base.streams <- second
	root.HubBindingChanged()
	// The binding answers again at roughly 1.7s: inside the budget, in the
	// window after the last scheduled read (about 1.5s) that the deadline-
	// capped backoff must still re-read, with margin for a loaded runner.
	time.Sleep(200 * time.Millisecond)
	base.mu.Lock()
	base.offline = false
	base.mu.Unlock()
	awaitWithin(t, hubWatchTestHangGuard, "rebind after the binding answered inside the budget", func() { <-base.watches })
	accepted := true
	terminal := appwire.SessionObservationMetadata{Ref: ref, InstanceID: instance, GenerationID: generation, EntryID: "terminal:A", TurnID: "A", CausalKnown: true, TerminalAccepted: &accepted, EndTurn: true, EndReason: "done"}
	second <- appwire.SessionWatchUpdate{Event: "communicate", Metadata: terminal}
	awaitWithin(t, hubWatchTestHangGuard, "watch completion after in-budget recovery", func() { <-base.ended })
	if got := countWatchSends(t, jm, watchID, instance+"/"+generation+"/terminal:A:communicate:completed"); got != 1 {
		t.Fatalf("completion deliveries after in-budget recovery=%d, want 1", got)
	}
}

// flakyStateClient fails its first state read after the watch suspends, then
// answers normally. No rebind ever happens: only the watch's own retry moves it.
type flakyStateClient struct {
	*managerRecoverClient
	mu       sync.Mutex
	failures int
	failed   chan struct{}
}

func (c *flakyStateClient) State(ctx context.Context) (appwire.ManagerView, error) {
	c.mu.Lock()
	if c.failures > 0 {
		c.failures--
		c.mu.Unlock()
		select {
		case c.failed <- struct{}{}:
		default:
		}
		return appwire.ManagerView{}, appwire.Unavailable("temporarily overloaded")
	}
	c.mu.Unlock()
	return c.managerRecoverClient.State(ctx)
}

func (c *flakyStateClient) failNext(n int) {
	c.mu.Lock()
	c.failures = n
	c.mu.Unlock()
}

// TestManagerWatchResolvesTransientFailureWithoutRebind pins that one failed
// state read does not park a watch forever.
//
// The recovery loop waited only on a binding signal captured before the read.
// That signal fires on a rebind, not when a transient error clears, so a single
// two-second state timeout against an otherwise healthy connection left the
// watch suspended with nobody to notice. The loop's own "ended unexpectedly" arm
// is the right answer once the connection is proven healthy again; the defect
// was never resolving the question.
func TestManagerWatchResolvesTransientFailureWithoutRebind(t *testing.T) {
	const ref, instance, generation = "local:worker", "worker-instance", "7@worker"
	ctx := t.Context()
	root := newMessagingRoot(t, newMessagingAdapter(), func(cfg *SessionConfig) {
		cfg.Manager = true
		cfg.testOnly.hubWatchRetryDelay = time.Millisecond
	})
	first := make(chan appwire.SessionWatchUpdate, 1)
	first <- managerWatchSnapshot(ref, instance, generation)
	base := &managerRecoverClient{
		view:         appwire.ManagerView{Ref: "local:manager", InstanceID: "manager-instance", Manager: true},
		streams:      make(chan chan appwire.SessionWatchUpdate, 2),
		watches:      make(chan struct{}, 2),
		offlineReads: make(chan struct{}, 1),
		ended:        make(chan struct{}, 2),
	}
	base.streams <- first
	client := &flakyStateClient{managerRecoverClient: base, failed: make(chan struct{}, 1)}
	root.SetHubClient(client)
	result, err := root.configureHubWatchRuntime(ctx, map[string]any{"operation": "create", "hub": map[string]any{"ref": ref, "events": []string{"status"}}})
	if err != nil {
		t.Fatal(err)
	}
	<-base.watches

	// Drop the stream on a healthy connection, and make the first read of the
	// recovery loop fail. The connection stays up for everything after it.
	base.mu.Lock()
	base.offline = true
	base.mu.Unlock()
	close(first)
	select {
	case <-base.offlineReads:
	case <-ctx.Done():
		t.Fatal("watch did not suspend")
	}
	// Queue the injected failure before the connection heals: a retry landing
	// between the two steps must still observe a failing read, and only the
	// read after that can prove the connection healthy again.
	client.failNext(1)
	base.mu.Lock()
	base.offline = false
	base.mu.Unlock()

	awaitWithin(t, hubWatchTestHangGuard, "transient failure observed by the retry", func() { <-client.failed })
	// The retry proves the connection healthy again, so the watch must resolve
	// into a durable end notice rather than staying suspended.
	awaitWithin(t, hubWatchTestHangGuard, "durable end after the transient failure", func() { <-base.ended })
	jm := root.jobManager
	noticed := false
	for _, event := range loadJobStoreEvents(t, jm) {
		if event.WatchSend != nil && event.WatchSend.TriggerIdentity == ref+"#ended" && event.WatchSend.EndNotice {
			noticed = true
		}
	}
	if !noticed {
		t.Fatalf("watch ended without a durable re-register notice: %+v", result)
	}
}

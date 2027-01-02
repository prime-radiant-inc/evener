package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"maps"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/llm"
)

// quietHubTestSession builds a Session on the given fake clock that is able to
// receive quiet attention: a real transcript writer plus a controller whose
// root runtime is the session itself.
func quietHubTestSession(t *testing.T, clk *agenttest.FakeClock) (*Session, *delegateTreeController) {
	t.Helper()
	root := newDelegateAttentionTestSession(t)
	root.clock = clk
	controller, _ := newDelegateControllerTestHarness(t, 2, 2)
	controller.rootRuntime = root
	root.delegateController = controller
	return root, controller
}

func seedQuietHubLease(t *testing.T, controller *delegateTreeController, clk *agenttest.FakeClock, id string) delegateLease {
	t.Helper()
	seedDelegateControllerRunning(t, controller, id, "")
	child := &Session{clock: clk, delegateController: controller}
	controller.live[id].bindFixtureRuntime(child)
	controller.live[id].activityAt = clk.Now()
	return delegateLease{delegateID: id, generation: 1}
}

// wedgeQuietLease marks lease's in-flight slot busy so the hub coalesces
// (drops) its ticks, as it does while a real tick is blocked on durable I/O.
// Call it before any clock advance so no tick races the swap. The returned
// func frees the slot.
func wedgeQuietLease(t *testing.T, s *Session, lease delegateLease) (unwedge func()) {
	t.Helper()
	s.quietWatch.mu.Lock()
	var busy *uint32
	if hub := s.quietWatch.hub; hub != nil {
		for entry := range hub.entries {
			if entry.lease == lease {
				busy = entry.busy
			}
		}
	}
	s.quietWatch.mu.Unlock()
	if busy == nil {
		t.Fatal("lease has no in-flight guard")
	}
	if !atomic.CompareAndSwapUint32(busy, 0, 1) {
		t.Fatal("lease already has a tick in flight")
	}
	return func() { atomic.StoreUint32(busy, 0) }
}

// quietHubTripwire bounds waits on real completion signals: the entry channel
// (closed by detach), the tick hook (fired by tick work), and the hub exit
// channel (closed when the serve loop returns). Detach, tick work, and hub
// shutdown are all in-process with no I/O, so this fires only on a genuine
// hang, never on scheduler contention. It is a tripwire only — the
// synchronization mechanism is the channel, not time
// (docs/developing-evener/testing.md Flakes and Timeouts).
const quietHubTripwire = 10 * time.Second

// armQuietTicks installs the tick-done hook for exactly the leases in want and
// returns the wait for their completions. Call it BEFORE advancing the fake
// clock: Advance delivers the buffered tick to the hub loop, which can consume
// it and finish the tick work before a hook installed after Advance exists,
// flaking the wait on the 10s tripwire. The hook fires on the tick worker
// after the durable write lands, so a received signal means the attention is
// already readable (each lease fires once per shared tick). The returned wait
// collects the leases in arrival order.
func armQuietTicks(t *testing.T, root *Session, want map[delegateLease]int) func() []delegateLease {
	t.Helper()
	ticks := make(chan delegateLease, 16)
	root.cfg.testOnly.delegateQuietWatchTickDone = func(lease delegateLease) { ticks <- lease }
	remaining := make(map[delegateLease]int, len(want))
	maps.Copy(remaining, want)
	left := 0
	for _, n := range want {
		left += n
	}
	var got []delegateLease
	return func() []delegateLease {
		t.Helper()
		timer := time.NewTimer(quietHubTripwire)
		defer timer.Stop()
		for left > 0 {
			select {
			case lease := <-ticks:
				if remaining[lease] <= 0 {
					t.Fatalf("unexpected tick for lease %+v (got so far %+v)", lease, got)
				}
				remaining[lease]--
				left--
				got = append(got, lease)
			case <-timer.C:
				t.Fatalf("timed out waiting for %d more tick(s), got %+v", left, got)
			}
		}
		return got
	}
}

// ageHubLeasesPastQuietWindow moves virtual time past the quiet window BEFORE
// any watchdog is armed, so the tests below fire exactly one shared tick into
// an empty ticker buffer. Advancing while the hub ticker is armed would fire
// ~20 ticks into the size-1 buffer: all but the first (a pre-window no-op)
// drop, and waiting for the hub loop to consume the stale tick without
// stealing it from the loop's own channel is inherently racy. Lease
// eligibility timing is orthogonal here (covered by the supervision tests);
// these tests cover hub fan-out, detach, coalescing, and shutdown.
func ageHubLeasesPastQuietWindow(clk *agenttest.FakeClock) {
	clk.Advance(jobmgr.DelegateQuietWindow)
}

func TestDelegateQuietHub_SharedTicksReachAllLeases(t *testing.T) {
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	leaseA := seedQuietHubLease(t, controller, clk, "dlg_hub_a")
	leaseB := seedQuietHubLease(t, controller, clk, "dlg_hub_b")
	ageHubLeasesPastQuietWindow(clk)

	cancelA := root.startDelegateQuietWatchdog(context.Background(), leaseA)
	defer cancelA()
	cancelB := root.startDelegateQuietWatchdog(context.Background(), leaseB)
	defer cancelB()

	if got := clk.BlockedCount(); got != 1 {
		t.Fatalf("quiet hub tickers = %d, want 1 shared ticker", got)
	}

	want := map[delegateLease]int{leaseA: 1, leaseB: 1}
	wait := armQuietTicks(t, root, want)
	clk.Advance(jobmgr.DelegateQuietCheckInterval)
	if got := wait(); len(got) != 2 {
		t.Fatalf("shared-tick completions = %+v, want one per lease", got)
	}
	if got := pendingQuietAttention(t, root); len(got) != 2 {
		t.Fatalf("shared-tick quiet attention = %#v, want one per lease", got)
	}
}

func TestDelegateQuietHub_DetachedLeaseStopsReceiving(t *testing.T) {
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	leaseA := seedQuietHubLease(t, controller, clk, "dlg_hub_a")
	leaseB := seedQuietHubLease(t, controller, clk, "dlg_hub_b")
	ageHubLeasesPastQuietWindow(clk)

	cancelA := root.startDelegateQuietWatchdog(context.Background(), leaseA)
	cancelB := root.startDelegateQuietWatchdog(context.Background(), leaseB)
	defer cancelB()

	// Detach is synchronous: cancelA has stopped lease A's ticks before it
	// returns, so the tick below reaches only lease B.
	cancelA()
	if got := clk.BlockedCount(); got != 1 {
		t.Fatalf("quiet hub tickers after one of two leases detached = %d, want the shared ticker still running", got)
	}

	wait := armQuietTicks(t, root, map[delegateLease]int{leaseB: 1})
	clk.Advance(jobmgr.DelegateQuietCheckInterval)
	if got := wait(); len(got) != 1 || got[0] != leaseB {
		t.Fatalf("remaining lease ticks = %+v, want [%+v]", got, leaseB)
	}
	got := pendingQuietAttention(t, root)
	for _, id := range got {
		if id == delegateQuietAttentionID(leaseA) {
			t.Fatalf("detached lease still ticked: %#v", got)
		}
	}
	if len(got) != 1 || got[0] != delegateQuietAttentionID(leaseB) {
		t.Fatalf("remaining lease attention = %#v, want [%q]", got, delegateQuietAttentionID(leaseB))
	}
}

func TestDelegateQuietHub_StopsAfterLastDetach(t *testing.T) {
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	lease := seedQuietHubLease(t, controller, clk, "dlg_hub_last")

	cancel := root.startDelegateQuietWatchdog(context.Background(), lease)
	if got := clk.BlockedCount(); got != 1 {
		t.Fatalf("quiet hub tickers = %d, want 1", got)
	}
	cancel()

	// Detach stops the ticker synchronously.
	if got := clk.BlockedCount(); got != 0 {
		t.Fatalf("quiet hub tickers after last detach = %d, want 0 (ticker stopped)", got)
	}
}

func TestDelegateQuietHub_ParentCancelStopsTicker(t *testing.T) {
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	lease := seedQuietHubLease(t, controller, clk, "dlg_hub_parent")
	ageHubLeasesPastQuietWindow(clk)

	parent, cancelParent := context.WithCancel(context.Background())
	stop := root.startDelegateQuietWatchdog(parent, lease)
	defer stop()
	if got := clk.BlockedCount(); got != 1 {
		t.Fatalf("quiet hub tickers = %d, want 1", got)
	}

	// Cancelling the parent runs detach on the AfterFunc goroutine; the
	// returned CancelFunc joins it (detach is sync.Once-guarded and closes its
	// stopped channel), so everything below is a direct assertion, not a poll.
	cancelParent()
	stop()

	if got := clk.BlockedCount(); got != 0 {
		t.Fatalf("quiet hub tickers after parent cancel = %d, want 0 (ticker stopped)", got)
	}
}

func TestDelegateQuietHub_RearmAfterLastDetachFiresNewTicker(t *testing.T) {
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	leaseFirst := seedQuietHubLease(t, controller, clk, "dlg_hub_rearm_first")
	leaseSecond := seedQuietHubLease(t, controller, clk, "dlg_hub_rearm_second")
	ageHubLeasesPastQuietWindow(clk)

	cancelFirst := root.startDelegateQuietWatchdog(context.Background(), leaseFirst)
	defer cancelFirst()
	cancelFirst()

	if got := clk.BlockedCount(); got != 0 {
		t.Fatalf("quiet hub tickers after last detach = %d, want 0 (ticker stopped)", got)
	}

	// Re-arming the same session after the last detach must build a fresh
	// ticker that delivers: the old one is stopped and its loop has exited.
	cancelSecond := root.startDelegateQuietWatchdog(context.Background(), leaseSecond)
	defer cancelSecond()
	if got := clk.BlockedCount(); got != 1 {
		t.Fatalf("quiet hub tickers after re-arm = %d, want 1 shared ticker", got)
	}

	wait := armQuietTicks(t, root, map[delegateLease]int{leaseSecond: 1})
	clk.Advance(jobmgr.DelegateQuietCheckInterval)
	if got := wait(); len(got) != 1 || got[0] != leaseSecond {
		t.Fatalf("re-armed lease ticks = %+v, want [%+v]", got, leaseSecond)
	}
	if got := pendingQuietAttention(t, root); len(got) != 1 || got[0] != delegateQuietAttentionID(leaseSecond) {
		t.Fatalf("re-armed lease attention = %#v, want [%q]", got, delegateQuietAttentionID(leaseSecond))
	}
}

func TestDelegateQuietHub_BlockedLeaseDelaysNeitherOthersNorShutdown(t *testing.T) {
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	leaseSlow := seedQuietHubLease(t, controller, clk, "dlg_hub_slow")
	leaseFast := seedQuietHubLease(t, controller, clk, "dlg_hub_fast")
	ageHubLeasesPastQuietWindow(clk)

	cancelSlow := root.startDelegateQuietWatchdog(context.Background(), leaseSlow)
	defer cancelSlow()
	cancelFast := root.startDelegateQuietWatchdog(context.Background(), leaseFast)
	defer cancelFast()

	// Wedge the slow lease's in-flight slot so the hub coalesces (drops) its
	// ticks instead of queueing a goroutine per tick.
	defer wedgeQuietLease(t, root, leaseSlow)()

	wait := armQuietTicks(t, root, map[delegateLease]int{leaseFast: 1})
	clk.Advance(jobmgr.DelegateQuietCheckInterval)
	if got := wait(); len(got) != 1 || got[0] != leaseFast {
		t.Fatalf("ticks with blocked lease = %+v, want only [%+v]", got, leaseFast)
	}
	if got := pendingQuietAttention(t, root); len(got) != 1 || got[0] != delegateQuietAttentionID(leaseFast) {
		t.Fatalf("attention with blocked lease = %#v, want only %q", got, delegateQuietAttentionID(leaseFast))
	}

	// Shutdown must not wait for the wedged tick: detach is synchronous and
	// never joins tick work, so both cancels return directly. The tripwire
	// below guards the join only against a genuine hang.
	shutdown := make(chan struct{})
	go func() {
		defer close(shutdown)
		cancelSlow()
		cancelFast()
	}()
	select {
	case <-shutdown:
	case <-time.After(quietHubTripwire):
		t.Fatal("hub shutdown blocked on wedged lease tick")
	}
}

// Attaches racing the last detach on one session must never strand a lease on
// a dead ticker: each worker churns attach/detach and then leaves its final
// registration attached, so every worker's lease must still tick afterwards.
func TestDelegateQuietHub_ConcurrentAttachDetachNeverStrandsALease(t *testing.T) {
	const workers, rounds = 8, 40
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	leases := make([]delegateLease, workers)
	for i := range leases {
		leases[i] = seedQuietHubLease(t, controller, clk, fmt.Sprintf("dlg_hub_churn_%d", i))
	}
	ageHubLeasesPastQuietWindow(clk)

	cancels := make([]context.CancelFunc, workers)
	var wg sync.WaitGroup
	for i, lease := range leases {
		wg.Go(func() {
			for range rounds {
				root.startDelegateQuietWatchdog(context.Background(), lease)()
			}
			cancels[i] = root.startDelegateQuietWatchdog(context.Background(), lease)
		})
	}
	wg.Wait()
	t.Cleanup(func() {
		for _, cancel := range cancels {
			cancel()
		}
	})
	if got := clk.BlockedCount(); got != 1 {
		t.Fatalf("quiet hub tickers with %d leases attached = %d, want 1 shared ticker", workers, got)
	}

	want := make(map[delegateLease]int, workers)
	for _, lease := range leases {
		want[lease] = 1
	}
	wait := armQuietTicks(t, root, want)
	clk.Advance(jobmgr.DelegateQuietCheckInterval)
	if got := wait(); len(got) != workers {
		t.Fatalf("ticks after churn = %+v, want one per attached lease", got)
	}

	for _, cancel := range cancels {
		cancel()
	}
	if got := clk.BlockedCount(); got != 0 {
		t.Fatalf("quiet hub tickers after all leases detached = %d, want 0", got)
	}
}

// A lease that stays attached keeps its ticker through other leases churning
// on the same session.
func TestDelegateQuietHub_ChurnLeavesAttachedLeaseTicking(t *testing.T) {
	const workers, rounds = 8, 40
	clk := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root, controller := quietHubTestSession(t, clk)
	churn := make([]delegateLease, workers)
	for i := range churn {
		churn[i] = seedQuietHubLease(t, controller, clk, fmt.Sprintf("dlg_hub_churn_%d", i))
	}
	anchor := seedQuietHubLease(t, controller, clk, "dlg_hub_anchor")
	ageHubLeasesPastQuietWindow(clk)

	cancelAnchor := root.startDelegateQuietWatchdog(context.Background(), anchor)
	defer cancelAnchor()
	var wg sync.WaitGroup
	for _, lease := range churn {
		wg.Go(func() {
			for range rounds {
				cancel := root.startDelegateQuietWatchdog(context.Background(), lease)
				cancel()
			}
		})
	}
	wg.Wait()
	if got := clk.BlockedCount(); got != 1 {
		t.Fatalf("quiet hub tickers with one lease attached = %d, want 1", got)
	}
	wait := armQuietTicks(t, root, map[delegateLease]int{anchor: 1})
	clk.Advance(jobmgr.DelegateQuietCheckInterval)
	if got := wait(); len(got) != 1 || got[0] != anchor {
		t.Fatalf("ticks after churn = %+v, want [%+v]", got, anchor)
	}
}

// A quiet attention witness identifies one delegate generation and stretch
// sequence.
func TestDelegateQuietAttentionID(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_123", generation: 2}
	got := delegateQuietAttentionID(lease)
	want := "quiet:dlg_123:2:1"
	if got != want {
		t.Fatalf("delegateQuietAttentionID = %q, want %q", got, want)
	}
}

func TestDelegateQuietAttentionIDForStretch(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_abc", generation: 5}
	tests := []struct {
		seq  uint64
		want string
	}{
		{0, "quiet:dlg_abc:5:0"},
		{1, "quiet:dlg_abc:5:1"},
		{99, "quiet:dlg_abc:5:99"},
	}
	for _, tc := range tests {
		if got := delegateQuietAttentionIDForStretch(lease, tc.seq); got != tc.want {
			t.Errorf("stretch(%d) = %q, want %q", tc.seq, got, tc.want)
		}
	}
}

func TestDelegateQuietAttentionContent(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_x<y>", generation: 1}
	at := time.Date(2026, 8, 23, 10, 0, 0, 0, time.UTC)
	got := delegateQuietAttentionContent(lease, jobmgr.DelegateQuietWindow, at)
	if !strings.HasPrefix(got, "<delegate-notification") {
		t.Fatalf("expected delegate-notification wrapper, got %q", got)
	}
	// HTML-escaped delegate ID.
	if !strings.Contains(got, html.EscapeString("dlg_x<y>")) {
		t.Fatalf("expected escaped delegate ID in content, got %q", got)
	}
}

func TestDelegateQuietAttentionIDAndContent(t *testing.T) {
	t.Parallel()
	lease := delegateLease{delegateID: "dlg_1", generation: 3}
	id := delegateQuietAttentionID(lease)
	if id != "quiet:dlg_1:3:1" {
		t.Fatalf("quiet attention ID = %q, want quiet:dlg_1:3:1", id)
	}
	stretched := delegateQuietAttentionIDForStretch(lease, 5)
	if stretched != "quiet:dlg_1:3:5" {
		t.Fatalf("stretched ID = %q, want quiet:dlg_1:3:5", stretched)
	}
	content := delegateQuietAttentionContent(lease, jobmgr.DelegateQuietWindow, time.Unix(1000, 0).UTC())
	if !strings.Contains(content, "dlg_1") {
		t.Fatalf("content = %q, missing delegate id", content)
	}
	if !strings.HasPrefix(content, "<delegate-notification") {
		t.Fatalf("content = %q, missing prefix", content)
	}
}

// TestCovRunDelegateQuietWatchdogTick_NilSession covers
// runDelegateQuietWatchdogTick nil guard.
func TestCovRunDelegateQuietWatchdogTick_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	err := s.runDelegateQuietWatchdogTick(delegateLease{}, time.Now())
	if !errors.Is(err, errDelegateDeliveryReceiverUnavailable) {
		t.Fatalf("nil session error = %v, want %v", err, errDelegateDeliveryReceiverUnavailable)
	}
}

// TestCovStartDelegateQuietWatchdog_NilCtx covers startDelegateQuietWatchdog
// with nil context.
func TestCovStartDelegateQuietWatchdog_NilCtx(t *testing.T) {
	t.Parallel()
	s := &Session{}
	var ctx context.Context
	cancel := s.startDelegateQuietWatchdog(ctx, delegateLease{})
	if cancel == nil {
		t.Fatal("cancel should not be nil")
	}
	cancel()
}

// TestCovReportActivity_NilController covers ReportActivity nil guard.
func TestCovReportActivity_NilController(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	err := c.ReportActivity(delegateLease{}, time.Now())
	if err == nil || !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("nil controller: %v", err)
	}
}

// TestCovBeginQuietAttention_NilReceiver covers BeginQuietAttention nil receiver.
func TestCovBeginQuietAttention_NilReceiver(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	_, err := c.BeginQuietAttention(nil, delegateLease{}, time.Now())
	if !errors.Is(err, errDelegateDeliveryReceiverUnavailable) {
		t.Fatalf("nil receiver error = %v, want %v", err, errDelegateDeliveryReceiverUnavailable)
	}
}

// TestCovCompleteQuietAttention_NilController covers CompleteQuietAttention nil guard.
func TestCovCompleteQuietAttention_NilController(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	err := c.CompleteQuietAttention(nil, false)
	if err == nil || !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("nil controller: %v", err)
	}
}

const owedNews = "OWED_NEWS: the suite passed"

// owedNewsRoot is a conversation whose process died while its idle delegate was
// owed news. Nothing in the restored process works on that delegate, so only a
// notification wake of the root passes the news on. The wakes are queued for
// the test to serve, the way the serve loop's input channel does.
type owedNewsRoot struct {
	*Session
	fixture coldDelegateFixture
	wakes   atomic.Int32
	// told counts the model calls that showed the delegate its news.
	told atomic.Int32
	// calls counts the root's own model calls, from 0.
	calls atomic.Int32
	// reply answers the root's own model calls; an error refuses the call.
	reply func(call int) (llm.Response, error)
	// holdDelegate, when set, keeps the delegate in its model call.
	holdDelegate chan struct{}
}

// owedNewsModel is the model of the root and of its delegate, told apart by the
// news only the delegate is shown.
type owedNewsModel struct{ r *owedNewsRoot }

func (m owedNewsModel) Name() string { return "openai" }

func (m owedNewsModel) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	response, err := agenttest.FinalResponse("the delegate read it"), error(nil)
	if requestContainsText(req, owedNews) {
		m.r.told.Add(1)
		if m.r.holdDelegate != nil {
			<-m.r.holdDelegate
		}
	} else {
		response, err = m.r.reply(int(m.r.calls.Add(1)) - 1)
	}
	response.Provider, response.Model = m.Name(), req.Model
	return response, err
}

func (m owedNewsModel) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func newOwedNewsFixture(t *testing.T) coldDelegateFixture {
	t.Helper()
	fixture := newColdDelegateFixture(t, "")
	const attentionID = "watch:owed-news/1"
	appendColdAttentionRow(t, transcriptPath(fixture.stateDir, fixture.childID), fixture.childID, attentionID, owedNews)
	appendColdFixtureEvents(t, fixture, delegatestore.Event{
		Kind:            delegatestore.EventDelegateAttentionQueued,
		TS:              time.Unix(1_700_000_300, 0).UTC(),
		DelegateID:      fixture.delegateID,
		AttentionQueued: &delegatestore.AttentionQueued{AttentionID: attentionID, Committed: true},
	})
	return fixture
}

// killedProcess is the fixture as a process killed now leaves it. One that
// closes stops its delegates for good.
func killedProcess(t *testing.T, fixture coldDelegateFixture) coldDelegateFixture {
	t.Helper()
	image := filepath.Join(realTempDirForTest(t), "killed")
	copyCrashImage(t, fixture.stateDir, image)
	fixture.stateDir = image
	return fixture
}

func restoreOwedNewsRoot(t *testing.T, fixture coldDelegateFixture, reply func(call int) (llm.Response, error)) *owedNewsRoot {
	t.Helper()
	r := &owedNewsRoot{fixture: fixture, reply: reply}
	if r.reply == nil {
		r.reply = func(int) (llm.Response, error) { return agenttest.FinalResponse("noted"), nil }
	}
	fixture.client = llm.NewClient()
	fixture.client.Register(owedNewsModel{r})
	fixture.profile = withTestSessionNamer(fixture.client, NewOpenAIProfile("gpt-5.2"))
	r.Session = restoreSupervisionRoot(t, fixture, nil)
	r.SetNotifyFunc(func() { r.wakes.Add(1) })
	return r
}

// serveWakes runs the notification inputs the queued wakes start.
func (r *owedNewsRoot) serveWakes(t *testing.T) {
	t.Helper()
	for r.wakes.Swap(0) != 0 {
		if _, err := r.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
			t.Fatalf("notification input: %v", err)
		}
	}
}

// requireTold serves the queued wakes and requires that they, or a turn before
// them, woke the delegate for its news once.
func (r *owedNewsRoot) requireTold(t *testing.T) {
	t.Helper()
	r.serveWakes(t)
	r.waitForDelegate(t)
	if told, starts := r.told.Load(), attentionRunStarts(t, r.fixture); told != 1 || starts != 1 {
		t.Fatalf("the delegate read its news %d times in %d runs, want once", told, starts)
	}
}

// waitForDelegate waits until the woken delegate rests again.
func (r *owedNewsRoot) waitForDelegate(t *testing.T) {
	t.Helper()
	if r.subagents.get(r.fixture.childID) == nil {
		t.Fatal("nothing woke the delegate for the news it is owed")
	}
	waitForStableSupervisionRun(t, r.Session, r.fixture.childID)
}

// News for a delegate whose wake an open question turned away goes out when the
// question's answer has run, however that turn ends.
func TestNewsOwedToADelegateGoesOutBehindTheAnsweredQuestion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		fails bool
		hook  plugin.HookEvent
	}{
		{name: "answered"},
		{name: "the answer's turn fails", fails: true},
		{name: "a hook stops the answer's turn", hook: plugin.HookStop},
		{name: "a hook keeps the answer from the model", hook: plugin.HookUserPromptSubmit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := restoreOwedNewsRoot(t, newOwedNewsFixture(t), func(call int) (llm.Response, error) {
				switch {
				case call == 0:
					return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())), nil
				case call == 1 && tc.fails:
					return llm.Response{}, refusedByProvider()
				}
				return agenttest.FinalResponse("noted"), nil
			})
			driveAsk(t, r.Session)
			r.serveWakes(t)
			if r.told.Load() != 0 {
				t.Fatal("the delegate was woken over an open question")
			}
			if tc.hook != "" {
				r.hookRunner = hooks.NewRunner(nil, "")
				r.hookRunner.Add(tc.hook, plugin.RegisteredHook{
					Matcher: "*", Type: "command", Timeout: 5,
					Command: `printf '%s' '{"continue":false,"stopReason":"enough"}'`,
				})
			}
			if _, err := r.ProcessInput(tripwireCtx(t), "Postgres", nil); (err != nil) != tc.fails {
				t.Fatalf("the answer's turn ended with %v", err)
			}
			r.requireTold(t)
		})
	}
}

// News that comes for a delegate while the session waits behind a prompt that a
// hook stopped goes out, and the session's own model is not asked for it.
func TestNewsOwedToADelegateGoesOutBehindAStoppedPrompt(t *testing.T) {
	t.Parallel()
	r := restoreOwedNewsRoot(t, newOwedNewsFixture(t), nil)
	r.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {})
	r.mu.Lock()
	r.hookStoppedInput = true
	r.mu.Unlock()
	r.requireTold(t)
	if calls := r.calls.Load(); calls != 0 {
		t.Errorf("the session's own model was asked %d times", calls)
	}
}

// A Stop holds a delegate's news back with everything else, also over a restart;
// whatever the person sends next releases it.
func TestStopHoldsNewsOwedToADelegateUntilThePersonSpeaks(t *testing.T) {
	t.Parallel()
	input := []appwire.InputItem{{Type: "text", Text: "go on"}}
	for name, speak := range map[string]func(*Session) error{
		"start": func(s *Session) error {
			_, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "next", Input: input})
			return err
		},
		"queue": func(s *Session) error {
			_, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "next", Input: input})
			return err
		},
		"steer": func(s *Session) error {
			_, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "next", Input: input})
			return err
		},
	} {
		for _, restarted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restarted=%t", name, restarted), func(t *testing.T) {
				t.Parallel()
				fixture := newOwedNewsFixture(t)
				r := restoreOwedNewsRoot(t, fixture, nil)
				if _, err := r.InterruptClientMutation(tripwireCtx(t), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
					t.Fatalf("stop: %v", err)
				}
				if restarted {
					r = restoreOwedNewsRoot(t, killedProcess(t, fixture), nil)
				}
				r.serveWakes(t)
				if r.told.Load() != 0 {
					t.Fatal("a stopped conversation woke its delegate")
				}
				if err := speak(r.Session); err != nil {
					t.Fatalf("%s after the stop: %v", name, err)
				}
				r.requireTold(t)
			})
		}
	}
}

// A goal keeps one input going for as long as it runs. News for a delegate goes
// out between its turns and doesn't wait for the goal to end.
func TestNewsOwedToADelegateGoesOutWhileAGoalRuns(t *testing.T) {
	t.Parallel()
	fixture := newOwedNewsFixture(t)
	startsInGoal := -1
	r := restoreOwedNewsRoot(t, fixture, func(call int) (llm.Response, error) {
		if call == 2 {
			startsInGoal = attentionRunStarts(t, fixture)
			return agenttest.ToolCallResponse(updateGoalCall("g1", "complete")), nil
		}
		return agenttest.FinalResponse("noted"), nil
	})
	r.getOrCreateGoalStore().Set("keep going", time.Now())
	if _, err := r.ProcessInput(tripwireCtx(t), "begin", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if startsInGoal != 1 {
		t.Fatalf("delegate runs started for the news while the goal ran = %d, want 1", startsInGoal)
	}
	r.requireTold(t)
}

// runHeldTurn runs a person's turn while the delegate stays in its model call,
// and returns the ends that turn announced.
func (r *owedNewsRoot) runHeldTurn(t *testing.T, wokenBefore bool) []events.SessionEndData {
	t.Helper()
	r.holdDelegate = make(chan struct{})
	collect := drainEvents(r.Session)
	if wokenBefore {
		r.serveWakes(t)
	}
	if _, err := r.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	close(r.holdDelegate)
	r.waitForDelegate(t)
	r.Close()
	var ends []events.SessionEndData
	for _, ev := range collect() {
		if end, ok := ev.Data.(events.SessionEndData); ok && end.Reason == "input_complete" {
			ends = append(ends, end)
		}
	}
	return ends
}

// The turn behind which a delegate's news goes out still announces its own end.
func TestTurnThatWakesADelegateAnnouncesItsEnd(t *testing.T) {
	t.Parallel()
	r := restoreOwedNewsRoot(t, newOwedNewsFixture(t), nil)
	if ends := r.runHeldTurn(t, false); len(ends) != 1 {
		t.Fatalf("the person's turn announced %d ends, want 1", len(ends))
	}
}

// A conversation at rest reads idle while its delegate works on news it was
// woken for: that work is the delegate's to show, and nothing would correct the
// conversation's state when it ends.
func TestTurnThatEndsWhileAWokenDelegateWorksReadsIdle(t *testing.T) {
	t.Parallel()
	for _, wokenBefore := range []bool{false, true} {
		t.Run(fmt.Sprintf("woken before the turn=%t", wokenBefore), func(t *testing.T) {
			t.Parallel()
			ends := restoreOwedNewsRoot(t, newOwedNewsFixture(t), nil).runHeldTurn(t, wokenBefore)
			if len(ends) == 0 || ends[0].State != string(SessionIdle) {
				t.Fatalf("the person's turn announced the ends %+v, want one in state %q", ends, SessionIdle)
			}
		})
	}
}

// A stopped conversation that holds its delegate's news back reads idle: nothing
// moves it before the person does.
func TestStoppedConversationHoldingADelegatesNewsReadsIdle(t *testing.T) {
	t.Parallel()
	fixture := newOwedNewsFixture(t)
	r := restoreOwedNewsRoot(t, fixture, nil)
	if got := r.WireState(); got != string(SessionProcessing) {
		t.Fatalf("a conversation about to wake its delegate reads %q, want %q", got, SessionProcessing)
	}
	if _, err := r.InterruptClientMutation(tripwireCtx(t), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if got := r.WireState(); got != string(SessionIdle) {
		t.Errorf("after the stop the conversation reads %q, want %q", got, SessionIdle)
	}
	if got := restoreOwedNewsRoot(t, killedProcess(t, fixture), nil).WireState(); got != string(SessionIdle) {
		t.Errorf("after a restart the stopped conversation reads %q, want %q", got, SessionIdle)
	}
}

// A generation that finishes with attention still owed hands off to an
// attention successor only after it has announced its own result: while the
// tail is about to announce, the delegate is refused an attention wake; the
// parent then holds the original generation's delivery ahead of the
// successor's, and sees the original idle before the successor runs.
func TestDelegateAttentionSuccessorFollowsItsPredecessorsResult(t *testing.T) {
	t.Parallel()
	fixture := newOwnedJobDrainFixture(t)
	delegateID := fixture.result.DelegateID

	var mu sync.Mutex
	var lifecycles []string
	stream := fixture.parent.Events()
	stop := make(chan struct{})
	collected := make(chan struct{})
	record := func(ev events.SessionEvent) {
		if data, ok := ev.Data.(events.DelegateUpdatedData); ok && data.DelegateID == delegateID {
			mu.Lock()
			lifecycles = append(lifecycles, data.Lifecycle)
			mu.Unlock()
		}
	}
	go func() {
		defer close(collected)
		for {
			select {
			case ev := <-stream:
				record(ev)
			case <-stop:
				// select picks at random among ready cases, so events
				// already buffered when stop closes are drained here.
				for {
					select {
					case ev, ok := <-stream:
						if !ok {
							return
						}
						record(ev)
					default:
						return
					}
				}
			}
		}
	}()

	var wakeEligible []bool
	updateSessionTestConfig(fixture.child.sess, func(cfg *testConfig) {
		cfg.subagentBeforeGenerationAnnounced = func(*subagent) {
			c := fixture.parent.delegateController
			c.mu.Lock()
			eligible := c.delegateAttentionWakeEligibleLocked(delegateID)
			c.mu.Unlock()
			mu.Lock()
			wakeEligible = append(wakeEligible, eligible)
			mu.Unlock()
		}
	})

	fixture.releaseAndWait(t)
	fixture.requireHandledResult(t, 3, "owned shell handled")
	close(stop)
	<-collected

	mu.Lock()
	defer mu.Unlock()
	if len(wakeEligible) == 0 {
		t.Fatal("the finalize tail never reached its announcement")
	}
	if wakeEligible[0] {
		t.Fatal("an attention successor was eligible to start before the original generation announced its result")
	}
	pending, err := attentionReader.Pending(transcriptPath(fixture.parent.stateDir, fixture.parent.id), fixture.parent.id)
	if err != nil {
		t.Fatalf("read parent stable attention: %v", err)
	}
	if len(pending) != 2 || !strings.HasSuffix(pending[0], "/delivery/1") || !strings.HasSuffix(pending[1], "/delivery/2") {
		t.Fatalf("parent pending stable attention = %#v, want generation 1's delivery ahead of generation 2's", pending)
	}
	firstIdle, secondRun := -1, -1
	for i, lifecycle := range lifecycles {
		if lifecycle == string(delegateLifecycleIdle) && firstIdle < 0 {
			firstIdle = i
		}
		if lifecycle == string(delegateLifecycleRunning) && firstIdle >= 0 && secondRun < 0 {
			secondRun = i
		}
	}
	if firstIdle < 0 || secondRun < 0 {
		t.Fatalf("delegate lifecycles seen = %v, want the original's idle and then the successor running", lifecycles)
	}
}

func TestSubagentOwnedJobDrainQuietYield(t *testing.T) {
	t.Parallel()
	for _, reportFirst := range []bool{false, true} {
		name := "wait before report"
		if reportFirst {
			name = "quiet housekeeping preserves report"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			drainClock := newOwnedJobDrainClock()
			env := newHeldJobEnvironment(t.TempDir())
			afterShell := make(chan struct{})
			steps := []func(llm.Request) llm.Response{func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-test", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
			}}
			if reportFirst {
				steps = append(steps,
					func(llm.Request) llm.Response {
						return quietYieldResponse("reported", `{"content":"passed","next":"send_and_end_turn","output":{}}`)
					},
					func(llm.Request) llm.Response {
						close(afterShell)
						return quietYieldResponse("quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
					},
					func(llm.Request) llm.Response {
						return quietYieldResponse("unexpected", `{"content":"overwritten","next":"send_and_end_turn","output":{}}`)
					},
				)
			} else {
				steps = append(steps,
					func(llm.Request) llm.Response {
						return quietYieldResponse("quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
					},
					func(llm.Request) llm.Response {
						return quietYieldResponse("missing", `{"content":"missing output","next":"send_and_end_turn"}`)
					},
					func(llm.Request) llm.Response {
						return quietYieldResponse("reported", `{"content":"passed","next":"send_and_end_turn","output":{}}`)
					},
				)
			}
			adapter := newFakeAdapter("openai", steps...)
			parent := newSession(t, withEnv(env), withAdapter(adapter), withClock(drainClock), withStateDir(t.TempDir()), withConfig(minimalTestSessionConfig(t)))
			t.Cleanup(env.releaseJob)
			ctx := tripwireCtx(t)
			result := parent.createDelegate(ctx, delegateArgs{Task: "run go test", ResultSchema: map[string]any{
				"type": "object", "properties": map[string]any{}, "additionalProperties": false,
			}})
			if result.Err != nil {
				t.Fatal(result.Err)
			}
			_, childID, err := transcriptsearch.DecodeRef(result.TranscriptRef)
			if err != nil {
				t.Fatal(err)
			}
			child := parent.subagents.get(childID)
			child.mu.Lock()
			runDone := child.done
			child.mu.Unlock()
			select {
			case <-drainClock.drainEntered:
			case <-runDone:
				child.mu.Lock()
				defer child.mu.Unlock()
				t.Fatalf("delegate finished before entering drain: status %s, result %q, requests %d", child.status, child.result, len(adapter.Requests()))
			case <-ctx.Done():
				t.Fatal("delegate did not enter its drain")
			}
			if got := len(adapter.Requests()); got != 2 {
				t.Fatalf("provider requests before the shell finished = %d, want 2", got)
			}
			if got := len(rootPendingAttention(parent)); got != 0 {
				t.Fatalf("parent attention items before the shell finished = %d, want none", got)
			}
			env.releaseJob()
			select {
			case <-runDone:
			case <-ctx.Done():
				t.Fatal("delegate did not finish its drain")
			}
			if reportFirst {
				waitForOwnedJobDrainGeneration(t, child, afterShell, "reported shell completion attention")
			}
			requireQuietToolResult(t, child.sess, "quiet")
			wantRequests := 3
			if !reportFirst {
				wantRequests = 4
				if res := communicateToolResult(t, child.sess, "missing"); !res.IsError {
					t.Error("the required final output was omitted without a tool error")
				}
			}
			if requests := adapter.Requests(); len(requests) != wantRequests || !requestsContain(requests[2:], "child shell complete") {
				t.Fatalf("provider requests = %d, want %d including shell completion after the drain", len(requests), wantRequests)
			}
			packet := loadDelegateTerminalPacket(t, parent, result.DelegateID)
			aggregate := delegateAggregateSnapshot(t, parent.delegateController, result.DelegateID)
			if aggregate.LatestOutcome == nil || aggregate.LatestOutcome.Status != delegatestore.OutcomeCompleted || packet.Kind != delegatestore.PacketReported || string(packet.Message) != `"passed"` || string(packet.StructuredResult) != `{}` {
				t.Fatalf("terminal packet = %+v, want one completed report with empty structured output", packet)
			}
		})
	}
}

func TestSubagentOwnedJobDrainQuietHousekeepingKeepsEarlierReport(t *testing.T) {
	t.Parallel()
	profile := WithCommunicateOutputSchema(NewOpenAIProfile("gpt-5.2"), map[string]any{
		"type": "object", "properties": map[string]any{"count": map[string]any{"type": "integer"}},
		"required": []string{"count"},
	})
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		return quietYieldResponse("reported", `{"content":"passed","output":{"count":0}}`)
	}, func(llm.Request) llm.Response {
		return quietYieldResponse("housekeeping", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
	})
	cfg := minimalTestSessionConfig(t)
	cfg.spawn.depth, cfg.spawn.parentSessionID = 1, "test-parent"
	s := newSession(t, withProfile(profile), withAdapter(adapter), withConfig(cfg), withStateDir(t.TempDir()))
	ctx := tripwireCtx(t)
	if reply, err := s.ProcessInput(ctx, "report now", nil); err != nil || reply != "passed" {
		t.Fatalf("reply=%q, err=%v, want passed", reply, err)
	}
	enqueueCompletedJobNotification(t, s, "last-owned-job")
	if _, err := s.drainJobTreeKeepingReport(ctx); err != nil {
		t.Fatal(err)
	}
	requireQuietToolResult(t, s, "housekeeping")
	if reply, ok := s.communicatedReply(); !ok || reply != "passed" {
		t.Fatalf("report after housekeeping = %q (%v), want passed", reply, ok)
	}
	structured, ok := s.communicateStructured().(map[string]any)
	if !ok || structured["count"] != json.Number("0") || len(adapter.Requests()) != 2 {
		t.Fatalf("structured result after housekeeping=%#v, provider requests=%d, want count 0 and two requests", structured, len(adapter.Requests()))
	}
}

func TestSubagentOwnedJobDrainStandingWatchDoesNotAllowQuietYield(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "watch", Name: "job_watch", Arguments: json.RawMessage(`{"operation":"create","source":"self","after_seconds":3600}`)})
	}, func(llm.Request) llm.Response {
		return quietYieldResponse("quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
	}, func(llm.Request) llm.Response {
		return quietYieldResponse("reported", `{"content":"passed","output":{}}`)
	})
	parent := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()), withConfig(minimalTestSessionConfig(t)))
	ctx := tripwireCtx(t)
	result := parent.createDelegate(ctx, delegateArgs{Task: "watch and report", ResultSchema: map[string]any{"type": "object"}})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	_, childID, err := transcriptsearch.DecodeRef(result.TranscriptRef)
	if err != nil {
		t.Fatal(err)
	}
	child := parent.subagents.get(childID)
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("delegate did not report after dead-wait refusal")
	}
	if communicateToolResult(t, child.sess, "watch").IsError || !communicateToolResult(t, child.sess, "quiet").IsError || len(adapter.Requests()) != 3 {
		t.Fatal("the standing watch must install successfully but not permit a report-required yield")
	}
	if packet := loadDelegateTerminalPacket(t, parent, result.DelegateID); packet.Kind != delegatestore.PacketReported || string(packet.StructuredResult) != `{}` {
		t.Fatalf("terminal packet = %+v, want a report with empty structured output", packet)
	}
}

func TestSubagentOwnedJobDrainQuietYieldAwakesForNestedDelegate(t *testing.T) {
	t.Parallel()
	adapter := newMessagingAdapter("NESTED-WAITER", "NESTED-LEAF-A", "NESTED-LEAF-B")
	drainClock := newOwnedJobDrainClock()
	leafAWokeCoordinator := make(chan struct{})
	adapter.script("NESTED-WAITER", func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(
			llm.ToolCallData{ID: "spawn-a", Name: "delegate", Arguments: json.RawMessage(`{"prompt":"NESTED-LEAF-A: report proof A"}`)},
			llm.ToolCallData{ID: "spawn-b", Name: "delegate", Arguments: json.RawMessage(`{"prompt":"NESTED-LEAF-B: report proof B"}`)},
		)
	}, func(llm.Request) llm.Response {
		return quietYieldResponse("quiet-nested-1", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
	}, func(req llm.Request) llm.Response {
		if requestContainsText(req, "LEAF-A-PROOF") {
			close(leafAWokeCoordinator)
		}
		return quietYieldResponse("quiet-nested-2", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
	}, func(llm.Request) llm.Response {
		return agenttest.FinalResponse("nested proof received")
	})
	leafAEntered, releaseLeafA := make(chan struct{}), make(chan struct{})
	leafBEntered, releaseLeafB := make(chan struct{}), make(chan struct{})
	releaseA := sync.OnceFunc(func() { close(releaseLeafA) })
	releaseB := sync.OnceFunc(func() { close(releaseLeafB) })
	adapter.script("NESTED-LEAF-A", func(llm.Request) llm.Response {
		close(leafAEntered)
		<-releaseLeafA
		return agenttest.FinalResponse("LEAF-A-PROOF")
	})
	adapter.script("NESTED-LEAF-B", func(llm.Request) llm.Response {
		close(leafBEntered)
		<-releaseLeafB
		return agenttest.FinalResponse("LEAF-B-PROOF")
	})
	parent := newMessagingRoot(t, adapter, func(c *SessionConfig) {
		*c = minimalTestSessionConfig(t)
		c.StateDir, c.MaxSubagentDepth, c.clock = t.TempDir(), 2, drainClock
	})
	t.Cleanup(releaseA)
	t.Cleanup(releaseB)
	ctx := tripwireCtx(t)
	result := parent.createDelegate(ctx, delegateArgs{Task: "NESTED-WAITER: coordinate the leaves"})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	_, id, err := transcriptsearch.DecodeRef(result.TranscriptRef)
	if err != nil {
		t.Fatal(err)
	}
	child := parent.subagents.get(id)
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	for _, signal := range []<-chan struct{}{leafAEntered, leafBEntered, drainClock.drainEntered} {
		select {
		case <-signal:
		case <-ctx.Done():
			t.Fatal("worker never reached the drain with both nested delegates held")
		}
	}
	if got := len(adapter.requestsFor("NESTED-WAITER")); got != 2 || len(rootPendingAttention(parent)) != 0 {
		t.Fatalf("worker made %d requests or reported before the leaves could answer", got)
	}
	requireQuietToolResult(t, child.sess, "quiet-nested-1")
	releaseA()
	// Worker A's report must wake the coordinator while Worker B is still held.
	select {
	case <-leafAWokeCoordinator:
	case <-ctx.Done():
		t.Fatal("first nested worker report did not wake the quiet-parked coordinator while its sibling was still running")
	}
	releaseB()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("the second leaf's report did not wake and finish the worker")
	}
	requests := adapter.requestsFor("NESTED-WAITER")
	if len(requests) != 4 || !requestContainsText(requests[2], "LEAF-A-PROOF") || !requestContainsText(requests[3], "LEAF-B-PROOF") {
		t.Fatalf("worker requests = %d, want four with LEAF-A-PROOF in #3 and LEAF-B-PROOF in #4", len(requests))
	}
	if packet := loadDelegateTerminalPacket(t, parent, result.DelegateID); packet.Kind != delegatestore.PacketReported || string(packet.Message) != `"nested proof received"` {
		t.Fatalf("terminal packet = %+v, want the worker's one report after both nested wakes", packet)
	}
}

func TestSubagentOwnedJobDrainQuietYieldDefersSubagentStopHook(t *testing.T) {
	t.Parallel()
	assistantAndCommunicate := func(text, id, args string) llm.Response {
		resp := quietYieldResponse(id, args)
		resp.Message.Content = append([]llm.ContentPart{{Kind: llm.ContentText, Text: text}}, resp.Message.Content...)
		return resp
	}
	// stopBlockedSteps drives a Stop-blocked alternate report, a dead quiet
	// yield, a live background check, then the post-completion quiet yield
	// whose refusal depends on the finished job having settled.
	stopBlockedSteps := []func(llm.Request) llm.Response{
		// 1. Premature report with no background work -> blocked by Stop.
		func(llm.Request) llm.Response {
			return assistantAndCommunicate("PREMATURE_NO_WORK", "premature-no-work", `{"content":"premature without job"}`)
		},
		// 2. Quiet yield without outstanding work after block must be refused.
		func(llm.Request) llm.Response {
			return quietYieldResponse("dead-quiet-after-block", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		// 3. Start background check after dead-wait refusal, then attempt premature report while check runs -> blocked by Stop.
		func(req llm.Request) llm.Response {
			deadQuiet := findRequestToolResult(req.Messages, "dead-quiet-after-block")
			if deadQuiet == nil || !deadQuiet.IsError {
				return assistantAndCommunicate("DEAD_WAIT_NOT_REFUSED", "bad-report", `{"content":"dead wait unexpectedly succeeded"}`)
			}
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
		},
		func(llm.Request) llm.Response {
			return assistantAndCommunicate("PREMATURE_WHILE_RUNNING", "premature-running", `{"content":"premature while running"}`)
		},
		// 4. Quiet yield to wait for the running background check (verifying first-winner capture rejected premature-running while Stop ran).
		func(req llm.Request) llm.Response {
			premature := findRequestToolResult(req.Messages, "premature-running")
			contentStr := ""
			if premature != nil {
				contentStr, _ = premature.Content.(string)
			}
			if !strings.Contains(contentStr, `"accepted":false`) {
				return assistantAndCommunicate("SECOND_WINNER_LEAKED", "leaked-report", `{"content":"competing call won while Stop was active"}`)
			}
			return quietYieldResponse("quiet-wait-check", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		// 5. On notification wake after check finishes, try quiet yield without having settled a report -> refused, then send final report.
		func(llm.Request) llm.Response {
			return quietYieldResponse("post-check-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		func(req llm.Request) llm.Response {
			postCheckQuiet := findRequestToolResult(req.Messages, "post-check-quiet")
			if postCheckQuiet == nil || !postCheckQuiet.IsError {
				return assistantAndCommunicate("POST_CHECK_QUIET_NOT_REFUSED", "bad-post-check", `{"content":"post-check quiet yield unexpectedly succeeded"}`)
			}
			return assistantAndCommunicate("POST_BLOCK_DRAIN_ASSISTANT_PROOF", "verified-report", `{"content":"verified post-check report"}`)
		},
	}
	stopBlockedStopDecisions := []string{
		`{"decision":"block","reason":"start background check first"}`,
		`{"decision":"block","reason":"start background check first"}`,
		`{"decision":"block","reason":"wait for background check"}`,
		`{"decision":"block","reason":"wait for background check"}`,
		`{}`,
	}

	for _, tc := range []struct {
		name               string
		decision           string
		childStopDecisions []string
		steerDuringHook    string
		resultSchema       map[string]any
		steps              []func(llm.Request) llm.Response
		stopAtDrain        bool
		parkFinalization   bool
		// driveLeftoverAttention provokes the survivor of its own completion:
		// a completion row the generation leaves armed starts a successor
		// generation at the next wake, whose SubagentStop would be a duplicate
		// for a delegate that already settled its report. The harness drives it
		// explicitly so the count is judged after that generation settles
		// rather than racing the wake.
		driveLeftoverAttention bool
		// wantHookCount is the SubagentStop dispatch count the case expects; 0
		// means 1. wantStdinLast, when set, is a substring of the last
		// dispatch's stdin rather than the first's.
		wantHookCount      int
		wantStdinLast      string
		wantFiredAtDrain   bool
		wantStdinSubstring string
		wantFinalReport    string
		wantStructured     string
	}{
		{
			name:     "reports_on_wake",
			decision: `{"decision":"block","reason":"include HOOK_REVIEWED_PROOF"}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-1", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("POST_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"initial report"}`)
				},
				func(req llm.Request) llm.Response {
					if !requestContainsText(req, "HOOK_REVIEWED_PROOF") {
						return assistantAndCommunicate("MISSING_HOOK_FEEDBACK", "report-2", `{"content":"missing hook feedback"}`)
					}
					return assistantAndCommunicate("FINAL_REVIEWED_ASSISTANT", "report-2", `{"content":"final reviewed report"}`)
				},
			},
			wantFiredAtDrain:   false,
			wantStdinSubstring: "POST_DRAIN_ASSISTANT_PROOF",
			wantFinalReport:    `"final reviewed report"`,
		},
		{
			name:     "nudged_after_drain",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-1", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-2", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("POST_NUDGE_ASSISTANT_PROOF", "report-1", `{"content":"nudged report"}`)
				},
			},
			wantFiredAtDrain:   false,
			wantStdinSubstring: "POST_NUDGE_ASSISTANT_PROOF",
			wantFinalReport:    `"nudged report"`,
		},
		{
			name:     "already_reported_preserves_predrain_hook",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-housekeeping", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			wantFinalReport:        `"reported early"`,
		},
		{
			name:     "subtree_stop_during_quiet_drain_suppresses_hook",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-1", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			stopAtDrain:      true,
			wantFiredAtDrain: false,
		},
		{
			name:               "stop_blocked_report_then_quiet_yield",
			decision:           `{}`,
			childStopDecisions: stopBlockedStopDecisions,
			steps:              stopBlockedSteps,
			wantFiredAtDrain:   false,
			wantStdinSubstring: "POST_BLOCK_DRAIN_ASSISTANT_PROOF",
			wantFinalReport:    `"verified post-check report"`,
		},
		{
			// The same sequence with the finished job's finalization held
			// right after its stable attention arm, before the delivered
			// acknowledgement and the running-map delete. The notification wake
			// must still refuse the post-check quiet yield: the completion is
			// already the delegate's, so the finalizing job is not drainable
			// work.
			name:               "stop_blocked_report_then_quiet_yield_parked_finalization",
			decision:           `{}`,
			childStopDecisions: stopBlockedStopDecisions,
			steps:              stopBlockedSteps,
			parkFinalization:   true,
			wantFiredAtDrain:   false,
			wantStdinSubstring: "POST_BLOCK_DRAIN_ASSISTANT_PROOF",
			wantFinalReport:    `"verified post-check report"`,
		},
		{
			name:     "already_settled_report_allows_quiet_yield_after_later_block",
			decision: `{}`,
			childStopDecisions: []string{
				`{}`,
				`{"decision":"block","reason":"keep the first settled report"}`,
			},
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				// Settled primary report (Stop call #1 allows).
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("SETTLED_PRIMARY_PROOF", "primary-report", `{"content":"settled primary report"}`)
				},
				// Housekeeping notification wake: attempted replacement report is blocked by Stop call #2, then quiet yield succeeds without outstanding work because primary-report already settled.
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("BLOCKED_HOUSEKEEPING_DRAFT", "housekeeping-draft", `{"content":"blocked housekeeping draft"}`)
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-keep-settled", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantStdinSubstring:     "SETTLED_PRIMARY_PROOF",
			wantFinalReport:        `"settled primary report"`,
		},
		{
			// The successor a leftover row drives says something of its own, so
			// its stop is a new one the hook must review even though the report
			// it carries is unchanged.
			name:     "successor_assistant_turn_fires_hook_again",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("POST_WAKE_ASSISTANT_PROOF", "report-2", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-after-wake", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          2,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			wantStdinLast:          "POST_WAKE_ASSISTANT_PROOF",
			wantFinalReport:        `"reported early"`,
		},
		{
			// The successor settles a report whose text the delegate already
			// sent. It is still a report of its own, so the stop is reviewed:
			// the harness compares report identity, not text.
			name:     "successor_repeats_report_text_fires_hook_again",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(rawCommunicateCall("report-2", `{"content":"reported early"}`))
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          2,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			wantStdinLast:          `"reason":"complete"`,
			wantFinalReport:        `"reported early"`,
		},
		{
			// The successor answers the completion with assistant text and no
			// terminal report. That text is what the hook receives.
			name:     "successor_text_without_report_fires_hook_again",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					res := quietYieldResponse("quiet-after-wake", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
					res.Message.Content = append([]llm.ContentPart{{Kind: llm.ContentText, Text: "POST_WAKE_ASSISTANT_PROOF"}}, res.Message.Content...)
					return res
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          2,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			wantStdinLast:          "POST_WAKE_ASSISTANT_PROOF",
			wantFinalReport:        `"reported early"`,
		},
		{
			// Prose, then a tool-only acknowledgement. The prose is what the
			// generation said, so its stop is reviewed even though the last
			// turn carries no text.
			name:     "successor_prose_before_tool_only_ack_fires_hook",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					res := agenttest.ToolCallResponse(llm.ToolCallData{ID: "peek", Name: "job_list", Arguments: json.RawMessage(`{}`)})
					res.Message.Content = append([]llm.ContentPart{{Kind: llm.ContentText, Text: "POST_WAKE_PROSE"}}, res.Message.Content...)
					return res
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-after-prose", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          2,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			// The payload still carries the last turn, which is the tool-only
			// acknowledgement; the prose is what made the stop a new one.
			wantStdinLast:   `"reason":"complete"`,
			wantFinalReport: `"reported early"`,
		},
		{
			// Commentary the generation already spoke survives a Stop block on a
			// later, tool-only report: the veto discards that turn's draft, not
			// the prose the hook never reviewed.
			name:     "successor_commentary_survives_vetoed_tool_only_ack",
			decision: `{}`,
			childStopDecisions: []string{
				`{}`,
				`{"decision":"block","reason":"keep looking at the job"}`,
			},
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				// The wake inspects the finished job and says what it sees.
				func(llm.Request) llm.Response {
					res := agenttest.ToolCallResponse(llm.ToolCallData{ID: "peek", Name: "job_list", Arguments: json.RawMessage(`{}`)})
					res.Message.Content = append([]llm.ContentPart{{Kind: llm.ContentText, Text: "POST_WAKE_COMMENTARY"}}, res.Message.Content...)
					return res
				},
				// A tool-only report Stop blocks, then a quiet yield: the blocked
				// turn carried no text, so the commentary is still unreviewed.
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("", "blocked-report", `{"content":"checking the job"}`)
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-after-block", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          2,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			wantStdinLast:          `"reason":"complete"`,
			wantFinalReport:        `"reported early"`,
		},
		{
			// The first block of a report takes back that draft's prose. A second
			// block of the same held report reviews the draft it already took
			// back, so commentary written beside the retry still counts and
			// the stop is reviewed.
			name:     "successor_commentary_beside_reblocked_report_fires_hook",
			decision: `{}`,
			childStopDecisions: []string{
				`{}`,
				`{"decision":"block","reason":"keep looking at the job"}`,
				`{"decision":"block","reason":"still looking at the job"}`,
			},
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				// A report draft Stop blocks: the draft's prose is taken back.
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("BLOCKED_FIRST_DRAFT", "blocked-draft", `{"content":"checking the job"}`)
				},
				// The retry of the same held report carries commentary; Stop
				// blocks it again, and that is a new thing to review.
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("POST_BLOCK_COMMENTARY", "reblocked-draft", `{"content":"still checking the job"}`)
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-after-reblock", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          2,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			wantStdinLast:          `"reason":"complete"`,
			wantFinalReport:        `"reported early"`,
		},
		{
			// The negative control for the case above: the same re-blocked
			// report with no commentary beside the retry is not new speech, so
			// the hook stays silent.
			name:     "successor_reblocked_report_without_commentary_stays_silent",
			decision: `{}`,
			childStopDecisions: []string{
				`{}`,
				`{"decision":"block","reason":"keep looking at the job"}`,
				`{"decision":"block","reason":"still looking at the job"}`,
			},
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("BLOCKED_FIRST_DRAFT", "blocked-draft", `{"content":"checking the job"}`)
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("", "reblocked-draft", `{"content":"still checking the job"}`)
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-after-reblock", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          1,
			wantFinalReport:        `"reported early"`,
		},
		{
			// The wake re-sends the same short status text with no new report.
			// It spoke, so the stop is reviewed.
			name:     "successor_repeats_status_text_fires_hook",
			decision: `{}`,
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("PRE_DRAIN_ASSISTANT_PROOF", "report-1", `{"content":"reported early"}`)
				},
				func(llm.Request) llm.Response {
					res := quietYieldResponse("quiet-again", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
					res.Message.Content = append([]llm.ContentPart{{Kind: llm.ContentText, Text: "PRE_DRAIN_ASSISTANT_PROOF"}}, res.Message.Content...)
					return res
				},
			},
			driveLeftoverAttention: true,
			wantFiredAtDrain:       true,
			wantHookCount:          2,
			wantStdinSubstring:     "PRE_DRAIN_ASSISTANT_PROOF",
			wantStdinLast:          "PRE_DRAIN_ASSISTANT_PROOF",
			wantFinalReport:        `"reported early"`,
		},
		{
			name:            "steer_during_post_drain_subagent_stop_preserves_drain_report",
			decision:        `{}`,
			steerDuringHook: "STEER_DURING_SUBAGENT_STOP_KEEP",
			resultSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"ok": map[string]any{"type": "boolean"}},
				"required":   []any{"ok"},
			},
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-1", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("DRAIN_STRUCTURED_PROOF", "drain-report", `{"content":"drain report","output":{"ok":true}}`)
				},
				func(req llm.Request) llm.Response {
					if !requestContainsText(req, "STEER_DURING_SUBAGENT_STOP_KEEP") {
						return assistantAndCommunicate("MISSING_STEER", "bad-steer", `{"content":"steer missing","output":{"ok":false}}`)
					}
					return quietYieldResponse("quiet-after-steer", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
			},
			wantFiredAtDrain:   false,
			wantStdinSubstring: "DRAIN_STRUCTURED_PROOF",
			wantFinalReport:    `"drain report"`,
			wantStructured:     `{"ok":true}`,
		},
		{
			name:            "steer_during_post_drain_subagent_stop_allows_replacement_report",
			decision:        `{}`,
			steerDuringHook: "STEER_DURING_SUBAGENT_STOP_REPLACE",
			resultSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"ok": map[string]any{"type": "boolean"}},
				"required":   []any{"ok"},
			},
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{ID: "owned-job", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
				},
				func(llm.Request) llm.Response {
					return quietYieldResponse("quiet-1", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
				},
				func(llm.Request) llm.Response {
					return assistantAndCommunicate("DRAIN_INITIAL_PROOF", "drain-report", `{"content":"drain report","output":{"ok":true}}`)
				},
				func(req llm.Request) llm.Response {
					if !requestContainsText(req, "STEER_DURING_SUBAGENT_STOP_REPLACE") {
						return assistantAndCommunicate("MISSING_STEER", "bad-steer", `{"content":"steer missing","output":{"ok":true}}`)
					}
					return assistantAndCommunicate("REPLACED_AFTER_STEER_PROOF", "replacement-report", `{"content":"updated after steer","output":{"ok":false}}`)
				},
			},
			wantFiredAtDrain:   false,
			wantStdinSubstring: "DRAIN_INITIAL_PROOF",
			wantFinalReport:    `"updated after steer"`,
			wantStructured:     `{"ok":false}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			drainClock := newOwnedJobDrainClock()
			workDir := t.TempDir()
			env := newHeldJobEnvironment(workDir)
			hookLog := filepath.Join(workDir, "subagent-stop-stdin.jsonl")
			cmd := "(cat; printf '\\n') >> " + shellquote.Literal(hookLog) + "; printf '%s' " + shellquote.Literal(tc.decision)
			hookMap := map[string]any{"SubagentStop": []any{
				map[string]any{"matcher": "*", "hooks": []any{map[string]any{"type": "command", "command": cmd}}},
			}}
			if len(tc.childStopDecisions) > 0 {
				stopCounter := filepath.Join(workDir, "child-stop-count")
				var cases strings.Builder
				for i, d := range tc.childStopDecisions {
					cases.WriteString(strconv.Itoa(i+1) + ") printf '%s' " + shellquote.Literal(d) + " ;;\n")
				}
				stopCmd := "n=0; [ -f " + shellquote.Literal(stopCounter) + " ] && n=$(cat " + shellquote.Literal(stopCounter) + "); n=$((n+1)); printf '%s' \"$n\" > " + shellquote.Literal(stopCounter) + "; case \"$n\" in\n" + cases.String() + "*) printf '{}' ;;\nesac"
				hookMap["Stop"] = []any{
					map[string]any{"matcher": "*", "hooks": []any{map[string]any{"type": "command", "command": stopCmd}}},
				}
			}
			hooksRaw, err := json.Marshal(map[string]any{"hooks": hookMap})
			if err != nil {
				t.Fatal(err)
			}
			pluginDir := writePluginHooks(t, "subagent-stop-probe", string(hooksRaw))

			cfg := minimalTestSessionConfig(t)
			cfg.PluginDirs = []string{pluginDir}
			cfg.testOnly.sandboxProber = bwrapCapableProber(workDir)
			// successorStarted closes when a request reaches the provider from a
			// generation other than the predecessor: the child's done channel
			// is no longer the one this test captured. The predecessor re-arms
			// pending attention before it closes its own done channel, so the
			// successor can start while the predecessor is still running.
			successorStarted := make(chan struct{})
			var successorOnce sync.Once
			var successorMu sync.Mutex
			var successorChild *subagent
			var predecessorDone <-chan struct{}
			var successorDone chan struct{}
			steps := tc.steps
			if tc.driveLeftoverAttention {
				steps = make([]func(llm.Request) llm.Response, len(tc.steps))
				for i, step := range tc.steps {
					steps[i] = func(req llm.Request) llm.Response {
						successorMu.Lock()
						child, predecessor := successorChild, predecessorDone
						successorMu.Unlock()
						if child != nil && predecessor != nil {
							child.mu.Lock()
							done := child.done
							child.mu.Unlock()
							if done != predecessor {
								successorOnce.Do(func() {
									successorMu.Lock()
									successorDone = done
									successorMu.Unlock()
									close(successorStarted)
								})
							}
						}
						return step(req)
					}
				}
			}
			adapter := newFakeAdapter("openai", steps...)
			parent := newSession(t, withEnv(env), withAdapter(adapter), withClock(drainClock), withStateDir(t.TempDir()), withConfig(cfg))
			t.Cleanup(env.releaseJob)

			ctx := tripwireCtx(t)
			dArgs := delegateArgs{Task: "run job and report", ResultSchema: tc.resultSchema}
			if len(tc.childStopDecisions) > 0 {
				dArgs.Sandbox = "off"
			}
			result := parent.createDelegate(ctx, dArgs)
			if result.Err != nil {
				t.Fatal(result.Err)
			}
			_, childID, err := transcriptsearch.DecodeRef(result.TranscriptRef)
			if err != nil {
				t.Fatal(err)
			}
			child := parent.subagents.get(childID)
			child.mu.Lock()
			runDone := child.done
			child.mu.Unlock()
			successorMu.Lock()
			successorChild = child
			predecessorDone = runDone
			successorMu.Unlock()

			select {
			case <-drainClock.drainEntered:
			case <-runDone:
				t.Fatalf("delegate finished before entering drain: status=%s result=%q", child.status, child.result)
			case <-ctx.Done():
				t.Fatal("delegate did not enter owned-job drain")
			}

			_, statErr := os.Stat(hookLog)
			firedAtDrain := statErr == nil
			if firedAtDrain != tc.wantFiredAtDrain {
				earlyLog, _ := os.ReadFile(hookLog)
				t.Fatalf("SubagentStop fired before drain = %v (statErr=%v), want %v; earlyLog=%s", firedAtDrain, statErr, tc.wantFiredAtDrain, earlyLog)
			}

			if tc.stopAtDrain {
				if _, _, _, stopErr := parent.delegateController.StopSubtree(rootDelegateActor(parent.delegateRootSessionID), result.DelegateID); stopErr != nil {
					t.Fatalf("StopSubtree: %v", stopErr)
				}
			}
			if tc.steerDuringHook != "" {
				var steerOnce sync.Once
				updateSessionTestConfig(child.sess, func(testCfg *testConfig) {
					testCfg.subagentBeforeSettlement = func(*subagent) {
						steerOnce.Do(func() {
							steered := (delegateRuntime{owner: parent}).send(ctx, result.DelegateID, tc.steerDuringHook, 0)
							if steered.result.Err != nil || steered.result.Action != "steered" {
								t.Errorf("steer after post-drain SubagentStop = %+v", steered.result)
							}
						})
					}
				})
			}
			var waitParkedFinalization, releaseParkedFinalization func()
			if tc.parkFinalization {
				// The drain is parked after the pre-check quiet yield, so the
				// child's next tool after the completion wake is the post-check
				// quiet yield this test judges.
				waitParkedFinalization, releaseParkedFinalization = parkStableAttentionFinalization(ctx, t, child)
			}
			var shellDone <-chan struct{}
			if tc.driveLeftoverAttention {
				// The owned shell's done channel closes once its finalization
				// returns, wake callback included, so the drive below waits for
				// this rather than racing the automatic launch.
				shellJobID := liveOwnedShellJobID(t, child.sess.jobManager)
				shellDone, _ = child.sess.jobManager.JobDone(shellJobID)
			}
			env.releaseJob()
			if tc.parkFinalization {
				waitParkedFinalization()
				releaseParkedFinalization()
			}
			select {
			case <-runDone:
			case <-ctx.Done():
				t.Fatal("delegate did not finish after releasing background job")
			}
			if tc.driveLeftoverAttention {
				// The pre-drain report leaves the finished job's completion row
				// armed. The generation that owns it runs the turn that presents
				// it, so this drive starts no successor; a row left behind starts
				// one, whose SubagentStop is counted below.
				select {
				case <-shellDone:
				case <-ctx.Done():
					t.Fatal("owned shell did not finalize")
				}
				parent.driveChildIfNotStopGated(child)
				select {
				case <-successorStarted:
				case <-ctx.Done():
					t.Fatal("leftover attention row drove no successor generation")
				}
				successorMu.Lock()
				done := successorDone
				successorMu.Unlock()
				select {
				case <-done:
				case <-ctx.Done():
					t.Fatal("successor generation did not finish")
				}
			}
			if tc.stopAtDrain {
				if raw, readErr := os.ReadFile(hookLog); readErr == nil {
					t.Fatalf("stopped quiet-parked generation ran SubagentStop: %q", raw)
				} else if !os.IsNotExist(readErr) {
					t.Fatalf("stat SubagentStop log: %v", readErr)
				}
				return
			}

			rawLog, err := os.ReadFile(hookLog)
			if err != nil {
				t.Fatalf("read SubagentStop stdin log: %v", err)
			}
			wantHookCount := tc.wantHookCount
			if wantHookCount == 0 {
				wantHookCount = 1
			}
			lines := strings.Split(strings.TrimSpace(string(rawLog)), "\n")
			if len(lines) != wantHookCount {
				t.Fatalf("SubagentStop invocation count = %d, want %d:\n%s", len(lines), wantHookCount, rawLog)
			}
			if !strings.Contains(lines[0], tc.wantStdinSubstring) {
				t.Fatalf("SubagentStop stdin = %s, want substring %q", lines[0], tc.wantStdinSubstring)
			}
			if tc.wantStdinLast != "" && !strings.Contains(lines[len(lines)-1], tc.wantStdinLast) {
				t.Fatalf("last SubagentStop stdin = %s, want substring %q", lines[len(lines)-1], tc.wantStdinLast)
			}
			packet := loadDelegateTerminalPacket(t, parent, result.DelegateID)
			if packet.Kind != delegatestore.PacketReported || string(packet.Message) != tc.wantFinalReport {
				t.Fatalf("terminal packet = %+v, want message %s", packet, tc.wantFinalReport)
			}
			if tc.wantStructured != "" && string(packet.StructuredResult) != tc.wantStructured {
				t.Fatalf("terminal packet StructuredResult = %s, want %s", packet.StructuredResult, tc.wantStructured)
			}
		})
	}
}

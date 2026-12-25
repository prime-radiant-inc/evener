package agent

import (
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// stoppedNewsFixture is a root and one delegate that a watch reports to. The
// delegate answers every turn it takes.
type stoppedNewsFixture struct {
	idleDelegateRestoreInputFixture
	clk *agenttest.FakeClock
	// readBoth is set once one request of the delegate shows old and new news.
	readBoth atomic.Bool
	// drives counts the notification turns that delegates were given.
	drives atomic.Int64
}

func newStoppedNewsFixture(t *testing.T) *stoppedNewsFixture {
	t.Helper()
	cold := newColdDelegateFixture(t, "")
	f := &stoppedNewsFixture{idleDelegateRestoreInputFixture: returnableDelegateFixture(t, cold)}
	appendDelegateShellEventsAt(t, delegateCommandJournal(f.idleDelegateRestoreInputFixture))
	cold.adapter.setSteps(slices.Repeat([]func(llm.Request) llm.Response{func(req llm.Request) llm.Response {
		if requestContainsText(req, "news old") && requestContainsText(req, "news new") {
			f.readBoth.Store(true)
		}
		return agenttest.CommunicateResponse(true, "noted")
	}}, 20))
	return f
}

// start opens the root in a process that starts at the given time.
func (f *stoppedNewsFixture) start(t *testing.T, at time.Time) *Session {
	t.Helper()
	f.clk = agenttest.NewFakeClock()
	f.clk.Advance(at.Sub(f.clk.Now()))
	root, err := restoreDelegateResourceBootstrapSessionWithClock(f.client, f.profile, f.rootWorkingDir, f.meta, f.stateDir,
		testConfig{
			sandboxProber:  bwrapCapableProber(f.rootWorkingDir),
			driveLaunching: func() { f.drives.Add(1) },
		}, f.clk)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func (f *stoppedNewsFixture) news(t *testing.T, root *Session, name string) {
	t.Helper()
	state := watchSendOwedTo(f.idleDelegateRestoreInputFixture, name, 0)
	state.CreatedAt, state.UpdatedAt = f.clk.Now(), f.clk.Now()
	oweWatchSend(t, root, state)
	if err := root.drainPendingWatchSends(tripwireCtx(t)); err != nil {
		t.Fatal(err)
	}
	requireWatchSendReceived(t, f.idleDelegateRestoreInputFixture, state, 1)
}

func (f *stoppedNewsFixture) runs(root *Session) uint64 {
	c := root.delegateController
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.durable[f.delegateID].Generation
}

func (f *stoppedNewsFixture) requireNoRun(t *testing.T, root *Session, waiting int) {
	t.Helper()
	c := root.delegateController
	if _, err := root.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	if ids := c.unheldDelegateAttentionIDs(f.delegateID); len(ids) != 0 {
		t.Fatalf("news that wakes the stopped delegate = %v", ids)
	}
	c.mu.Lock()
	rows := len(c.durable[f.delegateID].PendingAttention)
	c.mu.Unlock()
	if runs := f.runs(root); rows != waiting || runs != 0 {
		t.Fatalf("news that waits = %d, want %d, and the delegate ran %d times", rows, waiting, runs)
	}
}

func (f *stoppedNewsFixture) requireOneRun(t *testing.T, root *Session) {
	t.Helper()
	c := root.delegateController
	settled := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		aggregate := c.durable[f.delegateID]
		return aggregate.Generation != 0 && !aggregate.CurrentRunOpen && len(aggregate.PendingAttention) == 0
	}
	if _, err := root.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "the delegate to read its news", settled)
	waitForRootAttention(t, root, 1)
	if _, err := root.ProcessInput(tripwireCtx(t), "go on", nil); err != nil {
		t.Fatal(err)
	}
	if runs := f.runs(root); runs != 1 || !settled() {
		t.Fatalf("the news started %d runs, want 1", runs)
	}
}

// stoppedBefore records, as an earlier process left them, a stop of the
// delegate and news that its source had saved but not delivered.
func (f *stoppedNewsFixture) stoppedBefore(t *testing.T) (nextStart time.Time) {
	t.Helper()
	request := stopRequestedEvent(f.delegateID)
	appendToDelegateJournal(t, &f.idleDelegateRestoreInputFixture, request)
	stored, err := delegatestoreEventsForTest(f.storePath)
	if err != nil {
		t.Fatal(err)
	}
	appendToDelegateJournal(t, &f.idleDelegateRestoreInputFixture, delegatestore.Event{
		Kind:                 delegatestore.EventDelegateSubtreeStopCompleted,
		TS:                   request.TS,
		DelegateID:           f.delegateID,
		SubtreeStopCompleted: &delegatestore.SubtreeStopCompleted{RequestSeq: stored[len(stored)-1].Seq},
	})
	state := watchSendOwedTo(f.idleDelegateRestoreInputFixture, "old", 0)
	state.CreatedAt, state.UpdatedAt = request.TS.Add(time.Minute), request.TS.Add(time.Minute)
	saveWatchSend(t, rootCommandJournal(f.idleDelegateRestoreInputFixture), state)
	return request.TS.Add(time.Hour)
}

func TestNewsForADelegateStoppedInThisProcessStartsNoRun(t *testing.T) {
	f := newStoppedNewsFixture(t)
	root := f.start(t, time.Unix(1_700_001_000, 0))
	defer root.Close()
	c := root.delegateController
	if _, _, _, err := c.StopSubtree(rootDelegateActor(root.ID()), f.delegateID); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	stop := c.stop
	c.mu.Unlock()
	if err := c.drainStop(tripwireCtx(t), stop, root); err != nil {
		t.Fatal(err)
	}
	f.clk.Advance(time.Minute)
	f.news(t, root, "new")
	f.requireNoRun(t, root, 1)
}

func TestNewsAfterAnOrderlyEndAndANewStartStartsOneRun(t *testing.T) {
	f := newStoppedNewsFixture(t)
	root := f.start(t, time.Unix(1_700_001_000, 0))
	root.Close()
	stored, err := delegatestoreEventsForTest(f.storePath)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(stored, func(event delegatestore.Event) bool { return event.SubtreeStopCompleted != nil }) {
		t.Fatal("the end of the root recorded no stop, so the test shows nothing")
	}
	root = f.start(t, time.Unix(1_700_002_000, 0))
	defer root.Close()
	f.clk.Advance(time.Minute)
	f.news(t, root, "new")
	f.requireOneRun(t, root)
}

func TestNewsSavedBeforeTheStartWaitsForNewNews(t *testing.T) {
	f := newStoppedNewsFixture(t)
	root := f.start(t, f.stoppedBefore(t))
	defer root.Close()
	if err := root.drainPendingWatchSends(tripwireCtx(t)); err != nil {
		t.Fatal(err)
	}
	f.requireNoRun(t, root, 1)

	f.clk.Advance(time.Minute)
	f.news(t, root, "new")
	f.requireOneRun(t, root)
	if !f.readBoth.Load() {
		t.Fatal("the run did not read the news that had waited")
	}
}

// The age is that of the news and not of the attempt to deliver it: a send that
// this process loads and hands over late is still of the time before it.
func TestNewsSavedBeforeTheStartAndDeliveredLaterStartsNoRun(t *testing.T) {
	f := newStoppedNewsFixture(t)
	nextStart := f.stoppedBefore(t)
	root := f.start(t, nextStart)
	defer root.Close()
	f.clk.Advance(time.Minute)
	for i, at := range []time.Time{nextStart.Add(-time.Minute), {}} {
		state := watchSendOwedTo(f.idleDelegateRestoreInputFixture, []string{"late", "undated"}[i], 0)
		state.CreatedAt, state.UpdatedAt = at, at
		oweWatchSend(t, root, state)
		if err := root.drainPendingWatchSends(tripwireCtx(t)); err != nil {
			t.Fatal(err)
		}
		f.requireNoRun(t, root, 2+i)
	}
}

// A delegate that owes a send held by a stop is not driven for as long as the
// stop takes, and its send goes out when the stop is over.
func TestWatchSendHeldByAStopDoesNotDriveItsSource(t *testing.T) {
	f := newStoppedNewsFixture(t)
	receiver := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_receiver", "")
	root := f.start(t, time.Unix(1_700_001_000, 0))
	defer root.Close()
	_, sub, err := root.restoreColdDelegateAttentionRuntime(f.delegateID)
	if err != nil {
		t.Fatal(err)
	}
	source := sub.sess
	c := root.delegateController
	if _, _, _, err := c.StopSubtree(rootDelegateActor(root.ID()), receiver.delegateID); err != nil {
		t.Fatal(err)
	}
	state := watchSendOwedTo(receiver, "held", 0)
	state.Key.VisibleSessionID, state.SourceDelegateID = source.ID(), f.delegateID
	oweWatchSend(t, source, state)

	// A drive rests when it is over or waits on the clock for its next pass.
	waiters := f.clk.BlockedCount()
	rests := func() bool {
		sub.mu.Lock()
		driving := sub.driving
		sub.mu.Unlock()
		return source.inputsInFlight.Load() == 0 || !driving && f.clk.BlockedCount() > waiters
	}
	if !root.driveSubagentNotificationTurn(sub) {
		t.Fatal("the source was not driven")
	}
	const seconds = 10
	for range seconds {
		testwait.Until(t, "the drive of the source to rest", rests)
		f.clk.Advance(driveRedriveMinInterval)
	}
	testwait.Until(t, "the drive of the source to rest", rests)
	if drives := f.drives.Load(); drives != 1 {
		t.Fatalf("the source was driven %d times in %d seconds of the stop, want once", drives, seconds)
	}

	c.mu.Lock()
	stop := c.stop
	c.mu.Unlock()
	if err := c.drainStop(tripwireCtx(t), stop, root); err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "the held send to go out", func() bool { return !source.jobManager.hasPendingWatchSends() })
	requireWatchSendReceived(t, receiver, state, 1)
}

func TestWatchSendIsSavedOnceHoweverOftenItIsTried(t *testing.T) {
	f := newStoppedNewsFixture(t)
	root := f.start(t, time.Unix(1_700_001_000, 0))
	defer root.Close()
	c := root.delegateController
	state := watchSendOwedTo(f.idleDelegateRestoreInputFixture, "tried", 0)
	cfg := oweWatchSend(t, root, state)
	if _, _, _, err := c.StopSubtree(rootDelegateActor(root.ID()), f.delegateID); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := root.jobManager.deliverPendingWatchSend(cfg, state, true); !watchSendMustWait(err) {
			t.Fatalf("a send under a stop ended with %v, want it to wait", err)
		}
	}
	if got := watchSendEventCount(t, root, jobstore.EventWatchSendPending); got != 1 {
		t.Fatalf("the journal holds the waiting send %d times, want once", got)
	}
}

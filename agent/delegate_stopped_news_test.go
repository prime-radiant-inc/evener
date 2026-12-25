package agent

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// stoppedNewsFixture is a root and one delegate that a watch reports to. The
// delegate answers every turn it takes.
type stoppedNewsFixture struct {
	idleDelegateRestoreInputFixture
	clk     *agenttest.FakeClock
	adapter *fakeAdapter
	// readBoth is set once one request of the delegate shows old and new news.
	readBoth atomic.Bool
	// drives counts the notification turns that delegates were given.
	drives atomic.Int64
}

func newStoppedNewsFixture(t *testing.T) *stoppedNewsFixture {
	t.Helper()
	cold := newColdDelegateFixture(t, "")
	f := &stoppedNewsFixture{idleDelegateRestoreInputFixture: returnableDelegateFixture(t, cold), adapter: cold.adapter}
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
	requireWatchSendReceived(t, f.idleDelegateRestoreInputFixture, f.oweNews(t, root, name), 1)
}

func (f *stoppedNewsFixture) oweNews(t *testing.T, root *Session, name string) jobstore.WatchSendState {
	t.Helper()
	state := watchSendOwedTo(f.idleDelegateRestoreInputFixture, name, 0)
	state.CreatedAt, state.UpdatedAt = f.clk.Now(), f.clk.Now()
	oweWatchSend(t, root, state)
	if err := root.drainPendingWatchSends(tripwireCtx(t)); err != nil {
		t.Fatal(err)
	}
	return state
}

// stop stops the delegate, which rests, and returns once the stop is complete.
func (f *stoppedNewsFixture) stop(t *testing.T, root *Session) {
	t.Helper()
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
	f.stop(t, root)
	f.clk.Advance(time.Minute)
	state := f.oweNews(t, root, "new")
	f.requireNoRun(t, root, 0)
	requireOwedWatchSends(t, root, state.DeliveryID)
	if root.jobManager.hasPendingWatchSends() {
		t.Fatal("news that waits for the next run of its receiver asks for a drain")
	}
}

// watch arms a watch of the delegate on what the root says.
func (f *stoppedNewsFixture) watch(t *testing.T, root *Session) *jobManager {
	t.Helper()
	jm := root.jobManager
	cfg, err := newWatchConfig(watchArgs{
		Target:             runtimeMessageAliasCaller,
		Events:             []string{"communicate"},
		StableReceiver:     true,
		ReceiverSessionID:  delegateChildSession(f.idleDelegateRestoreInputFixture),
		ReceiverDelegateID: f.delegateID,
	}, jm.now(), "")
	if err != nil {
		t.Fatal(err)
	}
	jm.mu.Lock()
	jm.watches[watchKey{
		VisibleSessionID:   root.ID(),
		Target:             cfg.target,
		SendTo:             cfg.send.To,
		ReceiverSessionID:  cfg.receiverSessionID,
		ReceiverDelegateID: cfg.receiverDelegateID,
	}] = cfg
	jm.mu.Unlock()
	return jm
}

// While a delegate rests after a stop, the news of one watch folds into its
// latest frame, and the first request of the next run holds that frame.
func TestNewsForAStoppedDelegateFoldsUntilItsNextRun(t *testing.T) {
	f := newStoppedNewsFixture(t)
	source := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_cold_source", f.delegateID)
	root := f.start(t, time.Unix(1_700_001_000, 0))
	defer root.Close()
	f.stop(t, root)
	jm := f.watch(t, root)
	const matches = 50
	for i := range matches {
		onSessionEventKD(jm, events.EventCommunicate, events.CommunicateData{Message: fmt.Sprintf("match %d.", i+1)})
		if err := root.drainPendingWatchSends(tripwireCtx(t)); err != nil {
			t.Fatal(err)
		}
	}
	cold := watchSendOwedTo(f.idleDelegateRestoreInputFixture, "cold", 0)
	cold.Key.VisibleSessionID, cold.SourceDelegateID = delegateChildSession(source), source.delegateID
	saveWatchSend(t, delegateCommandJournal(source), cold)
	f.requireNoRun(t, root, 0)

	requests := len(f.adapter.Requests())
	if out := (delegateRuntime{owner: root}).send(tripwireCtx(t), f.delegateID, "go on", 0); out.result.Err != nil {
		t.Fatal(out.result.Err)
	}
	testwait.Until(t, "the first request of the run", func() bool { return len(f.adapter.Requests()) > requests })
	first := f.adapter.Requests()[requests]
	frames := 0
	for _, message := range first.Messages {
		if strings.Contains(message.Text(), "match ") {
			frames++
		}
	}
	if frames != 1 || !requestContainsText(first, fmt.Sprintf("match %d.", matches)) || !requestContainsText(first, cold.Frame) {
		t.Fatalf("the first request holds %d frames of the watch, want only the latest, and the news of a source without a runtime", frames)
	}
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
	f.requireNoRun(t, root, 0)
	requireOwedWatchSends(t, root, "wd_old")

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
	owed := []string{"wd_old"}
	for i, at := range []time.Time{nextStart.Add(-time.Minute), {}} {
		state := watchSendOwedTo(f.idleDelegateRestoreInputFixture, []string{"late", "undated"}[i], 0)
		state.CreatedAt, state.UpdatedAt = at, at
		oweWatchSend(t, root, state)
		if err := root.drainPendingWatchSends(tripwireCtx(t)); err != nil {
			t.Fatal(err)
		}
		f.requireNoRun(t, root, 0)
		owed = append(owed, state.DeliveryID)
		slices.Sort(owed)
		requireOwedWatchSends(t, root, owed...)
	}
}

// A delegate that owes a send held by a stop is not driven for as long as the
// stop takes. Its send goes out when the stop is over, or when a receiver that was
// stopped runs again.
func TestWatchSendHeldByAStopDoesNotDriveItsSource(t *testing.T) {
	for _, end := range []string{"receiver", "source"} {
		t.Run("stopped "+end, func(t *testing.T) {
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
			stopped := receiver.delegateID
			if end == "source" {
				stopped = f.delegateID
			}
			if _, _, _, err := c.StopSubtree(rootDelegateActor(root.ID()), stopped); err != nil {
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
			if end == "receiver" {
				if out := (delegateRuntime{owner: root}).send(tripwireCtx(t), stopped, "go on", 0); out.result.Err != nil {
					t.Fatal(out.result.Err)
				}
			}
			testwait.Until(t, "the held send to go out", func() bool { return watchSendEventCount(t, source, jobstore.EventWatchSendDelivered) == 1 })
			requireWatchSendReceived(t, receiver, state, 1)
		})
	}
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

// close closes the delegate for good, as the removal of its lane does.
func (f *stoppedNewsFixture) close(t *testing.T, root *Session) {
	t.Helper()
	plans, err := root.delegateController.closeSharedDelegateResumability(root, f.delegateID, sharedWorkspaceLaneRemovalReason)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.executeDelegateMutationPlans(plans); err != nil {
		t.Fatal(err)
	}
}

func (f *stoppedNewsFixture) rootReceived(t *testing.T, state jobstore.WatchSendState) int {
	t.Helper()
	return countAttentionEntries(t, transcriptPath(f.stateDir, f.meta.ID), stableWatchAttentionID(state))
}

// A delegate that is closed for good has no next run, and neither has one below
// it. What waited for that run goes to the root.
func TestNewsThatWaitedForADelegateGoesToTheRootWhenItIsClosed(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		coldSource, resident, nested bool
	}{
		{name: "live source"},
		{name: "live source, receiver with a runtime", resident: true},
		{name: "live source, receiver below the closed one", nested: true},
		{name: "source without a runtime", coldSource: true},
		{name: "source without a runtime, receiver below the closed one", coldSource: true, nested: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStoppedNewsFixture(t)
			source := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_source", "")
			receiver := f.idleDelegateRestoreInputFixture
			if tc.nested {
				receiver = addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_nested", f.delegateID)
			}
			start := time.Unix(1_700_001_000, 0)
			root := f.start(t, start)
			defer func() { root.Close() }()
			if tc.resident {
				if _, _, err := root.restoreColdDelegateAttentionRuntime(f.delegateID); err != nil {
					t.Fatal(err)
				}
			}
			f.stop(t, root)
			f.clk.Advance(time.Minute)
			state := watchSendOwedTo(receiver, "waited", 0)
			state.Key.VisibleSessionID, state.SourceDelegateID = delegateChildSession(source), source.delegateID
			state.CreatedAt, state.UpdatedAt = f.clk.Now(), f.clk.Now()
			if tc.coldSource {
				saveWatchSend(t, delegateCommandJournal(source), state)
			} else {
				_, sub, err := root.restoreColdDelegateAttentionRuntime(source.delegateID)
				if err != nil {
					t.Fatal(err)
				}
				oweWatchSend(t, sub.sess, state)
				if err := root.drainPendingWatchSends(tripwireCtx(t)); err != nil {
					t.Fatal(err)
				}
				requireOwedWatchSends(t, sub.sess, state.DeliveryID)
			}
			f.close(t, root)
			if tc.nested {
				testwait.Until(t, "the root to have attention to hand on", func() bool { return len(root.delegateController.unheldDelegateAttentionIDs(receiver.delegateID)) != 0 })
				if _, err := root.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
					t.Fatal(err)
				}
			}
			testwait.Until(t, "the root to receive the news", func() bool { return f.rootReceived(t, state) != 0 })
			root.Close()
			root = f.start(t, start.Add(time.Hour))
			if got := f.rootReceived(t, state); got != 1 {
				t.Fatalf("the root has the news %d times, want once", got)
			}
		})
	}
}

// News that already waited when the process started is no less owed: a closure
// in the new process sends it on at once.
func TestNewsSavedBeforeTheStartGoesToTheRootWhenItsDelegateIsClosed(t *testing.T) {
	for _, restarts := range []int{1, 2} {
		t.Run(fmt.Sprintf("restarts %d", restarts), func(t *testing.T) {
			f := newStoppedNewsFixture(t)
			source := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_source", "")
			start := time.Unix(1_700_001_000, 0)
			root := f.start(t, start)
			f.stop(t, root)
			f.clk.Advance(time.Minute)
			state := f.sendOf(source, f.idleDelegateRestoreInputFixture)
			saveWatchSend(t, delegateCommandJournal(source), state)
			for range restarts {
				root.Close()
				start = start.Add(time.Hour)
				root = f.start(t, start)
			}
			f.close(t, root)
			if _, err := root.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
				t.Fatal(err)
			}
			if got := f.rootReceived(t, state); got != 1 {
				t.Errorf("the root has the news %d times after the closure, want once", got)
			}
			root.Close()
			root = f.start(t, start.Add(time.Hour))
			defer root.Close()
			if got := f.rootReceived(t, state); got != 1 {
				t.Fatalf("the root has the news %d times after the next start, want once", got)
			}
		})
	}
}

// sendOf is a send of source to receiver, saved now.
func (f *stoppedNewsFixture) sendOf(source, receiver idleDelegateRestoreInputFixture) jobstore.WatchSendState {
	state := watchSendOwedTo(receiver, "waited", 0)
	state.Key.VisibleSessionID, state.SourceDelegateID = delegateChildSession(source), source.delegateID
	state.CreatedAt, state.UpdatedAt = f.clk.Now(), f.clk.Now()
	return state
}

// A delegate below a closed one takes no turn any more, so its own loop cannot
// send on what it owes the closed one, whether it owes it at the closure or
// saves it later.
func TestNewsOwedByADelegateBelowTheClosedOneGoesToTheRoot(t *testing.T) {
	for _, owedAtClosure := range []bool{true, false} {
		t.Run(fmt.Sprintf("owed at the closure %t", owedAtClosure), func(t *testing.T) {
			f := newStoppedNewsFixture(t)
			source := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_source", f.delegateID)
			start := time.Unix(1_700_001_000, 0)
			root := f.start(t, start)
			f.stop(t, root)
			f.clk.Advance(time.Minute)
			_, sub, err := root.restoreColdDelegateAttentionRuntime(source.delegateID)
			if err != nil {
				t.Fatal(err)
			}
			state := f.sendOf(source, f.idleDelegateRestoreInputFixture)
			if owedAtClosure {
				oweWatchSend(t, sub.sess, state)
				f.close(t, root)
				if got := f.rootReceived(t, state); got != 1 {
					t.Fatalf("the root has the news %d times after the closure, want once", got)
				}
			} else {
				f.close(t, root)
				oweWatchSend(t, sub.sess, state)
			}
			sub.sess.Close()
			root.Close()
			root = f.start(t, start.Add(time.Hour))
			defer root.Close()
			if got := f.rootReceived(t, state); got != 1 {
				t.Fatalf("the root has the news %d times after the next start, want once", got)
			}
		})
	}
}

// A run that uses up the last turn of its delegate closes it, and with it the
// ones below, whose news then has no next run to wait for.
func TestNewsGoesToTheRootWhenARunClosesTheDelegateAbove(t *testing.T) {
	f := newStoppedNewsFixture(t)
	source := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_source", "")
	receiver := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_nested", f.delegateID)
	root := f.start(t, time.Unix(1_700_001_000, 0))
	defer root.Close()
	f.stop(t, root)
	f.clk.Advance(time.Minute)
	state := f.sendOf(source, receiver)
	saveWatchSend(t, delegateCommandJournal(source), state)
	_, sub, err := root.restoreColdDelegateAttentionRuntime(f.delegateID)
	if err != nil {
		t.Fatal(err)
	}
	sub.sess.mu.Lock()
	sub.sess.cfg.MaxTurns, sub.sess.turns = 1, 1
	sub.sess.mu.Unlock()
	_ = (delegateRuntime{owner: root}).send(tripwireCtx(t), f.delegateID, "go on", 0)
	c := root.delegateController
	testwait.Until(t, "the run to close the delegate", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !c.durable[f.delegateID].Resumable && !c.durable[f.delegateID].CurrentRunOpen
	})
	testwait.Until(t, "the news to leave its source", func() bool {
		stored, err := jobstore.ReadEvents(delegateCommandJournal(source))
		return err == nil && len(jobstore.FoldWatchSends(stored).Pending) == 0
	})
	testwait.Until(t, "the root to receive the news", func() bool {
		if _, err := root.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
			t.Fatal(err)
		}
		return f.rootReceived(t, state) == 1
	})
}

// The root takes over the news of a closed delegate, also when the process ended
// between its taking the news and the record of that at the source.
func TestNewsOfAClosedDelegateReachesOnlyTheRootAfterACrash(t *testing.T) {
	f := newStoppedNewsFixture(t)
	source := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_source", "")
	receiver := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_nested", f.delegateID)
	state := watchSendOwedTo(receiver, "waited", 0)
	state.Key.VisibleSessionID, state.SourceDelegateID = delegateChildSession(source), source.delegateID
	saveWatchSend(t, delegateCommandJournal(source), state)
	appendToDelegateJournal(t, &f.idleDelegateRestoreInputFixture, delegatestore.Event{
		Kind:               delegatestore.EventDelegateResumabilityClosed,
		TS:                 state.UpdatedAt.Add(time.Minute),
		DelegateID:         receiver.delegateID,
		ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: sharedWorkspaceLaneRemovalReason},
	})
	if _, err := appendColdDelegateNotificationDurablyWithOpen(transcriptPath(f.stateDir, f.meta.ID), f.meta.ID, stableWatchAttentionID(state), stableWatchNotificationContent(state.Frame), state.UpdatedAt, transcript.OpenWriterForSession); err != nil {
		t.Fatal(err)
	}
	root := f.start(t, time.Unix(1_700_001_000, 0))
	defer root.Close()
	if got := f.rootReceived(t, state); got != 1 {
		t.Fatalf("the root has the news %d times, want once", got)
	}
	requireWatchSendReceived(t, f.idleDelegateRestoreInputFixture, state, 0)
}

// A closed delegate that had read the news leaves only its record owed, so a
// start gives the news to nobody else.
func TestNewsThatADelegateReadBeforeItWasClosedStaysItsOwn(t *testing.T) {
	f := newStoppedNewsFixture(t)
	source := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_source", "")
	receiver := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_nested", f.delegateID)
	state := watchSendOwedTo(receiver, "read", 0)
	state.Key.VisibleSessionID, state.SourceDelegateID = delegateChildSession(source), source.delegateID
	saveWatchSend(t, delegateCommandJournal(source), state)
	attentionID := stableWatchAttentionID(state)
	if _, err := appendColdDelegateNotificationDurablyWithOpen(receiver.transcriptPath, delegateChildSession(receiver), attentionID, stableWatchNotificationContent(state.Frame), state.UpdatedAt, transcript.OpenWriterForSession); err != nil {
		t.Fatal(err)
	}
	appendToDelegateJournal(t, &f.idleDelegateRestoreInputFixture, attentionResolvedEvent(receiver.delegateID, attentionID), delegatestore.Event{
		Kind:               delegatestore.EventDelegateResumabilityClosed,
		TS:                 state.UpdatedAt.Add(time.Minute),
		DelegateID:         receiver.delegateID,
		ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: sharedWorkspaceLaneRemovalReason},
	})
	root := f.start(t, time.Unix(1_700_001_000, 0))
	defer root.Close()
	if got := f.rootReceived(t, state); got != 0 {
		t.Fatalf("the root has the news %d times, want none", got)
	}
	requireWatchSendReceived(t, f.idleDelegateRestoreInputFixture, state, 0)
	requireWatchSendReceived(t, receiver, state, 1)
	requireNothingOwedBy(t, source)
}

func requireNothingOwedBy(t *testing.T, source idleDelegateRestoreInputFixture) {
	t.Helper()
	testwait.Until(t, "the source to owe nothing", func() bool {
		stored, err := jobstore.ReadEvents(delegateCommandJournal(source))
		return err == nil && len(jobstore.FoldWatchSends(stored).Pending) == 0
	})
}

func (f *stoppedNewsFixture) resume(t *testing.T, root *Session, delegateID string) {
	t.Helper()
	if out := (delegateRuntime{owner: root}).send(tripwireCtx(t), delegateID, "go on", 0); out.result.Err != nil {
		t.Fatal(out.result.Err)
	}
}

// The run that begins while its source is being released cannot fetch the news.
// The end of the release sends it on.
func TestNewsForADelegateResumedDuringTheReleaseOfItsSource(t *testing.T) {
	f := newStoppedNewsFixture(t)
	source := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_source", "")
	root := f.start(t, time.Unix(1_700_001_000, 0))
	defer root.Close()
	f.stop(t, root)
	f.clk.Advance(time.Minute)
	state := f.sendOf(source, f.idleDelegateRestoreInputFixture)
	saveWatchSend(t, delegateCommandJournal(source), state)
	entries := []delegateRuntimeReclamationEntry{{delegateID: source.delegateID, runtime: newSession(t)}}
	root.delegateController.beginRuntimeReleaseInFlight(entries)
	requests := len(f.adapter.Requests())
	f.resume(t, root, f.delegateID)
	testwait.Until(t, "the first request of the run", func() bool { return len(f.adapter.Requests()) > requests })
	requireWatchSendReceived(t, f.idleDelegateRestoreInputFixture, state, 0)
	root.delegateController.endRuntimeReleaseInFlight(entries)
	requireNothingOwedBy(t, source)
	requireWatchSendReceived(t, f.idleDelegateRestoreInputFixture, state, 1)
}

// Two receivers of one source resume at once: the second finds the source taken
// by the hand-over to the first, which then sees to the second as well.
func TestNewsForTwoDelegatesResumedAtOnce(t *testing.T) {
	f := newStoppedNewsFixture(t)
	source := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_source", "")
	second := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_second", "")
	root := f.start(t, time.Unix(1_700_001_000, 0))
	defer root.Close()
	f.stop(t, root)
	(&stoppedNewsFixture{idleDelegateRestoreInputFixture: second}).stop(t, root)
	f.clk.Advance(time.Minute)
	toFirst, toSecond := f.sendOf(source, f.idleDelegateRestoreInputFixture), f.sendOf(source, second)
	toSecond.Key.WatchID, toSecond.DeliveryID = "watch_second", "wd_second"
	saveWatchSend(t, delegateCommandJournal(source), toFirst)
	saveWatchSend(t, delegateCommandJournal(source), toSecond)

	c := root.delegateController
	var refused atomic.Bool
	// sourceTaken releases the controller's lock, which its caller took.
	sourceTaken := func() bool {
		defer c.mu.Unlock()
		return c.reclaiming[source.delegateID] != 0
	}
	// handingOver reports whether the source is taken. The clock is also read
	// under the controller's lock, where this must not wait for it.
	handingOver := func() bool {
		for range 1000 {
			if c.mu.TryLock() {
				return sourceTaken()
			}
			runtime.Gosched()
		}
		return false
	}
	c.mu.Lock()
	now := c.now
	c.now = func() time.Time {
		if !refused.Load() && handingOver() && refused.CompareAndSwap(false, true) {
			if out := (delegateRuntime{owner: root}).send(tripwireCtx(t), second.delegateID, "go on", 0); out.result.Err != nil {
				t.Error(out.result.Err)
			}
			testwait.Until(t, "the second delegate to find the source taken", func() bool {
				c.mu.Lock()
				defer c.mu.Unlock()
				_, noted := c.coldWatchOwed[source.delegateID]
				return noted
			})
		}
		return now()
	}
	c.mu.Unlock()
	f.resume(t, root, f.delegateID)
	requireNothingOwedBy(t, source)
	if !refused.Load() {
		t.Fatal("the second delegate did not resume during the hand-over to the first")
	}
	requireWatchSendReceived(t, f.idleDelegateRestoreInputFixture, toFirst, 1)
	requireWatchSendReceived(t, second, toSecond, 1)
}

func TestNewsOfAStoppedDelegateClosedWithoutAHandOverGoesToTheRootAtTheNextStart(t *testing.T) {
	f := newStoppedNewsFixture(t)
	source := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_source", "")
	nextStart := f.stoppedBefore(t)
	state := watchSendOwedTo(f.idleDelegateRestoreInputFixture, "waited", 0)
	state.Key.VisibleSessionID, state.SourceDelegateID = delegateChildSession(source), source.delegateID
	saveWatchSend(t, delegateCommandJournal(source), state)
	appendToDelegateJournal(t, &f.idleDelegateRestoreInputFixture, delegatestore.Event{
		Kind:               delegatestore.EventDelegateResumabilityClosed,
		TS:                 nextStart.Add(-time.Minute),
		DelegateID:         f.delegateID,
		ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: sharedWorkspaceLaneRemovalReason},
	})
	for range 2 {
		root := f.start(t, nextStart)
		root.Close()
		if got := f.rootReceived(t, state); got != 1 {
			t.Fatalf("the root has the news %d times, want once", got)
		}
	}
}

// The last frame of an ended watch that waits for the next run of a stopped
// delegate does not keep that delegate's lane: nobody can clear such a watch.
func TestNewsThatWaitsForAStoppedDelegateDoesNotKeepItsLane(t *testing.T) {
	f := newStoppedNewsFixture(t)
	root := f.start(t, time.Unix(1_700_001_000, 0))
	defer root.Close()
	f.stop(t, root)
	f.clk.Advance(time.Minute)
	state := f.oweNews(t, root, "waits")
	requireOwedWatchSends(t, root, state.DeliveryID)
	if root.subtreeWatchesTargeting(f.delegateID, delegateChildSession(f.idleDelegateRestoreInputFixture)) {
		t.Fatal("the news that waits for the delegate counts as a watch on it")
	}
}

// retire ends the process as an idle interval does, and fails if anything holds
// it.
func (f *stoppedNewsFixture) retire(t *testing.T, root *Session) {
	t.Helper()
	c := retirementEvidenceController(t, root)
	claim, state, err := c.TryClaim(true)
	if err != nil || claim == nil {
		t.Fatalf("the process does not retire: %+v %v", state, err)
	}
	prepared, err := c.Prepare(tripwireCtx(t), claim)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(claim); err != nil {
		t.Fatal(err)
	}
	if err := c.DrainReaders(tripwireCtx(t)); err != nil {
		t.Fatal(err)
	}
	if err := root.ReleaseForRetirement(tripwireCtx(t), prepared); err != nil {
		t.Fatal(err)
	}
}

// News that waits at its source for the next run of a stopped delegate is saved
// there. It keeps no process alive, and that run reads it in whichever process.
func TestNewsThatWaitsForAStoppedDelegateOutlivesTheProcess(t *testing.T) {
	const (
		rootSource = "the root"
		liveSource = "a delegate"
		coldSource = "a delegate without a runtime"
	)
	for _, end := range []struct {
		name string
		end  func(f *stoppedNewsFixture, t *testing.T, root *Session)
	}{
		{"retired", (*stoppedNewsFixture).retire},
		{"closed", func(_ *stoppedNewsFixture, _ *testing.T, root *Session) { root.Close() }},
	} {
		for _, sourceKind := range []string{rootSource, liveSource, coldSource} {
			t.Run(end.name+", news of "+sourceKind, func(t *testing.T) {
				f := newStoppedNewsFixture(t)
				source := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_source", "")
				appendDelegateShellEventsAt(t, delegateCommandJournal(source))
				start := time.Unix(1_700_001_000, 0)
				root := f.start(t, start)
				f.stop(t, root)
				f.clk.Advance(time.Minute)
				state := watchSendOwedTo(f.idleDelegateRestoreInputFixture, "waits", 0)
				state.CreatedAt, state.UpdatedAt = f.clk.Now(), f.clk.Now()
				if sourceKind != rootSource {
					state.Key.VisibleSessionID, state.SourceDelegateID = delegateChildSession(source), source.delegateID
				}
				switch sourceKind {
				case rootSource:
					oweWatchSend(t, root, state)
				case liveSource:
					_, sub, err := root.restoreColdDelegateAttentionRuntime(source.delegateID)
					if err != nil {
						t.Fatal(err)
					}
					// A restored delegate has a reminder of the restart queued for its
					// next turn, which holds retirement whatever else it owes.
					sub.sess.mu.Lock()
					sub.sess.steeringQueue = nil
					sub.sess.mu.Unlock()
					oweWatchSend(t, sub.sess, state)
				case coldSource:
					saveWatchSend(t, delegateCommandJournal(source), state)
				}
				if err := root.drainPendingWatchSends(tripwireCtx(t)); err != nil {
					t.Fatal(err)
				}
				requireWatchSendReceived(t, f.idleDelegateRestoreInputFixture, state, 0)
				end.end(f, t, root)

				root = f.start(t, start.Add(time.Hour))
				defer root.Close()
				f.requireNoRun(t, root, 0)
				requests := len(f.adapter.Requests())
				if out := (delegateRuntime{owner: root}).send(tripwireCtx(t), f.delegateID, "go on", 0); out.result.Err != nil {
					t.Fatal(out.result.Err)
				}
				testwait.Until(t, "the first request of the run", func() bool { return len(f.adapter.Requests()) > requests })
				if !requestContainsText(f.adapter.Requests()[requests], state.Frame) {
					t.Fatal("the next run of the delegate does not read the news")
				}
				requireWatchSendReceived(t, f.idleDelegateRestoreInputFixture, state, 1)
			})
		}
	}
}

// The delegate's next run in a later process also fetches news that a source
// without a runtime saved in that process.
func TestNewsOfAColdSourceReachesTheRunAfterARestart(t *testing.T) {
	f := newStoppedNewsFixture(t)
	source := addDelegateBelow(t, &f.idleDelegateRestoreInputFixture, "dlg_source", "")
	start := time.Unix(1_700_001_000, 0)
	root := f.start(t, start)
	f.stop(t, root)
	root.Close()
	root = f.start(t, start.Add(time.Hour))
	defer root.Close()
	state := watchSendOwedTo(f.idleDelegateRestoreInputFixture, "waits", 0)
	state.Key.VisibleSessionID, state.SourceDelegateID = delegateChildSession(source), source.delegateID
	saveWatchSend(t, delegateCommandJournal(source), state)
	requests := len(f.adapter.Requests())
	if out := (delegateRuntime{owner: root}).send(tripwireCtx(t), f.delegateID, "go on", 0); out.result.Err != nil {
		t.Fatal(out.result.Err)
	}
	testwait.Until(t, "the first request of the run", func() bool { return len(f.adapter.Requests()) > requests })
	if !requestContainsText(f.adapter.Requests()[requests], state.Frame) {
		t.Fatal("the next run of the delegate does not read the news")
	}
	requireWatchSendReceived(t, f.idleDelegateRestoreInputFixture, state, 1)
}

// The end of the process ends an armed watch, but not the news it still owes.
func TestNewsOfAnArmedWatchOutlivesTheClosedSession(t *testing.T) {
	f := newStoppedNewsFixture(t)
	start := time.Unix(1_700_001_000, 0)
	root := f.start(t, start)
	f.stop(t, root)
	f.clk.Advance(time.Minute)
	onSessionEventKD(f.watch(t, root), events.EventCommunicate, events.CommunicateData{Message: "match."})
	if err := root.drainPendingWatchSends(tripwireCtx(t)); err != nil {
		t.Fatal(err)
	}
	f.requireNoRun(t, root, 0)
	root.Close()
	root = f.start(t, start.Add(time.Hour))
	defer root.Close()
	f.requireNoRun(t, root, 0)
	if owed := root.jobManager.pendingWatchSendDeliveries(nil); len(owed) != 1 {
		t.Fatalf("the root owes %d sends after the restart, want 1", len(owed))
	}
}

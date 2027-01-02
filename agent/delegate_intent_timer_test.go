package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/children"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func TestDelegateResourceStop_ForegroundShellTimeoutAbortsUncommittedReceipt(t *testing.T) {
	c, jm, lease, clock := newStableShellReceiptHarness(t)
	failAppendN(jm, jobstore.EventJobStarted, 1)
	executor := newDelayedSuccessStreamingExecutor()
	t.Cleanup(func() {
		select {
		case <-executor.release:
		default:
			close(executor.release)
		}
	})
	beforeToken := c.nextToken
	result := make(chan shelltool.Result, 1)
	go func() {
		result <- runShell(context.Background(), jm, executor, shelltool.Request{Command: "timeout before commit", BlockTimeoutMS: shellReceiptBlockTimeoutMS})
	}()
	clock.Advance(clock.awaitBlockTimer(t))
	got := <-result
	if got.Reason != "start_failed" {
		t.Fatalf("foreground timeout commit failure = %+v, want start_failed", got)
	}
	c.mu.Lock()
	workCount := len(c.work)
	afterToken := c.nextToken
	c.mu.Unlock()
	if afterToken != beforeToken+1 || workCount != 0 {
		t.Fatalf("uncommitted timeout receipt token %d→%d work=%d, want one Begin followed by exact Abort", beforeToken, afterToken, workCount)
	}
	if _, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "test complete"}); err != nil {
		t.Fatalf("finish stable owner: %v", err)
	}
}

func TestDelegateResourceStop_ForegroundShellTimeoutReportsCommittedShellOnce(t *testing.T) {
	c, jm, lease, clock := newStableShellReceiptHarness(t)
	// The decoy is a sentry: it is a parked waiter of the class that stole the
	// old count-based advance (#6003). The duration wait below cannot consume
	// it; a revert to BlockUntil(1) can. See shellReceiptClock.
	decoy := clock.AfterFunc(time.Hour, func() {})
	defer decoy.Stop()
	executor := newDelayedSuccessStreamingExecutor()
	result := make(chan shelltool.Result, 1)
	go func() {
		result <- runShell(context.Background(), jm, executor, shelltool.Request{Command: "promote then finish", BlockTimeoutMS: shellReceiptBlockTimeoutMS})
	}()
	clock.Advance(clock.awaitBlockTimer(t))
	var got shelltool.Result
	select {
	case got = <-result:
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after the block timer advanced")
	}
	if got.JobID == "" || got.Reason != "foreground_timeout" {
		t.Fatalf("foreground timeout = %+v, want promoted shell", got)
	}
	c.mu.Lock()
	var token delegateWorkToken
	for _, work := range c.work {
		if work.committed && work.jobID == got.JobID {
			token = work.token
		}
	}
	c.mu.Unlock()
	if token == (delegateWorkToken{}) {
		t.Fatalf("promoted shell %q has no committed controller receipt", got.JobID)
	}
	// Rebinding the resident child affects new starts only. The promoted
	// shell still belongs to the run that admitted it.
	finishDelegateDeliveryGeneration(t, c, lease, "first")
	next := startDelegateSuccessorGeneration(t, c, lease.delegateID, &Session{jobManager: jm})
	defer finishDelegateDeliveryGeneration(t, c, next, "second")
	jm.bindDelegateParent(c, next.delegateID, c.shellAdmission(next), nil, nil)
	c.mu.Lock()
	work := c.work[token.processID]
	pinned := work != nil && work.owner == lease
	c.mu.Unlock()
	close(executor.release)
	waitForShellDone(t, jm, got.JobID)
	if !pinned {
		t.Fatal("rebind lost the original generation's shell reservation")
	}
	c.mu.Lock()
	workCount := len(c.work)
	c.mu.Unlock()
	if workCount != 0 {
		t.Fatalf("finished promoted shell retained %d controller receipts", workCount)
	}
	if _, err := c.ReportShellFinished(token, got.JobID); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("second ReportShellFinished = %v, want exact-once stale receipt", err)
	}
}

// A finalizing shell leaves jm.runs before it resolves its stable-delegate
// receipt, so a wait that reads only the run registry reports a shell finished
// while the controller still holds its process receipt. The wait must outlive
// the running-map entry and settle on the receipt.
func TestDelegateResourceStop_FinishedShellWaitOutlivesRunningMapRemoval(t *testing.T) {
	c, jm, _, _ := newStableShellReceiptHarness(t)
	const jobID = "job_finalizing"
	_, _, begin := jm.currentJobParent()
	receipt, err := begin(jobID)
	if err != nil {
		t.Fatalf("begin stable shell receipt: %v", err)
	}
	if err := receipt.Commit(func() {}); err != nil {
		t.Fatalf("commit stable shell receipt: %v", err)
	}

	// jm.runs deliberately holds no entry for jobID: this is the exact
	// finalization window, after the removal and before the receipt is dropped.
	// The receipt is released on the wait's own look at it, so only a wait that
	// looks past the run registry at all can settle here.
	setShellReceiptPollHook(t, func(polled string) {
		if polled == jobID {
			receipt.Finish()
		}
	})

	waitForShellDone(t, jm, jobID)

	c.mu.Lock()
	workCount := len(c.work)
	c.mu.Unlock()
	if workCount != 0 {
		t.Fatalf("wait settled with %d controller receipts still held", workCount)
	}
}

func TestDelegateResourceStop_ShellAdmissionSurvivesWatchDetachAndClose(t *testing.T) {
	c, jm, _, _ := newStableShellReceiptHarness(t)
	// Shell admission belongs to the bound generation, independent of the
	// controller used for watches.
	jm.mu.Lock()
	jm.watchTree = nil
	jm.mu.Unlock()
	run, err := jm.newDelayedShell(shelltool.Request{Command: "true"})
	if err != nil {
		t.Fatal(err)
	}
	if run.DelegateShell == nil {
		jm.discardDelayedShell(run)
		t.Fatal("shell started without a reservation")
	}
	// A close can abandon the running entry as the start commits. Either
	// ordering must settle the original reservation exactly once.
	go jm.abandonRunningJobs()
	if err := run.DelegateShell.Commit(run.Signal); err != nil {
		t.Error(err)
	}
	select {
	case <-run.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("close did not resolve the shell")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.work) != 0 {
		t.Fatalf("close left %d shell reservations", len(c.work))
	}
}

func TestDelegateResourceStop_TimeoutRaceCannotLeakStopMembership(t *testing.T) {
	c, jm, lease, clock := newStableShellReceiptHarness(t)
	executor := newSignalCompletesStreamingExecutor()
	result := make(chan shelltool.Result, 1)
	go func() {
		result <- runShell(context.Background(), jm, executor, shelltool.Request{Command: "timeout races stop", BlockTimeoutMS: shellReceiptBlockTimeoutMS})
	}()
	clock.awaitBlockTimer(t)
	// Capture the exact completion before cancellation. Finalization removes the
	// job from jm.runs before it resolves the stable-delegate receipt and
	// closes done, so a lookup after the race can mistake "removed" for "done".
	jm.mu.Lock()
	runningJobs := jm.runs.Len()
	var shellDone <-chan struct{}
	for _, run := range jm.runs.All() {
		shellDone = run.Done()
	}
	jm.mu.Unlock()
	if runningJobs != 1 || shellDone == nil {
		t.Fatalf("running shells before stop = %d, want one completion signal", runningJobs)
	}
	stopResult, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	c.mu.Lock()
	workMembership := len(c.stop.work)
	c.mu.Unlock()
	if workMembership != 1 {
		t.Fatalf("stop captured %d foreground shell receipts, want one uncommitted receipt", workMembership)
	}
	executeDelegateCancelPlan(cancelPlan)
	clock.Advance(shellReceiptBlockTimeout)
	got := <-result
	if got.Settle != nil {
		got.JobID = got.Settle(true)
	}
	select {
	case <-shellDone:
	case <-time.After(30 * time.Second):
		t.Fatal("timeout-race shell did not finish")
	}
	if _, err := c.FinishGeneration(lease, delegateFinish{}); err != nil {
		t.Fatalf("FinishGeneration after shell race: %v", err)
	}
	if _, err := c.Reconcile(emptyDelegateReconcileEvidence(c)); err != nil {
		t.Fatalf("Reconcile after timeout race: %v", err)
	}
	select {
	case <-stopResult.done:
	default:
		t.Fatal("timeout race leaked stop membership")
	}
	c.mu.Lock()
	workCount := len(c.work)
	c.mu.Unlock()
	if workCount != 0 {
		t.Fatalf("timeout race retained %d controller shell receipts", workCount)
	}
}

// shellReceiptClock signals every timer runShell arms. BlockUntil(n) accepts
// any parked waiter — a reminder AfterFunc, a finalize backoff sleep — so a
// test that advances the clock after it can fire before runShell arms its
// block timer, leaving runShell parked in its select forever (#6003). These
// fixtures wait on the block timer's own creation instead.
type shellReceiptClock struct {
	*agenttest.FakeClock
	timers chan time.Duration
}

// shellReceiptBlockTimeoutMS is the foreground block request these fixtures
// pass to runShell. The request is rounded up to job.MinBlockTimeoutMS, and
// that floor is the duration runShell arms.
const shellReceiptBlockTimeoutMS = 1

const shellReceiptBlockTimeout = time.Duration(job.MinBlockTimeoutMS) * time.Millisecond

func newShellReceiptClock() *shellReceiptClock {
	return &shellReceiptClock{FakeClock: agenttest.NewFakeClock(), timers: make(chan time.Duration, 1)}
}

func (c *shellReceiptClock) NewTimer(d time.Duration) clock.Timer {
	timer := c.FakeClock.NewTimer(d)
	select {
	case c.timers <- d:
	default:
		// One slot holds the only timer these fixtures arm. A dropped signal
		// fails awaitBlockTimer loudly instead of parking runShell here.
	}
	return timer
}

// awaitBlockTimer waits until runShell arms its foreground block timer. These
// fixtures pass MaxRuntimeMS zero, so runShell creates no other timer before
// the block timeout; a different timer being armed first is reported rather
// than silently advanced past.
func (c *shellReceiptClock) awaitBlockTimer(t *testing.T) time.Duration {
	t.Helper()
	select {
	case armed := <-c.timers:
		if armed != shellReceiptBlockTimeout {
			t.Fatalf("shell armed timer %s, want the %s block timeout", armed, shellReceiptBlockTimeout)
		}
		return armed
	case <-time.After(30 * time.Second):
		t.Fatalf("runShell never armed its %s block timeout", shellReceiptBlockTimeout)
		return 0
	}
}

func newStableShellReceiptHarness(t *testing.T) (*delegateTreeController, *jobManager, delegateLease, *shellReceiptClock) {
	t.Helper()
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	jm := newTestJM(t)
	clock := newShellReceiptClock()
	jm.clock = clock
	jm.bindDelegateParent(c, lease.delegateID, c.shellAdmission(lease), nil, nil)
	return c, jm, lease, clock
}

// The controller's intent channel (docs/specs/2026-10-11-delegate-latest-intent-
// design.md, "A separate intent channel"): ReportIntent journals the open
// generation's newest stated tool intent, keeps it on the live state, and
// publishes it with a five-second floor — while advancing no supervision
// clock at all. These tests pin the channel's controller contract; the
// delegatestore fold they ride is pinned in internal/delegatestore.

// newIntentChannelHarness seeds one running delegate on the controller
// harness, the same seed the activity publish tests use, and returns the
// journal path so a test can prove what did and did not append.
func newIntentChannelHarness(t *testing.T, turnLimit int) (*delegateTreeController, delegateLease, string) {
	t.Helper()
	c, path := newDelegateControllerTestHarness(t, turnLimit, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	return c, delegateLease{delegateID: "dlg_target", generation: 1}, path
}

// intentChannelFrames collects every published snapshot row.
type intentChannelFrames struct {
	rows []delegateSnapshot
}

func (log *intentChannelFrames) install(c *delegateTreeController) {
	c.emitUpdate = func(plan delegateUpdatePlan) {
		log.rows = append(log.rows, plan.rows...)
	}
}

// intentJournalLines counts the durable events the journal file holds — the
// direct proof an intent report did or did not append.
func intentJournalLines(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read delegate journal: %v", err)
	}
	return bytes.Count(raw, []byte{'\n'})
}

// liveIntentState copies a delegate's live state under the controller lock.
func liveIntentState(t *testing.T, c *delegateTreeController, delegateID string) delegateLiveState {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	live := c.live[delegateID]
	if live == nil {
		t.Fatalf("delegate %s has no live state", delegateID)
	}
	return *live
}

// durableIntentState copies a delegate's folded aggregate under the lock.
func durableIntentState(t *testing.T, c *delegateTreeController, delegateID string) delegatestore.Aggregate {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.durable[delegateID]
	if aggregate == nil {
		t.Fatalf("delegate %s has no folded state", delegateID)
	}
	return *aggregate
}

// TestReportIntentUnchangedFoldedIntentIsNoOp pins the channel's short-circuit:
// a report whose Excerpt-bounded value equals the folded intent appends nothing
// and publishes nothing, mirroring ReportActivityPhase's own no-op.
func TestReportIntentUnchangedFoldedIntentIsNoOp(t *testing.T) {
	c, lease, path := newIntentChannelHarness(t, 1)
	seedDelegateControllerRunning(t, c, "dlg_second", "")
	second := delegateLease{delegateID: "dlg_second", generation: 1}
	var frames intentChannelFrames
	frames.install(c)
	at := time.Unix(200, 0).UTC()

	if err := c.ReportIntent(lease, at, "Reading the board's row tests."); err != nil {
		t.Fatalf("first ReportIntent: %v", err)
	}
	if len(frames.rows) != 1 || frames.rows[0].latestIntent != "Reading the board's row tests." {
		t.Fatalf("first intent published %d rows, want one row carrying the stated line", len(frames.rows))
	}
	lines := intentJournalLines(t, path)
	revision := durableIntentState(t, c, lease.delegateID).ProjectionRevision

	if err := c.ReportIntent(lease, at.Add(time.Second), "Reading the board's row tests."); err != nil {
		t.Fatalf("unchanged ReportIntent: %v", err)
	}
	if got := intentJournalLines(t, path); got != lines {
		t.Fatalf("unchanged report appended %d journal lines, want 0", got-lines)
	}
	if len(frames.rows) != 1 {
		t.Fatalf("unchanged report published %d rows, want the one from before", len(frames.rows))
	}
	if got := durableIntentState(t, c, lease.delegateID).ProjectionRevision; got != revision {
		t.Fatalf("unchanged report advanced the projection revision from %d to %d", revision, got)
	}
	if got := liveIntentState(t, c, lease.delegateID).intent; got != "Reading the board's row tests." {
		t.Fatalf("live intent = %q after an unchanged report", got)
	}

	// A report that states no intent against an empty folded line is the same
	// no-op: nothing appends, nothing publishes.
	if err := c.ReportIntent(second, at, ""); err != nil {
		t.Fatalf("empty ReportIntent against an empty line: %v", err)
	}
	if got := intentJournalLines(t, path); got != lines {
		t.Fatalf("empty-vs-empty report appended %d journal lines, want 0", got-lines)
	}
	if len(frames.rows) != 1 {
		t.Fatalf("empty-vs-empty report published %d rows, want the one from before", len(frames.rows))
	}
}

// TestReportIntentFailedAppendLeavesStateUntouched pins the stop-at-failure
// order: when the journal append fails, nothing else happens — the live state
// keeps the standing line, no frame publishes, the fold never sees the report.
func TestReportIntentFailedAppendLeavesStateUntouched(t *testing.T) {
	c, lease, path := newIntentChannelHarness(t, 1)
	var frames intentChannelFrames
	frames.install(c)
	at := time.Unix(200, 0).UTC()
	if err := c.ReportIntent(lease, at, "Reading the board's row tests."); err != nil {
		t.Fatalf("first ReportIntent: %v", err)
	}
	lines := intentJournalLines(t, path)

	if err := c.store.Close(); err != nil {
		t.Fatalf("close the delegate journal: %v", err)
	}
	if err := c.ReportIntent(lease, at.Add(time.Minute), "Fixing the parser."); err == nil {
		t.Fatal("ReportIntent succeeded against a closed journal")
	}
	if got := intentJournalLines(t, path); got != lines {
		t.Fatalf("failed report appended %d journal lines, want 0", got-lines)
	}
	if got := liveIntentState(t, c, lease.delegateID).intent; got != "Reading the board's row tests." {
		t.Fatalf("failed report moved the live line to %q", got)
	}
	if got := durableIntentState(t, c, lease.delegateID).LatestIntent; got != "Reading the board's row tests." {
		t.Fatalf("failed report moved the folded line to %q", got)
	}
	if len(frames.rows) != 1 {
		t.Fatalf("failed report published %d rows, want the one from before", len(frames.rows))
	}
}

// TestReportIntentAdvancesNoSupervisionClock pins the spec's central
// divergence from ReportActivityPhase: intent is display-only state. Firing
// nothing but intent reports leaves the quiet baseline, the drain-grace clock
// and the quiet rearm byte-for-byte where they were — including while a quiet
// wake is pending, which any accepted activity report would rearm.
func TestReportIntentAdvancesNoSupervisionClock(t *testing.T) {
	c, lease, _ := newIntentChannelHarness(t, 1)
	base := time.Unix(150, 0).UTC()
	c.mu.Lock()
	live := c.live[lease.delegateID]
	live.activityAt = base
	live.productiveActivityAt = base
	live.quietSequence = 5
	live.quietNotified = true
	live.quietNotifiedAt = base
	c.mu.Unlock()

	report := func(at time.Time, intent string) {
		t.Helper()
		if err := c.ReportIntent(lease, at, intent); err != nil {
			t.Fatalf("ReportIntent(%q): %v", intent, err)
		}
	}
	report(base.Add(30*time.Second), "Reading the board's row tests.")
	report(base.Add(31*time.Second), "Fixing the parser.")
	report(base.Add(32*time.Second), "Running the suite.")

	after := liveIntentState(t, c, lease.delegateID)
	if !after.activityAt.Equal(base) {
		t.Fatalf("intent reports moved the quiet baseline: activityAt = %v, want %v", after.activityAt, base)
	}
	if !after.productiveActivityAt.Equal(base) {
		t.Fatalf("intent reports moved the drain clock: productiveActivityAt = %v, want %v", after.productiveActivityAt, base)
	}
	if after.quietNotified != true || after.quietSequence != 5 || !after.quietNotifiedAt.Equal(base) {
		t.Fatalf("intent reports rearmed the quiet cadence: notified=%t sequence=%d notifiedAt=%v, want the pending wake untouched", after.quietNotified, after.quietSequence, after.quietNotifiedAt)
	}
	if after.quietClaim != nil {
		t.Fatal("intent reports left a quiet claim behind")
	}

	// Control: an activity report in the same state does move every one of
	// those clocks, so the assertions above are not vacuous.
	if err := c.ReportActivity(lease, base.Add(40*time.Second)); err != nil {
		t.Fatalf("control ReportActivity: %v", err)
	}
	control := liveIntentState(t, c, lease.delegateID)
	if !control.activityAt.Equal(base.Add(40 * time.Second)) {
		t.Fatalf("control activity did not move the quiet baseline: activityAt = %v", control.activityAt)
	}
	if control.quietNotified || control.quietSequence != 6 {
		t.Fatalf("control activity did not rearm the quiet cadence: notified=%t sequence=%d", control.quietNotified, control.quietSequence)
	}
}

// TestReportIntentPublishesAfterQuiescentGapAndNeverDrops pins the amended
// publication floor: an intent change publishes immediately only once at least
// five seconds have passed since the last publication of any kind. Inside the
// window the change is journaled and held pending, and rides the next
// publication of any kind — the next activity report carries the newest line,
// never a dropped one.
func TestReportIntentPublishesAfterQuiescentGapAndNeverDrops(t *testing.T) {
	c, lease, path := newIntentChannelHarness(t, 1)
	var frames intentChannelFrames
	frames.install(c)
	t0 := time.Unix(300, 0).UTC()
	reportIntent := func(at time.Time, intent string) {
		t.Helper()
		if err := c.ReportIntent(lease, at, intent); err != nil {
			t.Fatalf("ReportIntent(%q): %v", intent, err)
		}
	}

	// The first change lands the moment the call starts: no publication stands.
	reportIntent(t0, "Reading the config file.")
	if len(frames.rows) != 1 || frames.rows[0].latestIntent != "Reading the config file." {
		t.Fatalf("first intent change published %d rows, want one carrying the line", len(frames.rows))
	}
	lines := intentJournalLines(t, path)

	// Inside the five-second window both further changes journal and hold.
	reportIntent(t0.Add(time.Second), "Fixing the parser.")
	reportIntent(t0.Add(2*time.Second), "Running the suite.")
	if len(frames.rows) != 1 {
		t.Fatalf("in-window changes published %d rows, want the one from before", len(frames.rows))
	}
	if got := intentJournalLines(t, path); got != lines+2 {
		t.Fatalf("in-window changes appended %d journal lines, want 2 (never dropped)", got-lines)
	}
	if got := durableIntentState(t, c, lease.delegateID).LatestIntent; got != "Running the suite." {
		t.Fatalf("newest in-window change did not reach the fold: %q", got)
	}

	// The pending line rides the next publication of any kind — an activity
	// report — carrying the newest value, not a dropped one.
	if err := c.ReportActivity(lease, t0.Add(3*time.Second)); err != nil {
		t.Fatalf("ReportActivity: %v", err)
	}
	if len(frames.rows) != 2 {
		t.Fatalf("activity publication after pending intent published %d rows, want 2", len(frames.rows))
	}
	if got := frames.rows[1].latestIntent; got != "Running the suite." {
		t.Fatalf("the riding publication carried %q, want the newest pending line", got)
	}
	if got := frames.rows[1].latestActivityAt; !got.Equal(t0.Add(3 * time.Second)) {
		t.Fatalf("the riding publication was not the activity report: latestActivityAt = %v", got)
	}

	// After a quiescent gap of exactly the floor, the next change publishes
	// immediately again.
	reportIntent(t0.Add(3*time.Second).Add(delegateIntentPublishFloor), "Updating the docs.")
	if len(frames.rows) != 3 {
		t.Fatalf("post-gap intent change published %d rows, want 3", len(frames.rows))
	}
	if got := frames.rows[2].latestIntent; got != "Updating the docs." {
		t.Fatalf("post-gap publication carried %q, want the new line", got)
	}
}

// TestReportIntentLandsAtCallStartBesideTheBatchReport pins the real
// call-start sequence: the lifecycle fires the batch-start activity report
// before the tool batch, and the stated intent arrives at the same instant.
// The floor must read the intent channel's own clock — the spec's outcome is
// that the intent lands the moment the call starts, the multi-minute-call case
// immediacy exists for — so the activity publication beside it cannot arm the
// window the intent would then wait out; during a single long call nothing
// else publishes, so a floor shared with the activity channel would shelve
// the line until the next event.
func TestReportIntentLandsAtCallStartBesideTheBatchReport(t *testing.T) {
	c, lease, _ := newIntentChannelHarness(t, 1)
	var frames intentChannelFrames
	frames.install(c)
	t0 := time.Unix(300, 0).UTC()

	// The batch-start activity report publishes: the run was quiet before it.
	if err := c.ReportActivity(lease, t0); err != nil {
		t.Fatalf("ReportActivity: %v", err)
	}
	// The stated intent at the same instant publishes as its own frame.
	if err := c.ReportIntent(lease, t0, "Reading the config file."); err != nil {
		t.Fatalf("ReportIntent: %v", err)
	}
	if len(frames.rows) != 2 {
		t.Fatalf("call start published %d rows, want the activity frame and the intent frame", len(frames.rows))
	}
	if got := frames.rows[len(frames.rows)-1].latestIntent; got != "Reading the config file." {
		t.Fatalf("the call-start frame carried %q, want the stated line", got)
	}

	// The burst bound still holds on the intent channel's own clock: a change
	// inside the floor journals and rides the next publication of any kind.
	if err := c.ReportIntent(lease, t0.Add(time.Second), "Fixing the parser."); err != nil {
		t.Fatalf("in-window ReportIntent: %v", err)
	}
	if len(frames.rows) != 2 {
		t.Fatalf("in-window change published %d rows, want the two from before", len(frames.rows))
	}
	if err := c.ReportActivity(lease, t0.Add(2*time.Second)); err != nil {
		t.Fatalf("riding ReportActivity: %v", err)
	}
	if len(frames.rows) != 3 {
		t.Fatalf("the ride published %d rows, want 3", len(frames.rows))
	}
	if got := frames.rows[len(frames.rows)-1].latestIntent; got != "Fixing the parser." {
		t.Fatalf("the riding frame carried %q, want the pending line", got)
	}
}

// TestNonResumableExhaustionTerminalFrameMatchesTheRead pins the closure
// path's terminal frame against the read after release: the closure plan
// captures its terminal rows before releaseGenerationLocked clears the live
// line, so an ungated live overlay would resurrect the settled run's intent
// in the terminal frame while the read after release shows it cleared.
func TestNonResumableExhaustionTerminalFrameMatchesTheRead(t *testing.T) {
	c, lease, _ := newIntentChannelHarness(t, 1)
	var frames intentChannelFrames
	frames.install(c)
	if err := c.ReportIntent(lease, time.Unix(300, 0).UTC(), "Reading the config file."); err != nil {
		t.Fatalf("ReportIntent: %v", err)
	}
	resumable := false
	finish := delegateFinish{
		outcome:             delegatestore.OutcomeExhausted,
		reason:              "turn_budget_exhausted",
		exhaustionBudget:    delegatestore.ExhaustionBudgetTurns,
		exhaustionLimit:     3,
		exhaustionResumable: &resumable,
	}
	plans, err := c.FinishGeneration(lease, finish)
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	var terminal *delegateSnapshot
	for i := range plans.updates {
		for j := range plans.updates[i].rows {
			if plans.updates[i].rows[j].id == lease.delegateID {
				terminal = &plans.updates[i].rows[j]
			}
		}
	}
	if terminal == nil {
		t.Fatal("the finish plans carry no terminal row for the delegate")
	}
	if terminal.latestIntent != "" {
		t.Fatalf("the terminal frame carried the settled run's intent %q, want the cleared line", terminal.latestIntent)
	}
	c.mu.Lock()
	read := c.captureDelegateSnapshotLocked(lease.delegateID)
	c.mu.Unlock()
	if read.latestIntent != terminal.latestIntent {
		t.Fatalf("the read showed %q while the terminal frame showed %q", read.latestIntent, terminal.latestIntent)
	}
}

// TestReportIntentRejectedWhileSettling pins the settling-window fence: through
// the documented settling window a report — statement or clear — is rejected
// exactly the way an activity report is, and the row keeps the pre-report
// intent for the settlement to retire.
func TestReportIntentRejectedWhileSettling(t *testing.T) {
	c, lease, path := newIntentChannelHarness(t, 1)
	var frames intentChannelFrames
	frames.install(c)
	at := time.Unix(200, 0).UTC()
	if err := c.ReportIntent(lease, at, "Reading the board's row tests."); err != nil {
		t.Fatalf("ReportIntent before settling: %v", err)
	}

	if _, _, err := c.prepareSettlementForTest(lease, nil); err != nil {
		t.Fatalf("prepareSettlementForTest: %v", err)
	}
	if got := durableIntentState(t, c, lease.delegateID).Phase; got != delegatestore.PhaseSettling {
		t.Fatalf("delegate phase = %s, want settling", got)
	}
	// Baseline after the settling preparation: its own terminal-prepared
	// append is not one of the reports under test.
	lines := intentJournalLines(t, path)

	if err := c.ReportIntent(lease, at.Add(time.Second), "Words that must not land."); err == nil {
		t.Fatal("ReportIntent was accepted while settling")
	} else if !errors.Is(err, errDelegateTargetBusy) {
		t.Fatalf("settling ReportIntent error = %v, want the same busy rejection activity reports take", err)
	}
	if err := c.ReportIntent(lease, at.Add(time.Second), ""); err == nil {
		t.Fatal("the settling clear was accepted")
	}
	if err := c.ReportActivity(lease, at.Add(time.Second)); err == nil {
		t.Fatal("control: activity reports are accepted while settling")
	}

	if got := intentJournalLines(t, path); got != lines {
		t.Fatalf("rejected reports appended %d journal lines, want 0", got-lines)
	}
	if len(frames.rows) != 1 {
		t.Fatalf("rejected reports published %d rows, want the one from before", len(frames.rows))
	}
	if got := durableIntentState(t, c, lease.delegateID).LatestIntent; got != "Reading the board's row tests." {
		t.Fatalf("rejected reports moved the folded line to %q", got)
	}
	if got := liveIntentState(t, c, lease.delegateID).intent; got != "Reading the board's row tests." {
		t.Fatalf("rejected reports moved the live line to %q", got)
	}
}

// TestRestoredWindowFrameCarriesStandingFoldedIntent pins the frame builder's
// join: the frame applies the read's rule — the controller's live value when
// non-empty, else the folded value — so a frame published during the restored
// window (a fresh controller over the journal, live state re-bound with no
// in-process intent) carries the standing journaled line. A live-only frame
// builder fails this test.
func TestRestoredWindowFrameCarriesStandingFoldedIntent(t *testing.T) {
	c, lease, journalPath := newIntentChannelHarness(t, 1)
	at := time.Unix(200, 0).UTC()
	if err := c.ReportIntent(lease, at, "Reading the board's row tests."); err != nil {
		t.Fatalf("ReportIntent before the restart: %v", err)
	}

	// A real restart: a fresh controller folds the same journal, and the
	// restored window re-binds the live state with no in-process intent — the
	// zero value a restored delegateLiveState carries.
	restart := reopenIntentController(t, journalPath)
	restart.mu.Lock()
	binding := readyDelegateBinding(lease, nil)
	binding.evidence = children.NewEvidence[delegateFinish](delegatestore.TriggerInitial)
	restart.live[lease.delegateID] = &delegateLiveState{binding: binding}
	restart.mu.Unlock()
	if got := durableIntentState(t, restart, lease.delegateID).LatestIntent; got != "Reading the board's row tests." {
		t.Fatalf("the restart folded the intent as %q, want the journaled line", got)
	}

	var frames intentChannelFrames
	frames.install(restart)
	// An unrelated publication of any kind — here the first activity report —
	// must carry the standing folded intent.
	if err := restart.ReportActivity(lease, at); err != nil {
		t.Fatalf("ReportActivity in the restored window: %v", err)
	}
	if len(frames.rows) != 1 {
		t.Fatalf("the restored window published %d rows, want 1", len(frames.rows))
	}
	if got := frames.rows[0].latestIntent; got != "Reading the board's row tests." {
		t.Fatalf("the restored-window frame carried %q, want the standing folded line", got)
	}
	// The whole frame chain agrees: the pushed payload field reads the same
	// join as the snapshot row.
	data := delegateUpdatedDataFromStatus(delegateFrameStatusInfo(at, "root-session", frames.rows[0]))
	if data.LatestIntent != "Reading the board's row tests." {
		t.Fatalf("DelegateUpdatedData.LatestIntent = %q, want the standing folded line", data.LatestIntent)
	}
}

// TestRuntimeLostReconcileRetiresTheStatedIntent pins the restore lane's
// retirement: a lost runtime's reconcile settles the interrupted open
// generation with the failed outcome, and the run's settlement clears the
// stated line with it — the fold and the row the reconcile publishes both show
// a retired run with no line left standing.
func TestRuntimeLostReconcileRetiresTheStatedIntent(t *testing.T) {
	c, lease, journalPath := newIntentChannelHarness(t, 1)
	at := time.Unix(200, 0).UTC()
	if err := c.ReportIntent(lease, at, "Reading the board's row tests."); err != nil {
		t.Fatalf("ReportIntent before the restart: %v", err)
	}

	// The restart finds the generation open with its runtime gone: the same
	// journal, a fresh controller, and no live binding to reclaim the run.
	restart := reopenIntentController(t, journalPath)
	restart.mu.Lock()
	restart.reconcileOrder = []delegateLease{lease}
	_, reconcileErr := restart.reconcileRuntimeLostFromEvidenceLocked()
	restart.mu.Unlock()
	if reconcileErr != nil {
		t.Fatalf("runtime-lost reconcile: %v", reconcileErr)
	}

	aggregate := durableIntentState(t, restart, lease.delegateID)
	if aggregate.CurrentRunOpen || aggregate.Phase == delegatestore.PhaseRunning {
		t.Fatalf("the runtime-lost reconcile left the run open: %+v", aggregate)
	}
	if aggregate.LatestIntent != "" {
		t.Fatalf("the runtime-lost retirement left the stated line %q in the fold", aggregate.LatestIntent)
	}
}

// TestReportIntentRejectsStaleLease pins the channel's lease admission: only
// the open generation's running lease may state a line, so a report from any
// other generation is stale-lease-rejected exactly like an activity report,
// leaving the journal, the fold and the live line untouched.
func TestReportIntentRejectsStaleLease(t *testing.T) {
	c, lease, path := newIntentChannelHarness(t, 1)
	var frames intentChannelFrames
	frames.install(c)
	lines := intentJournalLines(t, path)
	stale := lease
	stale.generation++
	at := time.Unix(200, 0).UTC()
	intentErr := c.ReportIntent(stale, at, "From a stale lease.")
	activityErr := c.ReportActivity(stale, at)
	if intentErr == nil || activityErr == nil || intentErr.Error() != activityErr.Error() {
		t.Fatalf("stale-lease ReportIntent error = %v, want the activity channel's %v", intentErr, activityErr)
	}
	if got := intentJournalLines(t, path); got != lines {
		t.Fatalf("stale-lease report appended %d journal lines, want 0", got-lines)
	}
	if len(frames.rows) != 0 {
		t.Fatalf("stale-lease report published %d rows, want none", len(frames.rows))
	}
	if got := liveIntentState(t, c, lease.delegateID).intent; got != "" {
		t.Fatalf("live intent = %q after a stale-lease report", got)
	}
	if got := durableIntentState(t, c, lease.delegateID).LatestIntent; got != "" {
		t.Fatalf("folded intent = %q after a stale-lease report", got)
	}
}

// reopenIntentController rebuilds the controller over the journal the harness
// wrote — a real restart: the same durable events, a fresh process's state.
func reopenIntentController(t *testing.T, journalPath string) *delegateTreeController {
	t.Helper()
	store, err := delegatestore.Open(journalPath)
	if err != nil {
		t.Fatalf("reopen the delegate journal: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	root := filepath.Dir(journalPath)
	restart, err := openDelegateTreeController(delegateTreeControllerConfig{
		store:         store,
		rootSessionID: "root-session",
		stateDir:      root,
		worktreeRoot:  filepath.Join(root, "worktrees"),
		turnLimit:     1,
		driveLimit:    1,
		now:           func() time.Time { return time.Unix(100, 0).UTC() },
	})
	if err != nil {
		t.Fatalf("reopen the controller over the journal: %v", err)
	}
	return restart
}

// TestRunBoundariesRetireTheIntentLine pins the two generation Boundaries: run
// settlement clears the fold, the live line and the settled frame together,
// and a new generation starts with an empty line even if a stale one somehow
// survived the release — the per-generation discipline.
func TestRunBoundariesRetireTheIntentLine(t *testing.T) {
	c, lease, _ := newIntentChannelHarness(t, 2)
	at := time.Unix(200, 0).UTC()
	if err := c.ReportIntent(lease, at, "Reading the board's row tests."); err != nil {
		t.Fatalf("ReportIntent: %v", err)
	}

	plans, err := c.FinishGeneration(lease, delegateFinish{outcome: delegatestore.OutcomeFailed, reason: "boundary test"})
	if err != nil {
		t.Fatalf("FinishGeneration: %v", err)
	}
	var settled *delegateSnapshot
	for i := range plans.updates {
		for _, row := range plans.updates[i].rows {
			if row.id == lease.delegateID {
				settled = &row
			}
		}
	}
	if settled == nil {
		t.Fatal("the finish plans carry no row for the delegate")
	}
	if settled.latestIntent != "" {
		t.Fatalf("the settled frame carries %q, want the retired line", settled.latestIntent)
	}
	if got := durableIntentState(t, c, lease.delegateID).LatestIntent; got != "" {
		t.Fatalf("run settlement left the folded line %q", got)
	}
	if got := liveIntentState(t, c, lease.delegateID).intent; got != "" {
		t.Fatalf("run settlement left the live line %q", got)
	}

	// A resumed run never inherits the previous run's words. The release
	// already cleared the live line; poison it back to the state a missed
	// clear would leave, and prove the run-start re-baseline clears it.
	c.mu.Lock()
	c.live[lease.delegateID].intent = "Words from the run that ended."
	c.mu.Unlock()
	reservation, err := c.ReserveStart(rootDelegateActor("root-session"), lease.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := c.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	if got := liveIntentState(t, c, lease.delegateID).intent; got != "" {
		t.Fatalf("the resumed run inherited the line %q", got)
	}
	if len(started.plan.rows) != 1 || started.plan.rows[0].latestIntent != "" {
		t.Fatalf("the resumed run's first frame carries %q, want an empty line", started.plan.rows[0].latestIntent)
	}
}

// TestReportIntentBoundsTheLine pins the one bound rule at the channel's
// entry: the journal never holds an unbounded line, because Excerpt is the
// contract every projection of the field applies — the same bound the read and
// the projector apply, so push and read produce identical strings.
func TestReportIntentBoundsTheLine(t *testing.T) {
	c, lease, _ := newIntentChannelHarness(t, 1)
	var frames intentChannelFrames
	frames.install(c)
	long := "Reading  the\tvery   long\nboard's row tests"
	for len(long) < 2*appwire.MaxIntentRunes {
		long += " and then some more words"
	}
	want := appwire.Excerpt(long, appwire.MaxIntentRunes)

	if err := c.ReportIntent(lease, time.Unix(200, 0).UTC(), long); err != nil {
		t.Fatalf("ReportIntent: %v", err)
	}
	if got := durableIntentState(t, c, lease.delegateID).LatestIntent; got != want {
		t.Fatalf("the journal holds a different line than Excerpt's rule:\n got %q\nwant %q", got, want)
	}
	if got := liveIntentState(t, c, lease.delegateID).intent; got != want {
		t.Fatalf("the live line = %q, want the bounded one", got)
	}
	if len(frames.rows) != 1 || frames.rows[0].latestIntent != want {
		t.Fatalf("the published frame carries a different line than the bound rule: %q", frames.rows[0].latestIntent)
	}
	if runes := len([]rune(want)); runes > appwire.MaxIntentRunes {
		t.Fatalf("the bounded line is %d runes, want at most %d", runes, appwire.MaxIntentRunes)
	}
}

// ownTimerAdapter answers every delegate turn. A queued job_watch create is
// asked for first; every other request ends the turn, or fails with fail while
// that is set.
type ownTimerAdapter struct {
	mu       sync.Mutex
	watch    string
	fail     error
	gate     chan struct{}
	requests int
}

func (a *ownTimerAdapter) Name() string { return "openai" }

func (a *ownTimerAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	a.requests++
	watch, fail, gate := a.watch, a.fail, a.gate
	a.watch = ""
	a.mu.Unlock()
	response := agenttest.FinalResponse("done")
	if watch != "" {
		response = agenttest.ToolCallResponse(llm.ToolCallData{ID: "call_watch", Name: "job_watch", Arguments: json.RawMessage(watch)})
	} else {
		if gate != nil {
			<-gate
		}
		if fail != nil {
			return llm.Response{}, fail
		}
	}
	response.Provider, response.Model = a.Name(), req.Model
	return response, nil
}

func (a *ownTimerAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

// failTurns makes every turn fail with err; nil lets turns end again.
func (a *ownTimerAdapter) failTurns(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fail = err
}

func (a *ownTimerAdapter) requestCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.requests
}

// holdTurns makes every turn wait before it ends, until the returned func runs.
func (a *ownTimerAdapter) holdTurns(t *testing.T) func() {
	t.Helper()
	gate := make(chan struct{})
	open := sync.OnceFunc(func() {
		a.mu.Lock()
		a.gate = nil
		a.mu.Unlock()
		close(gate)
	})
	a.mu.Lock()
	a.gate = gate
	a.mu.Unlock()
	t.Cleanup(open)
	return open
}

// ownTimerFixture is a served root whose clock only the test moves, with the
// idle release working as in production.
type ownTimerFixture struct {
	root    *Session
	clock   *agenttest.FakeClock
	adapter *ownTimerAdapter
}

func newOwnTimerFixture(t *testing.T) *ownTimerFixture {
	t.Helper()
	workspace := t.TempDir()
	f := &ownTimerFixture{clock: agenttest.NewFakeClock(), adapter: &ownTimerAdapter{}}
	client := llm.NewClient()
	client.Register(f.adapter)
	root, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		clock:            f.clock,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       bwrapCapableProber(workspace),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.root = root
	t.Cleanup(root.Close)
	serveSupervisionRootWakes(t, root)
	return f
}

func (f *ownTimerFixture) limitRetained(limit int) {
	tree := f.root.delegateController
	tree.mu.Lock()
	defer tree.mu.Unlock()
	tree.maxRetainedTerminal = limit
}

// start starts a delegate whose first turn creates watch, if any.
func (f *ownTimerFixture) start(t *testing.T, watch string) delegateResult {
	t.Helper()
	f.adapter.mu.Lock()
	f.adapter.watch = watch
	f.adapter.mu.Unlock()
	result := f.root.createDelegate(t.Context(), delegateArgs{Task: "rest"})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	return result
}

// rest starts a delegate and waits until it is at rest.
func (f *ownTimerFixture) rest(t *testing.T, watch string) delegateResult {
	t.Helper()
	result := f.start(t, watch)
	f.awaitRest(t, result)
	return result
}

// awaitRest waits until the delegate has settled, its idle release is armed and
// no turn counts as in flight: a release refuses until then, and its next try
// is a whole window away on a clock only the test moves.
func (f *ownTimerFixture) awaitRest(t *testing.T, d delegateResult) {
	t.Helper()
	waitForStableSupervisionRun(t, f.root, d.ChildSessionID)
	tree := f.root.delegateController
	testwait.Until(t, "the idle release to be armed", func() bool {
		tree.mu.Lock()
		defer tree.mu.Unlock()
		return tree.idleReleaseTimers[d.DelegateID].timer != nil
	})
	testwait.Until(t, "the last turn to leave the runtime", func() bool {
		runtime := tree.residentDelegateRuntime(d.DelegateID)
		return runtime == nil || runtime.inputsInFlight.Load() == 0
	})
}

// spawnAtRest spawns a script's agent whose first turn creates watch, if any,
// and waits until it is at rest.
func (f *ownTimerFixture) spawnAtRest(t *testing.T, watch string) delegateResult {
	t.Helper()
	f.adapter.mu.Lock()
	f.adapter.watch = watch
	f.adapter.mu.Unlock()
	spawned, err := f.root.codeMode.AgentHost().Spawn(t.Context(), t.Context(), "outer", "cell", codemode.BridgeAgentRunRequest{Prompt: "rest"})
	if err != nil {
		t.Fatal(err)
	}
	child, ok := f.root.delegateController.childSessionIDFor(spawned.ID)
	if !ok {
		t.Fatal("the spawned agent has no session")
	}
	d := delegateResult{DelegateID: spawned.ID, ChildSessionID: child}
	f.awaitRest(t, d)
	return d
}

func (f *ownTimerFixture) resident(d delegateResult) bool {
	return f.root.delegateController.residentDelegateRuntime(d.DelegateID) != nil
}

// passGrace moves the clock past one idle-release window and waits for the
// release that window runs to have decided.
func (f *ownTimerFixture) passGrace() {
	f.clock.Advance(delegateIdleReleaseDelayDefault)
	f.clock.Drain()
}

// passLastFire moves the clock past the only fire of d's timer and waits until
// the delegate it woke is at rest again and the timer no longer holds its
// runtime: the fire drops its hold behind the wake, so the woken turn can end
// first.
func (f *ownTimerFixture) passLastFire(t *testing.T, d delegateResult) {
	t.Helper()
	runtime := f.root.delegateController.residentDelegateRuntime(d.DelegateID)
	settled := f.adapter.requestCount()
	f.passGrace()
	f.passGrace()
	testwait.Until(t, "the timer to wake the delegate", func() bool { return f.adapter.requestCount() > settled })
	f.awaitRest(t, d)
	testwait.Until(t, "the fired timer to stop holding the runtime", func() bool { return !runtime.holdsRuntimeForOwnTimer() })
}

func (f *ownTimerFixture) awaitReleased(t *testing.T, d delegateResult) {
	t.Helper()
	testwait.Until(t, "the resting runtime to be released", func() bool { return !f.resident(d) })
}

// awaitStopped waits until no admitted Stop covers the delegate: a release
// refuses until then.
func (f *ownTimerFixture) awaitStopped(t *testing.T, d delegateResult) {
	t.Helper()
	testwait.Until(t, "the stop to complete", func() bool {
		return !f.root.delegateController.stopPending(d.DelegateID)
	})
}

func (f *ownTimerFixture) stop(t *testing.T, d delegateResult) {
	t.Helper()
	if _, err := jobStopTool(t.Context(), f.root, map[string]any{"job_id": d.DelegateID, "max_wait_ms": 0}, 0); err != nil {
		t.Fatal(err)
	}
}

func TestDelegateOwnTimer_FiresThroughTheIdleRelease(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		watch string
		fires int
	}{
		{name: "after", watch: `{"operation":"create","after_seconds":60}`, fires: 1},
		{name: "repeat", watch: `{"operation":"create","repeat_seconds":60}`, fires: 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			d := f.rest(t, tt.watch)
			settled := f.adapter.requestCount()
			for fire := 1; fire <= tt.fires; fire++ {
				f.passGrace()
				if !f.resident(d) {
					t.Fatalf("the idle release took the runtime before fire %d", fire)
				}
				f.passGrace()
				testwait.Until(t, fmt.Sprintf("fire %d to wake the delegate", fire), func() bool {
					return f.adapter.requestCount() == settled+fire
				})
				f.awaitRest(t, d)
			}
		})
	}
}

func TestDelegateOwnTimer_LastFireFreesTheRuntime(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	d := f.rest(t, `{"operation":"create","after_seconds":60}`)
	f.passLastFire(t, d)

	f.passGrace()

	f.awaitReleased(t, d)
}

// The last fire's notice must be visible to a release before the timer stops
// holding the runtime.
func TestDelegateOwnTimer_HoldsUntilTheLastNoticeIsQueued(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	d := f.rest(t, `{"operation":"create","after_seconds":60}`)
	tree := f.root.delegateController
	jm := tree.residentDelegateRuntime(d.DelegateID).jobManager
	type decision struct {
		claimed   bool
		retryable bool
		err       error
	}
	decided := make(chan decision, 1)
	enqueue := jm.enqueue
	jm.enqueue = func(n delivery.JobNotification) {
		claim, retryable, err := tree.ClaimIdleRuntimeRelease(d.DelegateID)
		if claim != nil {
			_ = tree.AbortRuntimeReclamation(claim)
		}
		decided <- decision{claimed: claim != nil, retryable: retryable, err: err}
		enqueue(n)
	}

	f.clock.Advance(time.Minute)

	if got := <-decided; got.claimed || !got.retryable || got.err != nil {
		t.Fatalf("release decided between the last fire and its notice = %+v, want a retryable refusal", got)
	}
}

func TestDelegateOwnTimer_CapacityTakesAnotherRestingDelegate(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	f.limitRetained(2)
	timed := f.rest(t, `{"operation":"create","repeat_seconds":60}`)
	f.clock.Advance(time.Second)
	plain := f.rest(t, "")

	f.rest(t, "")

	if !f.resident(timed) {
		t.Fatal("capacity reclamation took the runtime that holds an armed timer")
	}
	if f.resident(plain) {
		t.Fatal("capacity reclamation left the other resting runtime")
	}
}

func TestDelegateOwnTimer_FullOfTimersRefusesAStartUntilOneEnds(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		end  func(*testing.T, *ownTimerFixture, delegateResult)
	}{
		{name: "fired", end: func(t *testing.T, f *ownTimerFixture, d delegateResult) {
			f.passLastFire(t, d)
		}},
		{name: "cleared", end: func(t *testing.T, f *ownTimerFixture, d delegateResult) {
			runtime := f.root.delegateController.residentDelegateRuntime(d.DelegateID)
			for _, watch := range runtime.jobManager.watchListToolResult().Watches {
				if _, err := jobWatchToolWithContext(t.Context(), runtime, map[string]any{"operation": "clear", "watch_id": watch.WatchID}, 4096); err != nil {
					t.Fatal(err)
				}
			}
		}},
		{name: "stopped", end: func(t *testing.T, f *ownTimerFixture, d delegateResult) {
			if _, err := jobStopTool(t.Context(), f.root, map[string]any{"job_id": d.DelegateID, "max_wait_ms": 1000}, 0); err != nil {
				t.Fatal(err)
			}
			f.awaitStopped(t, d)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			f.limitRetained(1)
			timed := f.rest(t, `{"operation":"create","after_seconds":60}`)

			if refused := f.root.createDelegate(t.Context(), delegateArgs{Task: "no place"}); refused.Err == nil {
				t.Fatal("a start was admitted while an armed timer held the only place")
			}
			if !f.resident(timed) {
				t.Fatal("the refused start released the runtime with the armed timer")
			}

			tt.end(t, f, timed)
			f.rest(t, "")
			if f.resident(timed) {
				t.Fatal("the admitted start did not take the freed place")
			}
		})
	}
}

func TestDelegateOwnTimer_OtherWatchesDoNotHoldTheRuntime(t *testing.T) {
	t.Parallel()
	t.Run("own event watch", func(t *testing.T) {
		t.Parallel()
		f := newOwnTimerFixture(t)
		d := f.rest(t, `{"operation":"create","source":"self","events":["job.notification"]}`)
		if watches := f.root.delegateController.residentDelegateRuntime(d.DelegateID).jobManager.watchListToolResult().Watches; len(watches) != 1 {
			t.Fatalf("the delegate armed %d watches, want 1", len(watches))
		}
		f.passGrace()
		f.awaitReleased(t, d)
	})
	t.Run("parent watch", func(t *testing.T) {
		t.Parallel()
		f := newOwnTimerFixture(t)
		open := f.adapter.holdTurns(t)
		d := f.start(t, "")
		if _, err := jobWatchToolWithContext(t.Context(), f.root, map[string]any{
			"operation": "create", "source": d.DelegateID, "events": []any{"assistant.tool"},
		}, 4096); err != nil {
			t.Fatal(err)
		}
		open()
		f.awaitRest(t, d)
		f.passGrace()
		f.awaitReleased(t, d)
	})
}

// A resting parent's release would take its child's runtime with it.
func TestDelegateOwnTimer_HoldsTheSubtreeAboveIt(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 8, 2)
	c.maxRetainedTerminal = 3
	at := func(second int64) time.Time { return time.Unix(second, 0).UTC() }
	timed := newQueuePersistTestSession(t, t.TempDir())
	seedDelegateReclaimRuntime(t, c, "dlg_parent", "", at(1), true, false)
	seedDelegateReclaimRuntimeSession(t, c, "dlg_timed", "dlg_parent", at(2), true, false, timed)
	seedDelegateReclaimRuntime(t, c, "dlg_free", "", at(3), true, false)
	if _, err := timed.jobManager.configureWatch(watch.Request{Operation: "create", Source: "self", Target: watch.Caller, RepeatSeconds: 60}); err != nil {
		t.Fatal(err)
	}

	claim, err := c.ClaimRuntimeReclamation(1)
	if err != nil {
		t.Fatal(err)
	}
	if got := reclamationRootIDs(claim); len(got) != 1 || got[0] != "dlg_free" {
		t.Fatalf("claimed subtrees = %v, want only the one without a timer", got)
	}
}

func TestDelegateOwnTimer_StopEndsIt(t *testing.T) {
	t.Parallel()
	const repeat = `{"operation":"create","repeat_seconds":60}`
	arm := func(t *testing.T, jm *jobManager) {
		t.Helper()
		if _, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: watch.Caller, RepeatSeconds: 60}); err != nil {
			t.Error(err)
		}
	}
	startNotificationTurn := func(t *testing.T, f *ownTimerFixture, d delegateResult) *subagent {
		t.Helper()
		sub := f.root.subagents.get(d.ChildSessionID)
		settled := f.adapter.requestCount()
		enqueueCompletedJobNotification(t, sub.sess, "job_before_stop")
		if !f.root.driveSubagentNotificationTurn(sub) {
			t.Fatal("the notification turn did not start")
		}
		testwait.Until(t, "the notification turn to call the model", func() bool { return f.adapter.requestCount() > settled })
		return sub
	}
	requireEnded := func(t *testing.T, f *ownTimerFixture, d delegateResult) {
		t.Helper()
		f.awaitStopped(t, d)
		f.awaitRest(t, d)
		settled := f.adapter.requestCount()
		if runtime := f.root.delegateController.residentDelegateRuntime(d.DelegateID); runtime != nil {
			if watches := runtime.jobManager.watchListToolResult().Watches; len(watches) != 0 {
				t.Fatalf("the stopped delegate still has %d armed watches", len(watches))
			}
		}
		f.clock.Advance(3 * time.Minute)
		f.clock.Drain()
		if got := f.adapter.requestCount(); got != settled {
			t.Fatalf("the stopped delegate took %d more turns", got-settled)
		}
	}
	t.Run("job_stop at rest", func(t *testing.T) {
		t.Parallel()
		f := newOwnTimerFixture(t)
		d := f.rest(t, repeat)
		f.stop(t, d)
		requireEnded(t, f, d)
	})
	t.Run("user stop at rest", func(t *testing.T) {
		t.Parallel()
		f := newOwnTimerFixture(t)
		d := f.rest(t, repeat)
		outcome, err := f.root.StopDelegateRun(d.DelegateID)
		if err != nil || outcome != appwire.DelegateStopNotRunning {
			t.Fatalf("stop of a resting delegate = %q, %v", outcome, err)
		}
		requireEnded(t, f, d)
	})
	// The timer lands after the Stop was admitted, as one from a tool call
	// already in flight does.
	for name, stop := range map[string]func(*testing.T, *ownTimerFixture, delegateResult){
		"job_stop while running": func(t *testing.T, f *ownTimerFixture, d delegateResult) { f.stop(t, d) },
		"user stop while running": func(t *testing.T, f *ownTimerFixture, d delegateResult) {
			if outcome, err := f.root.StopDelegateRun(d.DelegateID); err != nil || outcome != appwire.DelegateStopStopping {
				t.Fatalf("stop of a running delegate = %q, %v", outcome, err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			open := f.adapter.holdTurns(t)
			d := f.start(t, "")
			testwait.Until(t, "the delegate's turn to start", func() bool { return f.adapter.requestCount() == 1 })
			stop(t, f, d)
			arm(t, f.root.subagents.get(d.ChildSessionID).sess.jobManager)
			open()
			requireEnded(t, f, d)
		})
		t.Run(name+" a notification turn", func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			d := f.rest(t, "")
			open := f.adapter.holdTurns(t)
			sub := startNotificationTurn(t, f, d)
			stop(t, f, d)
			arm(t, sub.sess.jobManager)
			open()
			requireEnded(t, f, d)
		})
	}
	for name, stop := range map[string]func(*testing.T, *ownTimerFixture, delegateResult){
		"script stop": func(t *testing.T, f *ownTimerFixture, d delegateResult) {
			if _, err := f.root.codeMode.AgentHost().Stop(t.Context(), d.DelegateID); err != nil {
				t.Error(err)
			}
		},
		"cell teardown": func(t *testing.T, f *ownTimerFixture, _ delegateResult) {
			f.root.codeMode.AgentHost().TeardownCell(t.Context(), "cell")
		},
	} {
		t.Run(name+" at rest", func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			d := f.spawnAtRest(t, repeat)
			stop(t, f, d)
			requireEnded(t, f, d)
			f.awaitReleased(t, d)
		})
		t.Run(name+" while running a notification turn", func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			d := f.spawnAtRest(t, "")
			open := f.adapter.holdTurns(t)
			sub := startNotificationTurn(t, f, d)
			stop(t, f, d)
			arm(t, sub.sess.jobManager)
			open()
			requireEnded(t, f, d)
			f.awaitReleased(t, d)
		})
	}
	// The turn arms its timer and ends while the Stop is still recording the
	// end of an earlier one.
	t.Run("user stop overtaken by the end of a notification turn", func(t *testing.T) {
		t.Parallel()
		f := newOwnTimerFixture(t)
		d := f.rest(t, repeat)
		open := f.adapter.holdTurns(t)
		sub := startNotificationTurn(t, f, d)
		jm := sub.sess.jobManager
		appendEvents := jm.appendEvents
		overtaken := new(atomic.Bool)
		jm.appendEvents = func(batch []jobstore.Event) error {
			if overtaken.CompareAndSwap(false, true) {
				arm(t, jm)
				open()
				testwait.Until(t, "the notification turn to end", func() bool { return !driving(sub) })
			}
			return appendEvents(batch)
		}
		if _, err := f.root.StopDelegateRun(d.DelegateID); err != nil {
			t.Fatal(err)
		}
		if !overtaken.Load() {
			t.Fatal("the stop recorded no end")
		}
		requireEnded(t, f, d)
	})
}

// No automatic turn follows a run that failed for good, so a timer of the
// delegate could never wake it and must not keep its runtime.
func TestDelegateOwnTimer_FatalRunEndsIt(t *testing.T) {
	t.Parallel()
	const repeat = `{"operation":"create","repeat_seconds":60}`
	fatal := llm.ErrorFromHTTPStatus("openai", 403, "refused", nil, nil)
	for _, tt := range []struct {
		name string
		fail func(*testing.T, *ownTimerFixture) delegateResult
	}{
		{name: "run", fail: func(t *testing.T, f *ownTimerFixture) delegateResult {
			f.adapter.failTurns(fatal)
			return f.rest(t, repeat)
		}},
		{name: "notification turn", fail: func(t *testing.T, f *ownTimerFixture) delegateResult {
			d := f.rest(t, repeat)
			f.adapter.failTurns(fatal)
			sub := f.root.subagents.get(d.ChildSessionID)
			enqueueCompletedJobNotification(t, sub.sess, "job_before_failure")
			if !f.root.driveSubagentNotificationTurn(sub) {
				t.Fatal("the notification turn did not start")
			}
			f.awaitRest(t, d)
			return d
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newOwnTimerFixture(t)
			d := tt.fail(t, f)
			runtime := f.root.delegateController.residentDelegateRuntime(d.DelegateID)
			if !f.root.subagents.get(d.ChildSessionID).fatalRunGatedSnapshot() {
				t.Fatal("the failure did not gate the delegate")
			}
			if watches := runtime.jobManager.watchListToolResult().Watches; len(watches) != 0 || runtime.holdsRuntimeForOwnTimer() {
				t.Fatalf("the failed delegate has %d armed watches", len(watches))
			}

			f.passGrace()
			f.awaitReleased(t, d)

			f.adapter.failTurns(nil)
			settled := f.adapter.requestCount()
			if outcome := (delegateRuntime{owner: f.root}).send(t.Context(), d.DelegateID, "go on", 0); outcome.result.Err != nil {
				t.Fatal(outcome.result.Err)
			}
			f.awaitRest(t, d)
			if f.adapter.requestCount() == settled {
				t.Fatal("the message started no turn")
			}
		})
	}
}

func TestDelegateOwnTimer_OutlivesAnExhaustedBudget(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	f.root.cfg.MaxToolRoundsPerInput = 1
	d := f.rest(t, `{"operation":"create","after_seconds":60}`)
	sub := f.root.subagents.get(d.ChildSessionID)
	sub.mu.Lock()
	status := sub.status
	sub.mu.Unlock()
	if status != SubagentExhausted {
		t.Fatalf("run status = %s, want it out of budget", status)
	}
	settled := f.adapter.requestCount()

	f.clock.Advance(time.Minute)

	testwait.Until(t, "the timer to wake the delegate", func() bool { return f.adapter.requestCount() > settled })
}

func TestDelegateOwnTimer_OutlivesTheCellThatAwaitedItsAgent(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	d := f.spawnAtRest(t, `{"operation":"create","after_seconds":60}`)
	if _, err := f.root.codeMode.AgentHost().Wait(t.Context(), d.DelegateID); err != nil {
		t.Fatal(err)
	}
	f.root.codeMode.AgentHost().TeardownCell(t.Context(), "cell")
	settled := f.adapter.requestCount()

	f.clock.Advance(time.Minute)

	testwait.Until(t, "the timer to wake the agent", func() bool { return f.adapter.requestCount() > settled })
}

func TestDelegateOwnTimer_ParentCloseEndsIt(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	f.rest(t, `{"operation":"create","repeat_seconds":60}`)
	settled := f.adapter.requestCount()

	f.root.Close()

	f.clock.Advance(3 * time.Minute)
	f.clock.Drain()
	if got := f.adapter.requestCount(); got != settled {
		t.Fatalf("the closed tree took %d more delegate turns", got-settled)
	}
}

// An armed timer keeps the runtime; it does not make the delegate read as
// running.
func TestDelegateOwnTimer_DoesNotReadAsRunning(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	f.rest(t, `{"operation":"create","repeat_seconds":60}`)
	if f.root.hasWorkingSubagent() {
		t.Fatal("a resting delegate with a timer reads as working")
	}
	summary, err := f.root.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: bucketref.RefFor("", f.root.ID())})
	if err != nil {
		t.Fatal(err)
	}
	if want := (appwire.SessionActivityCounts{Known: true, Total: 1, Completed: 1}); summary.Delegates != want {
		t.Fatalf("delegate counts = %+v, want %+v", summary.Delegates, want)
	}
}

// refuseWatchEnds makes the runtime's journal refuse watch end records while
// the returned switch is on, and counts the notices the runtime queues. Call it
// while the delegate is at rest.
func refuseWatchEnds(runtime *Session) (refusing *atomic.Bool, notices *atomic.Int32) {
	refusing, notices = new(atomic.Bool), new(atomic.Int32)
	refusing.Store(true)
	jm := runtime.jobManager
	appendEvents, enqueue := jm.appendEvents, jm.enqueue
	jm.appendEvents = func(batch []jobstore.Event) error {
		if refusing.Load() && slices.ContainsFunc(batch, func(e jobstore.Event) bool { return e.Kind == jobstore.EventWatchCleared }) {
			return errors.New("disk refuses the record")
		}
		return appendEvents(batch)
	}
	jm.enqueue = func(n delivery.JobNotification) {
		notices.Add(1)
		enqueue(n)
	}
	return refusing, notices
}

func recordedWatchEnds(t *testing.T, runtime *Session) int {
	t.Helper()
	ends, err := runtime.jobManager.store.LoadEventsWhere(func(e *jobstore.Event) bool { return e.Kind == jobstore.EventWatchCleared })
	if err != nil {
		t.Fatal(err)
	}
	return len(ends)
}

func TestDelegateOwnTimer_StopHoldsWhileTheDiskRefuses(t *testing.T) {
	t.Parallel()
	stops := map[string]func(*testing.T, *ownTimerFixture, delegateResult){
		"job_stop": func(t *testing.T, f *ownTimerFixture, d delegateResult) {
			f.stop(t, d)
			f.awaitStopped(t, d)
		},
		"user stop": func(t *testing.T, f *ownTimerFixture, d delegateResult) {
			if _, err := f.root.StopDelegateRun(d.DelegateID); err != nil {
				t.Fatal(err)
			}
		},
	}
	timers := map[string]string{
		"after":  `{"operation":"create","after_seconds":60}`,
		"repeat": `{"operation":"create","repeat_seconds":60}`,
	}
	for stopName, stop := range stops {
		for timerName, timer := range timers {
			t.Run(stopName+"/"+timerName+"/kept runtime", func(t *testing.T) {
				t.Parallel()
				f := newOwnTimerFixture(t)
				// The runtime stays, so its own retry is what records the end.
				updateSessionTestConfig(f.root, func(cfg *testConfig) { cfg.disableDelegateIdleRelease = true })
				d := f.start(t, timer)
				waitForStableSupervisionRun(t, f.root, d.ChildSessionID)
				runtime := f.root.delegateController.residentDelegateRuntime(d.DelegateID)
				refusing, notices := refuseWatchEnds(runtime)
				settled := f.adapter.requestCount()

				stop(t, f, d)

				if runtime.holdsRuntimeForOwnTimer() {
					t.Error("the stopped timer still holds the runtime")
				}
				if blockers := runtime.retirementNonBlockingEvidenceWithNaming(true); len(blockers) != 0 {
					t.Errorf("the owed record keeps the daemon busy: %+v", blockers)
				}
				// The list read establishes the source the summary counts from.
				ref := bucketref.RefFor("", d.ChildSessionID)
				page, err := f.root.ListActivityWatches(t.Context(), appwire.SessionActivityListParams{Ref: ref})
				if err != nil {
					t.Fatal(err)
				}
				if len(page.Watches) != 1 || page.Watches[0].State != appwire.SessionWatchStateEnded {
					t.Errorf("listed watches after the stop = %+v, want the one ended timer", page.Watches)
				}
				summary, err := f.root.ActivitySummary(t.Context(), appwire.SessionActivityReadParams{Ref: ref})
				if err != nil {
					t.Fatal(err)
				}
				if want := (appwire.SessionActivityCounts{Known: true, Total: 1, Completed: 1}); summary.Watches != want {
					t.Errorf("watch counts after the stop = %+v, want %+v", summary.Watches, want)
				}
				for range 5 {
					f.clock.Advance(time.Minute)
					f.clock.Drain()
				}
				if got := recordedWatchEnds(t, runtime); got != 0 {
					t.Fatalf("the refusing disk holds %d end records", got)
				}

				refusing.Store(false)
				f.clock.Advance(backoff.MaxDelay)
				testwait.Until(t, "the end to be recorded", func() bool { return recordedWatchEnds(t, runtime) > 0 })
				for range 3 {
					f.clock.Advance(backoff.MaxDelay)
					f.clock.Drain()
				}
				if got := recordedWatchEnds(t, runtime); got != 1 {
					t.Errorf("the end was recorded %d times, want once", got)
				}
				if got := notices.Load(); got != 0 {
					t.Errorf("the stopped timer queued %d notices", got)
				}
				if got := f.adapter.requestCount(); got != settled {
					t.Errorf("the stopped delegate took %d more turns", got-settled)
				}
			})
			t.Run(stopName+"/"+timerName+"/released runtime", func(t *testing.T) {
				t.Parallel()
				f := newOwnTimerFixture(t)
				d := f.rest(t, timer)
				_, notices := refuseWatchEnds(f.root.delegateController.residentDelegateRuntime(d.DelegateID))

				stop(t, f, d)
				f.passGrace()
				if f.resident(d) {
					t.Fatal("the owed record kept the runtime past the idle release")
				}

				settled := f.adapter.requestCount()
				if outcome := (delegateRuntime{owner: f.root}).send(context.Background(), d.DelegateID, "go on", 0); outcome.result.Err != nil {
					t.Fatal(outcome.result.Err)
				}
				f.awaitRest(t, d)
				runtime := f.root.delegateController.residentDelegateRuntime(d.DelegateID)
				if watches := runtime.jobManager.watchListToolResult().Watches; len(watches) != 0 || runtime.holdsRuntimeForOwnTimer() {
					t.Fatalf("the restored delegate has %d armed watches", len(watches))
				}
				if got := recordedWatchEnds(t, runtime); got != 1 {
					t.Fatalf("the end was recorded %d times, want once", got)
				}
				if got := f.adapter.requestCount() - settled; got != 1 {
					t.Fatalf("the message started %d turns, want one", got)
				}
				if got := notices.Load(); got != 0 {
					t.Fatalf("the stopped timer queued %d notices", got)
				}
			})
		}
	}
}

// A close writes the record that a Stop still owes.
func TestDelegateOwnTimer_CloseRecordsAnOwedEnd(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	d := f.rest(t, `{"operation":"create","repeat_seconds":60}`)
	runtime := f.root.delegateController.residentDelegateRuntime(d.DelegateID)
	journal := filepath.Join(jobsDir(f.root.stateDir, d.ChildSessionID), "jobs.jsonl")
	refusing, _ := refuseWatchEnds(runtime)
	if _, err := f.root.StopDelegateRun(d.DelegateID); err != nil {
		t.Fatal(err)
	}

	refusing.Store(false)
	f.root.Close()

	ends, _, err := jobstore.ReadEventsWhere(journal, func(e *jobstore.Event) bool { return e.Kind == jobstore.EventWatchCleared })
	if err != nil {
		t.Fatal(err)
	}
	if len(ends) != 1 {
		t.Fatalf("the closed journal holds %d end records, want one", len(ends))
	}
}

// The retries of an owed record do not restart the daemon's idle interval.
func TestDelegateOwnTimer_OwedEndLeavesTheIdleIntervalRunning(t *testing.T) {
	t.Parallel()
	f := newOwnTimerFixture(t)
	updateSessionTestConfig(f.root, func(cfg *testConfig) { cfg.disableDelegateIdleRelease = true })
	controller, err := NewRetirementController(24*time.Hour, f.clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.AttachRoot(f.root); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = controller.Run(ctx, func(context.Context, *RetirementClaim) error { return nil }, nil)
	}()
	t.Cleanup(func() { cancel(); <-stopped })
	idleSince := func() (since time.Time) {
		testwait.Until(t, "the process to be idle", func() bool {
			since = controller.Snapshot().EligibleSince
			return !since.IsZero()
		})
		return since
	}

	d := f.start(t, `{"operation":"create","repeat_seconds":600}`)
	waitForStableSupervisionRun(t, f.root, d.ChildSessionID)
	runtime := f.root.delegateController.residentDelegateRuntime(d.DelegateID)
	jm := runtime.jobManager
	refuseWatchEnds(runtime)
	attempts := new(atomic.Int32)
	refuse := jm.appendEvents
	jm.appendEvents = func(batch []jobstore.Event) error {
		attempts.Add(1)
		return refuse(batch)
	}
	if _, err := f.root.StopDelegateRun(d.DelegateID); err != nil {
		t.Fatal(err)
	}
	before, tried := idleSince(), attempts.Load()

	for range 5 {
		f.clock.Advance(backoff.MaxDelay)
		f.clock.Drain()
	}

	if attempts.Load() == tried {
		t.Fatal("no retry ran")
	}
	if got := idleSince(); !got.Equal(before) {
		t.Fatalf("the retries moved the idle interval by %s", got.Sub(before))
	}
}

// sharedWorkspaceBarrier parks every model request until it is released,
// so a delegate launched in the background is observably RUNNING while the test
// launches the next one. Entries are buffered and sent non-blocking: a second
// parked child must not deadlock behind an undrained observation channel.
type sharedWorkspaceBarrier struct {
	entered chan string
	release chan struct{}
	once    sync.Once

	mu     sync.Mutex
	parked map[string]int // calls each session has parked right now
}

func TestCreateDelegateSharedWorkspaceAdvisory_ReadOnlySuppressed(t *testing.T) {
	t.Parallel()
	root, client, _ := newDelegateResourceBootstrapSession(t)
	barrier := newSharedWorkspaceBarrier()
	client.Register(barrier.adapter())
	t.Cleanup(barrier.releaseRuns)

	// 1. First explorer delegate (read-only toolset)
	first := root.createDelegate(context.Background(), delegateArgs{
		Task:      "scout the shared workspace",
		AgentType: "explorer",
	})
	if first.Err != nil || first.DelegateID == "" {
		t.Fatalf("first explorer did not launch: %+v", first)
	}
	if len(first.Warnings) != 0 {
		t.Fatalf("first explorer warned: %q", first.Warnings)
	}
	firstSession := barrier.awaitRun(t)
	if !barrier.isParked(firstSession) {
		t.Fatal("first delegate was not parked")
	}

	// 2. Second explorer delegate (also read-only): warning must be suppressed!
	second := root.createDelegate(context.Background(), delegateArgs{
		Task:      "second scout in shared workspace",
		AgentType: "explorer",
	})
	if second.Err != nil || second.DelegateID == "" {
		t.Fatalf("second explorer did not launch: %+v", second)
	}
	if len(second.Warnings) != 0 {
		t.Fatalf("second read-only explorer should have no collision warning, got: %q", second.Warnings)
	}

	// 3. Third delegate with explicit sandbox: "read-only": warning must also be suppressed!
	third := root.createDelegate(context.Background(), delegateArgs{
		Task:    "read-only sandboxed in shared workspace",
		Sandbox: "read-only",
	})
	if third.Err != nil || third.DelegateID == "" {
		t.Fatalf("third read-only delegate did not launch: %+v", third)
	}
	if len(third.Warnings) != 0 {
		t.Fatalf("third read-only delegate should have no collision warning, got: %q", third.Warnings)
	}
}

func newSharedWorkspaceBarrier() *sharedWorkspaceBarrier {
	return &sharedWorkspaceBarrier{
		entered: make(chan string, 8),
		release: make(chan struct{}),
		parked:  map[string]int{},
	}
}

// adapter answers every session's calls with park.
func (a *sharedWorkspaceBarrier) adapter() *sessionScriptAdapter {
	adapter := newSessionScriptAdapter("openai")
	adapter.otherwise = a.park
	return adapter
}

func (a *sharedWorkspaceBarrier) park(ctx context.Context, request llm.Request) (llm.Response, error) {
	a.mu.Lock()
	a.parked[request.SessionID]++
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.parked[request.SessionID]--
		a.mu.Unlock()
	}()
	select {
	case a.entered <- request.SessionID:
	default:
	}
	select {
	case <-a.release:
	case <-ctx.Done():
		return llm.Response{}, ctx.Err()
	}
	return llm.Response{Message: llm.Assistant("done")}, nil
}

func (a *sharedWorkspaceBarrier) releaseRuns() { a.once.Do(func() { close(a.release) }) }

// isParked reports whether sessionID has a model call parked right now.
func (a *sharedWorkspaceBarrier) isParked(sessionID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.parked[sessionID] > 0
}

// awaitRun waits for a delegate's first model request and returns the
// session that made it.
func (a *sharedWorkspaceBarrier) awaitRun(t *testing.T) string {
	t.Helper()
	var sessionID string
	awaitWithin(t, 30*time.Second, "delegate's first model request", func() {
		sessionID = <-a.entered
	})
	return sessionID
}

// TestSharedWorkspaceDelegateWarning covers the advisory's trigger table: it
// fires only when a NEW non-isolated delegate would join a RUNNING non-isolated
// sibling already working in the same directory.
func TestSharedWorkspaceDelegateWarning(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name               string
		requestedIsolation string
		existingDelegate   bool
		existingIsolation  string
		existingElsewhere  bool
		existingRunning    bool
		existingDriving    bool
		wantWarning        bool
	}{
		{name: "first shared delegate", wantWarning: false},
		{name: "second shared delegate in the same directory", existingDelegate: true, existingRunning: true, wantWarning: true},
		{name: "existing shared delegate is mid drive-down turn", existingDelegate: true, existingDriving: true, wantWarning: true},
		{name: "new delegate takes worktree isolation", requestedIsolation: "worktree", existingDelegate: true, existingRunning: true, wantWarning: false},
		{name: "existing delegate is worktree isolated", existingDelegate: true, existingIsolation: "worktree", existingRunning: true, wantWarning: false},
		{name: "existing shared delegate works elsewhere", existingDelegate: true, existingElsewhere: true, existingRunning: true, wantWarning: false},
		{name: "existing shared delegate is idle", existingDelegate: true, wantWarning: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parentDir := t.TempDir()
			parent := newSession(t, withDir(parentDir))
			if tc.existingDelegate {
				childDir := parentDir
				if tc.existingElsewhere {
					childDir = t.TempDir()
				}
				child := newSession(t, withDir(childDir))
				parent.subagents.track(&subagent{
					id:               child.id,
					sess:             child,
					stableDescriptor: &delegatestore.Descriptor{Isolation: tc.existingIsolation},
					running:          tc.existingRunning,
					driving:          tc.existingDriving,
				})
			}

			warning := parent.sharedWorkspaceDelegateWarning(tc.requestedIsolation)
			if !tc.wantWarning {
				if warning != "" {
					t.Fatalf("sharedWorkspaceDelegateWarning = %q, want no advisory", warning)
				}
				return
			}
			for _, want := range []string{parentDir, `isolation="worktree"`, "shared workspace"} {
				if !strings.Contains(warning, want) {
					t.Fatalf("warning missing %q: %q", want, warning)
				}
			}
		})
	}
}

// TestSharedWorkspaceDelegateWarning_ClosedDelegateIsNotRunning proves the
// advisory reads live children only: a torn-down record retained as terminal
// history must not make a fresh delegate look like a collision.
func TestSharedWorkspaceDelegateWarning_ClosedDelegateIsNotRunning(t *testing.T) {
	t.Parallel()
	parentDir := t.TempDir()
	parent := newSession(t, withDir(parentDir))
	child := newSession(t, withDir(parentDir))
	parent.subagents.track(&subagent{id: child.id, sess: child, running: true, closed: true})

	if warning := parent.sharedWorkspaceDelegateWarning(""); warning != "" {
		t.Fatalf("closed delegate produced advisory %q", warning)
	}
}

// TestCreateDelegateSharedWorkspaceAdvisory drives the real create path: the
// second concurrently running shared delegate still launches and carries exactly
// one advisory, and the first one carries none.
func TestCreateDelegateSharedWorkspaceAdvisory(t *testing.T) {
	t.Parallel()
	root, client, _ := newDelegateResourceBootstrapSession(t)
	barrier := newSharedWorkspaceBarrier()
	client.Register(barrier.adapter())
	t.Cleanup(barrier.releaseRuns)

	first := root.createDelegate(context.Background(), delegateArgs{Task: "hold the shared workspace"})
	if first.Err != nil || first.DelegateID == "" {
		t.Fatalf("first delegate did not launch: %+v", first)
	}
	if len(first.Warnings) != 0 {
		t.Fatalf("first shared delegate warned: %q", first.Warnings)
	}
	firstSession := barrier.awaitRun(t)

	second := root.createDelegate(context.Background(), delegateArgs{Task: "join the shared workspace"})
	if second.Err != nil || second.DelegateID == "" {
		t.Fatalf("advisory blocked delegate launch: %+v", second)
	}
	// Nothing releases the barrier before cleanup, so a first delegate still
	// parked now was parked, and so running, while the second launched.
	if !barrier.isParked(firstSession) {
		t.Fatal("the first delegate's model call was not parked while the second launched")
	}
	if len(second.Warnings) != 1 {
		t.Fatalf("second delegate warnings = %q, want exactly one advisory", second.Warnings)
	}
	for _, want := range []string{root.currentEnv().WorkingDirectory(), `isolation="worktree"`, "shared workspace"} {
		if !strings.Contains(second.Warnings[0], want) {
			t.Fatalf("warning missing %q: %q", want, second.Warnings[0])
		}
	}
	barrier.awaitRun(t)

	// The tool projection must surface the advisory to the model, once.
	raw, err := delegateCreateTool(context.Background(), root, map[string]any{"prompt": "third in the shared workspace"}, 8192)
	if err != nil {
		t.Fatalf("delegate tool: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("unmarshal delegate result: %v (%s)", err, raw)
	}
	warnings, ok := decoded["warnings"].([]any)
	if !ok || len(warnings) != 1 {
		t.Fatalf("delegate result warnings = %#v, want exactly one advisory (%s)", decoded["warnings"], raw)
	}
	if text, ok := warnings[0].(string); !ok || !strings.Contains(text, "shared workspace") {
		t.Fatalf("delegate result warning = %#v, want the shared-workspace advisory", warnings[0])
	}
}

// TestWaitForStableSupervisionRunOutlastsDeferredAttentionDrive pins the
// contract of waitForStableSupervisionRun: it must not return while an armed
// delegate attention still owes a run. Arming attention only notifies, and
// driveDelegateAttention refuses the resulting drive whenever the child
// is not drivable yet (mid-run, mid-finalization, or dispose gated) or the
// controller is still busy with the previous generation. The dispose gate
// stands in for those refusals here because it is the one a test can hold open
// deterministically. Without the wait the helper joins the WARM run's already
// closed channel and the caller reads that generation's reported delivery
// instead of the attention generation's private no-action finish.
func TestWaitForStableSupervisionRunOutlastsDeferredAttentionDrive(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	if !sub.trySetDisposeGate() {
		t.Fatal("could not gate the quiescent stable child")
	}
	armStableSupervisionAttention(t, sub, "attention:deferred", "inspect before the drive is admitted")
	// Release the refused drive only after the helper has had time to observe
	// the idle child, which is the state the stale-channel join returned on.
	go func() {
		time.Sleep(50 * time.Millisecond)
		sub.clearDisposeGate()
		sub.sess.notify()
	}()

	waitForStableSupervisionRun(t, root, fixture.childID)

	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Generation != 2 || finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" {
		t.Fatalf("deferred attention finish = %#v, want the attention generation's private no-action", finished)
	}
}

// TestSupervisionRootDrivesAttentionTheChildDropped pins the harness root's
// wake consumer (#3592; the mechanism is on serveSupervisionRootWakes). The
// child drops an attention drive refused on a send's drive guard, and a send
// that gives the guard back does not re-drive the child (releaseDriveGuard).
// The root's retry is the wake this test exercises.
func TestSupervisionRootDrivesAttentionTheChildDropped(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	if !root.takeSendDriveGuard(sub) {
		t.Fatal("could not take the quiescent stable child's drive guard")
	}
	armStableSupervisionAttention(t, sub, "attention:dropped", "inspect after the dropped drive")
	root.delegateController.retryDelegateAttentionLater()
	releaseDriveGuard(sub)

	waitForStableSupervisionRun(t, root, fixture.childID)

	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Generation != 2 || finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" {
		t.Fatalf("dropped attention finish = %#v, want the attention generation's private no-action", finished)
	}
}

// pauseStableTailBeforeRelease starts the stable delegate's next generation
// and parks that generation's finalize tail just before it announces and
// releases the generation, so attention armed meanwhile is refused as busy.
// It returns the tail's completion channel, closed after the tail re-arms
// the remaining attention, and the func that lets the tail go on.
func pauseStableTailBeforeRelease(t *testing.T, root *Session, sub *subagent, fixture coldDelegateFixture) (<-chan struct{}, func()) {
	t.Helper()
	paused, resume := make(chan struct{}), make(chan struct{})
	var resumeOnce sync.Once
	resumeTail := func() { resumeOnce.Do(func() { close(resume) }) }
	t.Cleanup(resumeTail)
	var tailDone chan struct{}
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.subagentBeforeGenerationAnnounced = func(a *subagent) {
			if tailDone != nil {
				return
			}
			a.mu.Lock()
			tailDone = a.done
			a.mu.Unlock()
			close(paused)
			<-resume
		}
	})
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "second generation", 0)
	if outcome.result.Err != nil || outcome.result.Action != "started" {
		t.Fatalf("second generation send = %#v", outcome.result)
	}
	select {
	case <-paused:
	case <-time.After(30 * time.Second):
		t.Fatal("the second generation's finalize tail never reached its announcement")
	}
	return tailDone, resumeTail
}

// TestDelegateResourceSupervision_AttentionRefusedOnAHeldGuardIsRedriven
// pins #3723. Attention armed while the previous generation is still
// finalizing takes the child's drive guard and is refused busy; the finalize
// tail's re-arm drive then lands while that guard is still held and is
// refused on it. The guard holder must drive the child again once it lets
// go. Nothing wakes this root, so only that re-drive can deliver.
func TestDelegateResourceSupervision_AttentionRefusedOnAHeldGuardIsRedriven(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("second result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	tailDone, resumeTail := pauseStableTailBeforeRelease(t, root, sub, fixture)

	var starts, held atomic.Int32
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionStartCommitted = func(*subagent) { starts.Add(1) }
		cfg.delegateAttentionBeforeGuardRelease = func(*subagent) {
			if held.Add(1) != 1 {
				return
			}
			// Hold the busy drive's guard while the tail releases the
			// generation and its re-arm drive is refused on that guard.
			resumeTail()
			<-tailDone
		}
	})
	armStableSupervisionAttention(t, sub, "attention:held-guard", "inspect after the held guard")

	// The re-drive runs on the holder's exit, so it has started the
	// attention generation by the time the arm's drive returns.
	if got := starts.Load(); got != 1 {
		t.Fatalf("attention generations started after the guard holder let go = %d, want 1", got)
	}
	waitForStableSupervisionRun(t, root, fixture.childID)
	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Generation != 3 || finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" {
		t.Fatalf("re-driven attention finish = %#v, want generation 3's private no-action", finished)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("attention generations started = %d, want exactly 1", got)
	}
}

// TestDelegateResourceSupervision_AttentionRedriveThatLosesStops pins that
// the #3723 re-drive cannot loop: a re-drive that is itself refused busy
// re-drives again only if another drive was refused on its own guard. Here
// nothing is, so it stops after one try, and the finalize tail's re-arm
// delivers the attention once, with no second generation.
func TestDelegateResourceSupervision_AttentionRedriveThatLosesStops(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response { return agenttest.FinalResponse("second result") },
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	_, resumeTail := pauseStableTailBeforeRelease(t, root, sub, fixture)

	var starts, releases atomic.Int32
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionStartCommitted = func(*subagent) { starts.Add(1) }
		cfg.delegateAttentionBeforeGuardRelease = func(held *subagent) {
			n := releases.Add(1)
			if n > 2 {
				// A looping re-drive would recurse until the stack overflows.
				t.Fatalf("attention drive %d let the guard go: the re-drive is looping", n)
			}
			if n != 1 {
				return
			}
			// A second drive refused on the busy drive's guard owes the
			// child one re-drive. The tail is still parked, so that
			// re-drive is refused busy too.
			root.driveDelegateAttention(held)
		}
	})
	armStableSupervisionAttention(t, sub, "attention:losing-redrive", "inspect after the losing re-drive")

	if got := releases.Load(); got != 2 {
		t.Fatalf("attention drives that let the guard go without a run = %d, want the busy drive and its one re-drive", got)
	}
	if got := starts.Load(); got != 0 {
		t.Fatalf("attention generations started before the release = %d, want 0", got)
	}
	resumeTail()
	waitForStableSupervisionRun(t, root, fixture.childID)
	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Generation != 3 || finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" {
		t.Fatalf("re-armed attention finish = %#v, want generation 3's private no-action", finished)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("attention generations started = %d, want exactly 1", got)
	}
}

// TestDelegateResourceSupervision_AttentionRefusedOnANotificationTurnIsRedriven
// pins #3723 for the other drive that holds the guard on an idle child: a
// notification turn. Attention armed while that turn runs is refused on its
// guard, and the turn drives the child again when it ends. Nothing wakes this
// root, so only that re-drive can deliver.
func TestDelegateResourceSupervision_AttentionRefusedOnANotificationTurnIsRedriven(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	inTurn, endTurn := make(chan struct{}), make(chan struct{})
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(llm.Request) llm.Response {
			close(inTurn)
			<-endTurn
			return quietYieldResponse("drive-ack", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
		func(llm.Request) llm.Response {
			return quietYieldResponse("attention-quiet", `{"content":"waiting on work","next":"log_quietly_and_end_turn"}`)
		},
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmDelegateUnservedRoot(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	var starts atomic.Int32
	updateSessionTestConfig(root, func(cfg *testConfig) {
		cfg.delegateAttentionStartCommitted = func(*subagent) { starts.Add(1) }
	})
	enqueueCompletedJobNotification(t, sub.sess, "job:finished")
	if !root.driveSubagentNotificationTurn(sub) {
		t.Fatal("the child's notification turn did not launch")
	}
	select {
	case <-inTurn:
	case <-time.After(30 * time.Second):
		t.Fatal("the child's notification turn never reached the provider")
	}
	armStableSupervisionAttention(t, sub, "attention:notification-turn", "inspect after the notification turn")
	if got := starts.Load(); got != 0 {
		t.Fatalf("attention generations started during the notification turn = %d, want 0", got)
	}
	close(endTurn)

	// The re-drive starts the generation as the turn ends; without it nothing
	// does.
	testwait.Until(t, "the attention refused on the notification turn's guard to start", func() bool {
		return starts.Load() == 1
	})
	waitForStableSupervisionRun(t, root, fixture.childID)
	finished := latestDelegateControllerRunFinished(t, root.delegateController, fixture.delegateID)
	if finished.Generation != 2 || finished.Disposition != delegatestore.DispositionCompletedNoAction || finished.DeliveryID != "" {
		t.Fatalf("re-driven attention finish = %#v, want generation 2's private no-action", finished)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("attention generations started = %d, want exactly 1", got)
	}
}

// warmStableSupervisionDelegate starts the warm run and acknowledges its result.
// It does NOT wait for that run to quiesce: the run's finalizer outlives the
// acknowledged result, because `running` goes false at the top of the finalize
// block and `finalizing` clears only at the end, and a send landing in that
// window is refused as target busy by design. A caller that needs a drivable
// child must wait for quiescence first; the callers that arm attention
// deliberately do not, so that the drive they exercise is the deferred one.
// A deferred drive can end on the root's retry, so the root serves its wakes
// as a served root does (serveSupervisionRootWakes).
func warmStableSupervisionDelegate(t *testing.T, root *Session, fixture coldDelegateFixture) *subagent {
	t.Helper()
	serveSupervisionRootWakes(t, root)
	return warmDelegateUnservedRoot(t, root, fixture)
}

// warmDelegateUnservedRoot is warmStableSupervisionDelegate without the
// root's wake consumer, for a test that must show the child delivers its own
// attention: nothing on the root drives it. Like warmStableSupervisionDelegate,
// a caller that reserves or sends straight after it must wait for quiescence
// first.
func warmDelegateUnservedRoot(t *testing.T, root *Session, fixture coldDelegateFixture) *subagent {
	t.Helper()
	sendAndAcknowledge(t, root, fixture.delegateID, "warm retained runtime")
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("warm stable delegate retained no child session %q", fixture.childID)
	}
	return sub
}

// sendAndAcknowledge sends message to the delegate as its parent and
// acknowledges the result, as the parent's delegate_send does.
func sendAndAcknowledge(t *testing.T, root *Session, delegateID, message string) {
	t.Helper()
	outcome := (delegateRuntime{owner: root}).send(context.Background(), delegateID, message, 60_000)
	if outcome.result.Err != nil || outcome.commit == nil {
		t.Fatalf("send %q = %#v", message, outcome)
	}
	plans, err := outcome.commit.Complete(true)
	if err != nil {
		t.Fatalf("acknowledge %q: %v", message, err)
	}
	if err := root.executeDelegateMutationPlans(plans); err != nil {
		t.Fatalf("execute %q acknowledgement: %v", message, err)
	}
}

func armStableSupervisionAttention(t *testing.T, sub *subagent, attentionID, content string) {
	t.Helper()
	if appended, err := sub.sess.appendDelegateNotificationDurably(attentionID, content); err != nil || !appended {
		t.Fatalf("append stable attention = appended:%t err:%v", appended, err)
	}
	if err := sub.sess.armDelegateAttention(attentionID); err != nil {
		t.Fatalf("arm stable attention: %v", err)
	}
}

type delegateCompletionSnapshot struct {
	requirement  children.Requirement
	outcome      children.Outcome
	terminalSeen bool
	fallback     *delegateFinish
}

func captureStableCompletionSnapshot(ch chan<- delegateCompletionSnapshot) func(*subagent) {
	return func(sub *subagent) {
		controller := sub.sess.delegateController
		controller.mu.Lock()
		live := controller.live[sub.sess.owningDelegateID]
		var lease delegateLease
		if live != nil && live.binding != nil {
			lease = live.binding.Lease()
		}
		controller.mu.Unlock()
		if lease == (delegateLease{}) {
			return
		}
		snapshot, err := controller.completionSnapshot(lease)
		if err != nil {
			return
		}
		select {
		case ch <- snapshot:
		default:
		}
	}
}

func stableSupervisionStopHook(output string) *hooks.Runner {
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookSubagentStop, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: "printf '%s' " + shellquote.Literal(output),
		Timeout: 5,
	})
	return runner
}

func assertSingleRecoveryNudge(t *testing.T, adapter *fakeAdapter) {
	t.Helper()
	requests := adapter.Requests()
	if len(requests) == 0 {
		t.Fatal("provider received no requests")
	}
	last := requests[len(requests)-1]
	// The reminder text depends on whether the delegate already sent a
	// non-terminal update; either way exactly one reminder must land.
	got := countMessageText(last.Messages, wrapHookContext(communicateNudge("communicate"))) +
		countMessageText(last.Messages, wrapHookContext(communicateUpdateNudge("communicate")))
	if got != 1 {
		t.Fatalf("recovery nudge count in final request = %d, want exactly one: %#v", got, last.Messages)
	}
}

func supervisionRequestCount(adapter *fakeAdapter) int {
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	return len(adapter.requests)
}

func containsDelegateSalvageWarning(warnings []string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, "partial draft salvaged") && strings.Contains(warning, "delegate_send") {
			return true
		}
	}
	return false
}

func packetWarnings(packet *delegatestore.TerminalPacket) []string {
	if packet == nil {
		return nil
	}
	return packet.Warnings
}

func newStableQuietSupervisionHarness(t *testing.T) (*Session, *delegateTreeController, delegateLease, *agenttest.FakeClock) {
	t.Helper()
	clock := agenttest.NewFakeClockAt(time.Date(2026, 8, 14, 9, 0, 0, 0, time.UTC))
	root := newDelegateAttentionTestSession(t)
	root.clock = clock
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	controller.rootRuntime = root
	root.delegateController = controller
	seedDelegateControllerRunning(t, controller, "dlg_target", "")
	child := &Session{clock: clock, delegateController: controller}
	controller.live["dlg_target"].bindFixtureRuntime(child)
	controller.live["dlg_target"].activityAt = clock.Now()
	return root, controller, delegateLease{delegateID: "dlg_target", generation: 1}, clock
}

func pendingQuietAttention(t *testing.T, root *Session) []string {
	t.Helper()
	fold, err := attentionfold.Read(transcriptPath(root.stateDir, root.id), root.id)
	if err != nil {
		t.Fatalf("read quiet attention: %v", err)
	}
	return append([]string(nil), fold.Order...)
}

// The child's initial-prompt session namer runs detached and can outlive the
// run, taking the session lock to name and save the session. Quiescence
// waits for it, so a test reading the child's meta, name or lock-guarded
// state right after the wait doesn't race it (#4009).
func TestStableSupervisionQuiescenceWaitsForTheChildNamer(t *testing.T) {
	t.Parallel()
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	released, releaseNamer := context.WithCancel(context.Background())
	fixture.client.Register(&agenttest.ScriptedAdapter{Provider: testSessionNamerProvider, Responder: func(request llm.Request) llm.Response {
		<-released.Done()
		return llm.Response{Provider: testSessionNamerProvider, Model: request.Model, Message: llm.Assistant(`{"name":"Slow Name"}`)}
	}})
	root := restoreSupervisionRoot(t, fixture, nil)
	// Registered after the root's Close cleanup so it runs first: a failure
	// before the namer is released must not leave it blocked for Close to
	// wait out.
	t.Cleanup(releaseNamer)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	// With every earlier stage quiet, the blocked namer alone must still hold
	// the child; only then is it released.
	const namerPending = "1 session namer runs pending"
	testwait.Until(t, "the blocked namer to be the only refusal left", func() bool {
		return stableSupervisionRefusal(sub) == namerPending
	})
	releaseNamer()
	waitForStableSupervisionRun(t, root, fixture.childID)
	sub.sess.mu.Lock()
	title := sub.sess.naming.Status()
	sub.sess.mu.Unlock()
	if title.Pending != 0 || title.Name != "Slow Name" {
		t.Fatalf("quiescence returned with %d child namer runs pending and name %q, want none pending and the slow namer's name", title.Pending, title.Name)
	}
}

// TestDelegateResourceSupervision_WatchFilteredFoldDoesNotDuplicateHistory pins
// that filtering the fold's input must not move the publication merge boundary.
//
// Withholding a pending watch row from the fold's input shortens the slice the
// summarizer sees. That shortened length is NOT the publication merge boundary:
// publishFoldedHistory carries concurrent turns by appending
// s.history[snapLen:] onto the folded result, so shrinking snapLen to the
// filtered length makes every turn between the two look like a turn that
// arrived during the fold, and the fold re-appends history it already folded.
// The gate would then duplicate ordinary conversation in exchange for
// withholding one notice.
//
// The shape that shows it: a deferred row in the MIDDLE of history, with turns
// after it, so the removal is not simply a truncation of the tail.
//
// Honest note on the red proof: with preManageLen shortened to the filtered
// length this test DOES fail, but it fails earlier, at the request's own
// budget admission -- the re-appended turns inflate the estimate before the
// duplicate-turn assertion is reached. The assertion below is the precise
// statement of the defect; the red proof is the prepare error above it.
func TestDelegateResourceSupervision_WatchFilteredFoldDoesNotDuplicateHistory(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	// Small on purpose: the duplication this pins must be caught by the
	// duplicate-turn assertion below, not by the request later exceeding the
	// token budget, which would be a different failure wearing this test's name.
	seedSessionHistory(t, sub.sess, 4)

	deferred := delivery.JobNotification{
		Kind:   delivery.JobNotificationKindWatch,
		JobID:  "job:fold-duplicate",
		Status: delivery.JobNotificationEventWatch,
		Reason: "watch send failed",
	}
	attentionID := deferredWatchAttentionID(deferred)
	notice := sub.sess.formatJobNotificationReminder([]deliverableJobNotification{{Notification: deferred}})
	if _, err := sub.sess.appendDelegateNotificationDurably(attentionID, notice); err != nil {
		t.Fatalf("append the deferred watch notice: %v", err)
	}
	// Ordinary turns AFTER the deferred row, so the filter's removal is interior.
	sub.sess.mu.Lock()
	for i := range 2 {
		turn := schema.NewTurn(schema.TurnSteering, llm.User(fmt.Sprintf("after the deferred watch %d", i)))
		sub.sess.history = append(sub.sess.history, turn)
	}
	before := len(sub.sess.history)
	sub.sess.mu.Unlock()

	forcePressureAbove(t, sub.sess, sub.sess.contextMgr.CheckpointThreshold)
	sub.sess.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "note", nil }
	if _, err := sub.sess.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings)); err != nil {
		t.Fatalf("unleased model request on the stable child = %v, want it to carry its ordinary work", err)
	}
	sub.sess.mu.Lock()
	defer sub.sess.mu.Unlock()
	// A fold summarizes, so the history may SHRINK. It must never GROW by
	// re-appending turns that were in the snapshot it folded.
	if len(sub.sess.history) > before {
		t.Fatalf("history after the filtered fold = %d turns, want <= %d: the fold re-appended turns it already folded", len(sub.sess.history), before)
	}
	// The sharpest statement of the same fact: the deferred row is what was
	// withheld, and the turns after it are still each present exactly once.
	after := make(map[string]int, len(sub.sess.history))
	for _, turn := range sub.sess.history {
		if turn.StableTurnID != "" {
			after[turn.StableTurnID]++
		}
	}
	for id, count := range after {
		if count > 1 {
			t.Fatalf("durable fold published turn %q %d times, want it exactly once", id, count)
		}
	}
}

// TestDelegateResourceSupervision_UnleasedWatchFilterReadsTheFoldUnderTheAttentionLock
// pins the lock the unleased watch filter's fold read must hold.
//
// The fold reader resumes from a cursor the session keeps resident
// (attentionfold.Cursor), and every writer that moves that cursor — a
// watch delivery, a resolution, a parent wake read — holds attentionMu. A read
// taken outside that lock is an unsynchronized pair with all of them.
//
// The rule is stated deterministically through the fold-read seam: a read that
// finds attentionMu takeable is a read running without it. The seam wraps every
// read this path makes, so no ordering trick is needed to prove the hold. The
// projection carries one pending watch row, because a projection with no watch
// row is answered by the prescan and reads no fold at all.
func TestDelegateResourceSupervision_UnleasedWatchFilterReadsTheFoldUnderTheAttentionLock(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	const watchRowID = "watch:lock-proof-row:1"
	if appended, err := sub.sess.appendDelegateNotificationDurably(watchRowID, "row "+watchRowID); err != nil || !appended {
		t.Fatalf("append attention row %q = appended:%t err:%v", watchRowID, appended, err)
	}

	var reads, unlocked atomic.Int64
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.delegateAttentionReadFold = func(path, sessionID string) (attentionfold.Fold, error) {
			reads.Add(1)
			if sub.sess.attentionMu.TryLock() {
				sub.sess.attentionMu.Unlock()
				unlocked.Add(1)
			}
			return attentionfold.Read(path, sessionID)
		}
	})
	defer updateSessionTestConfig(sub.sess, func(cfg *testConfig) { cfg.delegateAttentionReadFold = nil })
	kept, droppedAt := sub.sess.dropUnleasedWatchAttentionTurns(context.Background(), []schema.Turn{
		{Kind: schema.TurnSteering, AttentionID: watchRowID, Message: llm.User("row " + watchRowID)},
		{Kind: schema.TurnUserInput, Message: llm.User("ordinary resident turn")},
	})
	if reads.Load() == 0 {
		t.Fatal("the pending-watch filter never reached the fold: this proof needs the read it guards")
	}
	if unlocked.Load() != 0 {
		t.Fatalf("%d fold read(s) ran with attentionMu takeable, want every read under the lock", unlocked.Load())
	}
	if !slices.Equal(droppedAt, []int{0}) || len(kept) != 1 {
		t.Fatalf("filtered projection = kept %d turn(s), dropped %v, want the pending watch row withheld and the ordinary turn kept", len(kept), droppedAt)
	}
}

// TestDelegateResourceSupervision_UnleasedProjectionWithholdsBothWatchRowProducers
// pins that the unleased projection recognizes a watch row by EITHER identity
// its producers write: the send rail's watch: row and the deferral's
// watchdefer: row. A filter that knows only one of them is blind to a live
// notice arriving through the other.
//
// Identity, not position or content, is the test: the rows are constructed with
// the two identities and an ordinary turn, and the settled delegate row beside
// them is the control a coarse "drop every attention turn" filter fails.
func TestDelegateResourceSupervision_UnleasedProjectionWithholdsBothWatchRowProducers(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
		t.Fatal("the child is not the unleased stable-turn case this test needs")
	}

	const (
		sendRowID    = "watch:send-rail-row:1"
		deferRowID   = "watchdefer:deferred-row:1"
		settledRowID = "delegate:settled-row"
		ordinaryText = "ordinary resident turn"
	)
	for _, id := range []string{sendRowID, deferRowID, settledRowID} {
		if appended, err := sub.sess.appendDelegateNotificationDurably(id, "row "+id); err != nil || !appended {
			t.Fatalf("append attention row %q = appended:%t err:%v", id, appended, err)
		}
	}
	if err := sub.sess.resolveAttentionDurably([]string{settledRowID}, attentionfold.Consumed); err != nil {
		t.Fatalf("resolve the settled control row: %v", err)
	}
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	pending := fold.PendingIDs()
	if !slices.Contains(pending, sendRowID) || !slices.Contains(pending, deferRowID) {
		t.Fatalf("pending attention rows = %v, want both watch producers' rows pending", pending)
	}
	if slices.Contains(pending, settledRowID) {
		t.Fatalf("pending attention rows = %v, want the control row settled", pending)
	}

	kept, droppedAt := sub.sess.dropUnleasedWatchAttentionTurns(context.Background(), []schema.Turn{
		{Kind: schema.TurnSteering, AttentionID: sendRowID, Message: llm.User("row " + sendRowID)},
		{Kind: schema.TurnSteering, AttentionID: deferRowID, Message: llm.User("row " + deferRowID)},
		{Kind: schema.TurnSteering, AttentionID: settledRowID, Message: llm.User("row " + settledRowID)},
		{Kind: schema.TurnUserInput, Message: llm.User(ordinaryText)},
	})
	if !slices.Equal(droppedAt, []int{0, 1}) {
		t.Fatalf("dropped positions = %v, want both watch rows and nothing else", droppedAt)
	}
	if len(kept) != 2 || kept[0].AttentionID != settledRowID || kept[1].Message.Text() != ordinaryText {
		t.Fatalf("kept turns = %#v, want the settled row and the ordinary turn", kept)
	}
}

// A child delegate settles attention in delegatestore, not in its transcript: a
// watch frame presented and resolved by a leased generation leaves no
// TurnAttentionResolution behind. The unleased projection must keep that settled
// frame while still withholding a frame whose journal row is pending.
func TestUnleasedWatchFilterKeepsJournalResolvedFrame(t *testing.T) {
	t.Parallel()
	sess, _ := newCompactableSession(t)
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, controller, "dlg_watch", "")
	sess.delegateController = controller
	sess.owningDelegateID = "dlg_watch"
	const (
		resolvedID   = "watch:journal-resolved:1"
		unresolvedID = "watch:journal-pending:1"
	)
	for _, row := range []struct{ id, text string }{
		{resolvedID, "resolved watch frame"},
		{unresolvedID, "pending watch frame"},
	} {
		if _, err := sess.appendDelegateNotificationDurably(row.id, row.text); err != nil {
			t.Fatalf("append watch row %q: %v", row.id, err)
		}
	}
	if err := controller.forgetDelegateAttention("dlg_watch", resolvedID); err != nil {
		t.Fatalf("resolve the settled watch row: %v", err)
	}
	fold, err := attentionfold.Read(transcriptPath(sess.stateDir, sess.id), sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	if _, legacy := fold.Resolutions[resolvedID]; legacy {
		t.Fatal("test setup: the settled watch row has a transcript resolution marker")
	}
	kept, droppedAt := sess.dropUnleasedWatchAttentionTurns(context.Background(), []schema.Turn{
		{Kind: schema.TurnSteering, AttentionID: resolvedID, Message: llm.User("resolved watch frame")},
		{Kind: schema.TurnSteering, AttentionID: unresolvedID, Message: llm.User("pending watch frame")},
	})
	if !slices.Equal(droppedAt, []int{1}) {
		t.Fatalf("dropped positions = %v, want only the journal-pending watch row", droppedAt)
	}
	if len(kept) != 1 || kept[0].AttentionID != resolvedID {
		t.Fatalf("kept turns = %#v, want the journal-resolved watch frame kept", kept)
	}
}

// TestDelegateResourceSupervision_SkillRebuildWithholdsAPendingWatchRow pins the
// skill-rebuild path: a pending watch row that lands after a request's snapshot
// must not ride into the rebuilt request through the appended tail or through
// the planning copy of the resident history.
//
// The rebuild is provoked the way the delivery path provokes it: a pending skill
// obligation whose recorded identity cannot be resolved appends a typed
// notification turn, and the same dispatch rebuilds so the notification reaches
// the model. The control row appended beside the watch row proves the rebuild
// really carried the appended tail; if the rebuild never ran, the control is
// absent too and this test fails on its own vacuity check rather than passing.
func TestDelegateResourceSupervision_SkillRebuildWithholdsAPendingWatchRow(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	// An obligation with no recorded identity cannot be re-prepared, so the
	// delivery path records a typed notification and sets appendedNotifications.
	sub.sess.mu.Lock()
	sub.sess.skills.Lifecycle().Obligations = append(sub.sess.skills.Lifecycle().Obligations, schema.SkillDeliveryObligation{
		InvocationID: "inv-rebuild-withhold",
		Route:        "model_tool",
	})
	sub.sess.skills.Lifecycle().Revision++
	sub.sess.mu.Unlock()

	// Both rows land after this request's snapshot and are appended as-is by the
	// rebuild. The delegate row is the control: it is pending durable attention
	// too, and only a watch row may be withheld.
	const (
		controlMarker = "control row carried by the rebuild"
		watchMarker   = "watch row the rebuild must not carry"
	)
	var landOnce sync.Once
	updateSessionTestConfig(sub.sess, func(cfg *testConfig) {
		cfg.afterModelHistorySnapshot = func() {
			landOnce.Do(func() {
				if _, err := sub.sess.appendDelegateNotificationDurably("delegate:rebuild-control", controlMarker); err != nil {
					t.Errorf("append the rebuild control row: %v", err)
				}
				if _, err := sub.sess.appendDelegateNotificationDurably("watch:rebuild-row:1", watchMarker); err != nil {
					t.Errorf("append the watch row: %v", err)
				}
			})
		}
	})

	prepared, err := sub.sess.prepareModelRequestWithError(context.Background(), 0, new(events.RoundTimings))
	history := prepared.history
	if err != nil {
		t.Fatalf("unleased model request on the stable child = %v", err)
	}
	carried := make(map[string]bool, len(history))
	for _, msg := range history {
		text := msg.Text()
		carried[controlMarker] = carried[controlMarker] || strings.Contains(text, controlMarker)
		carried[watchMarker] = carried[watchMarker] || strings.Contains(text, watchMarker)
	}
	if !carried[controlMarker] {
		t.Fatal("the rebuilt request does not carry the appended control row: the rebuild never ran, so this proof is vacuous")
	}
	if carried[watchMarker] {
		t.Fatal("the rebuilt request carries the pending watch row: the appended tail bypassed the unleased projection")
	}
	// And the row is still owed: withholding is not resolution.
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	if !slices.Contains(fold.PendingIDs(), "watch:rebuild-row:1") {
		t.Fatalf("pending attention rows = %v, want the withheld watch row still pending", fold.PendingIDs())
	}
}

// TestDelegateResourceSupervision_AfterActionSeesTheUnleasedProjection pins that
// a tool round's AfterAction snapshot obeys the same withholding rule as the
// request that follows it: a still-pending watch row must not reach the context
// strategy either.
//
// The settled row is the control: it is attention the child already presented,
// so it is conversation and stays in the snapshot.
func TestDelegateResourceSupervision_AfterActionSeesTheUnleasedProjection(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
		t.Fatal("the child is not the unleased stable-turn case this test needs")
	}

	const (
		watchID       = "watch:after-action-row:1"
		settledID     = "delegate:after-action-settled"
		watchMarker   = "watch row handed to the strategy"
		settledMarker = "settled row handed to the strategy"
	)
	for id, marker := range map[string]string{watchID: watchMarker, settledID: settledMarker} {
		if appended, err := sub.sess.appendDelegateNotificationDurably(id, marker); err != nil || !appended {
			t.Fatalf("append attention row %q = appended:%t err:%v", id, appended, err)
		}
	}
	if err := sub.sess.resolveAttentionDurably([]string{settledID}, attentionfold.Consumed); err != nil {
		t.Fatalf("resolve the settled control row: %v", err)
	}

	probe := &afterActionCapture{spyStrategy: &spyStrategy{}}
	probe.onAfterAction = func(history []schema.Turn) {
		var sawWatch, sawSettled bool
		for _, turn := range history {
			switch {
			case strings.Contains(turn.Message.Text(), watchMarker):
				sawWatch = true
			case strings.Contains(turn.Message.Text(), settledMarker):
				sawSettled = true
			}
		}
		if sawWatch {
			t.Error("the strategy's AfterAction history holds a pending watch row: the snapshot bypassed the unleased projection")
		}
		if !sawSettled {
			t.Error("the strategy's AfterAction history lost the settled control row: the filter dropped conversation, not withheld work")
		}
	}
	sub.sess.strategy = probe
	if err := sub.sess.notifyStrategyAfterAction(context.Background()); err != nil {
		t.Fatalf("notifyStrategyAfterAction: %v", err)
	}
	if probe.AfterActionCount() != 1 {
		t.Fatalf("strategy AfterAction calls = %d, want 1: the snapshot assertion never ran", probe.AfterActionCount())
	}
}

// TestDelegateResourceSupervision_FilteredFoldKeepsTheInFlightBoundary pins the
// in-flight boundary across a round > 0 fold whose input dropped a pending watch
// row.
//
// The boundary indexes the projection this round expands, and that projection is
// the filtered one: the withheld row is not in the fold's input, so the fold's
// own shrink cannot account for it. Both halves of the correction are exercised,
// one per ordering:
//
//   - The watch row sits before the boundary, so the boundary must step down for
//     the withheld row and then take the fold's shrink.
//   - The watch row sits at or after the boundary, so only the length the shrink
//     is measured from can move it.
//
// Ground truth is the marked in-flight turn's actual post-fold position, not a
// re-derived index: the marked turn is the first in-flight turn and the fold
// preserves it, so a boundary that miscounts leaves it pointing at a different
// turn.
func TestDelegateResourceSupervision_FilteredFoldKeepsTheInFlightBoundary(t *testing.T) {
	for _, tc := range []struct {
		name string
		// watchBeforeBoundary places the withheld row inside the in-flight
		// region; otherwise the boundary opens before the row arrives.
		watchBeforeBoundary bool
	}{
		{name: "watch row before the boundary", watchBeforeBoundary: true},
		{name: "watch row after the boundary", watchBeforeBoundary: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newColdDelegateFixture(t, "")
			fixture.adapter.setSteps([]func(llm.Request) llm.Response{
				func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
			})
			root := restoreSupervisionRoot(t, fixture, nil)
			// The injected watch row queues delegate attention; leave the root
			// unserved so its retry cannot drive a concurrent generation over
			// this setup.
			sub := warmDelegateUnservedRoot(t, root, fixture)
			waitForStableSupervisionRun(t, root, fixture.childID)
			if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
				t.Fatal("the child is not the unleased stable-turn case this test needs")
			}
			// No elicited note on this fold: it would inject an extra turn whose
			// own correction is a different test's subject.
			sub.sess.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "", nil }

			seedNumberedSessionHistory(t, sub.sess, 12) // more than PreserveRecentTurns: forces a real fold
			const watchID = "watch:boundary-row:1"
			const markedText = "in-flight turn keep me"
			if !tc.watchBeforeBoundary {
				sub.sess.mu.Lock()
				sub.sess.turnBoundaries.InFlight = len(sub.sess.history)
				sub.sess.mu.Unlock()
			}
			if _, err := sub.sess.appendDelegateNotificationDurably(watchID, "withheld watch row"); err != nil {
				t.Fatalf("append the pending watch row: %v", err)
			}
			if tc.watchBeforeBoundary {
				sub.sess.mu.Lock()
				sub.sess.turnBoundaries.InFlight = len(sub.sess.history)
				sub.sess.mu.Unlock()
			}
			// The marked turn is the first in-flight turn; two more keep it far
			// enough from the tail that the fold preserves it.
			sub.sess.mu.Lock()
			sub.sess.history = append(sub.sess.history,
				schema.NewTurn(schema.TurnUserInput, llm.User(markedText)),
				schema.NewTurn(schema.TurnUserInput, llm.User("turn after the marked one 0")),
				schema.NewTurn(schema.TurnUserInput, llm.User("turn after the marked one 1")),
			)
			preHistory := append([]schema.Turn{}, sub.sess.history...)
			sub.sess.mu.Unlock()
			if indexOfTurnText(preHistory, markedText) < 0 {
				t.Fatalf("test setup invalid: %q is not in the %d-turn history", markedText, len(preHistory))
			}

			// The compaction manager's exact measurement is keyed to the turn count
			// it was recorded at, and the projection this fold receives is one turn
			// shorter than the resident history (the withheld row). Recording it at
			// the resident length would make the manager fall back to a character
			// estimate and never reach the fold, so it is recorded at the length the
			// fold will actually see.
			cw := sub.sess.contextMgr.EstimateUsage(nil, 0).Window
			if cw <= 0 {
				t.Fatalf("context window size is %d; cannot force pressure", cw)
			}
			sub.sess.contextMgr.RecordInputTokens(int(0.93*float64(cw))+1, len(preHistory)-1, "")

			if _, err := sub.sess.prepareModelRequestWithError(context.Background(), 1, new(events.RoundTimings)); err != nil {
				t.Fatalf("round 1 model request on the stable child = %v", err)
			}

			postHistory := currentHistory(t, sub.sess)
			if len(postHistory) >= len(preHistory) {
				t.Fatalf("test setup didn't force an actual fold: history len %d -> %d", len(preHistory), len(postHistory))
			}
			want := indexOfTurnText(postHistory, markedText)
			if want < 0 {
				t.Fatalf("the in-flight turn did not survive the fold: test setup invalid (post-fold history of %d turns)", len(postHistory))
			}
			sub.sess.mu.Lock()
			got := sub.sess.turnBoundaries.InFlight
			sub.sess.mu.Unlock()
			if got != want {
				t.Fatalf("replay.Boundaries.InFlight = %d after a %d-turn fold (history %d -> %d), want %d: the boundary does not account for the withheld watch row",
					got, len(preHistory)-len(postHistory), len(preHistory), len(postHistory), want)
			}
		})
	}
}

// TestDelegateResourceSupervision_FailedWatchDeferralStaysOwedForTheLeasedRun
// pins the retry half of the deferral split (LIFE-01, #2340). A watch notice
// whose durable append FAILS is not durable, so the unleased turn must not
// carry it: the writer would put it into this reminder and settle it before
// admission could see the failure, and the notice would be gone. It goes back
// on the queue instead, owed and untouched, while the ordinary completion in
// the same batch rides the turn.
func TestDelegateResourceSupervision_FailedWatchDeferralStaysOwedForTheLeasedRun(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	// Only the durable ATTENTION append fails: every fold read the append
	// verifies against is refused, which is the append refusing. The ordinary
	// reminder write that carries the completion does not read this fold, so
	// the turn still runs and the mixed batch keeps its ordinary half.
	injected := errors.New("injected attention append failure")
	setFoldFault := func(fault func(string, string) (attentionfold.Fold, error)) {
		sub.sess.mu.Lock()
		sub.sess.cfg.testOnly.delegateAttentionReadFold = fault
		sub.sess.mu.Unlock()
	}
	setFoldFault(func(string, string) (attentionfold.Fold, error) { return attentionfold.Fold{}, injected })
	t.Cleanup(func() { setFoldFault(nil) })

	seedOwnedDurablePending(t, sub.sess.jobManager, "job_failed_deferral", jobstore.JobShell)
	sub.sess.enqueueJobNotification(delivery.JobNotification{
		JobID:   "job_failed_deferral",
		JobType: "shell",
		Status:  "completed",
	})
	sub.sess.enqueueJobNotification(watchSendDiagnosticNotification("watch:failed-deferral", "job:failed-deferral", "watch send failed: delivery_id=failed"))
	if queuedWatchNotices(t, sub.sess) != 1 || queuedOrdinaryNotices(t, sub.sess) != 1 {
		t.Fatal("the mixed batch did not land as one watch notice plus one ordinary completion")
	}

	markProcessing(sub.sess)
	if !sub.sess.acceptNotificationInput(context.Background(), "unleased-failed-deferral") {
		t.Fatal("the mixed batch was refused whole: the ordinary completion can never be delivered on any retry")
	}

	// The notice could not be made durable, so it stays OWED on the queue: a
	// writer that settled it here would have lost it.
	if queuedWatchNotices(t, sub.sess) != 1 {
		t.Fatal("a watch notice whose durable append failed left the queue: an unleased turn settled a notice nothing made durable")
	}
	// The ordinary completion beside it was carried by the turn: it waits for
	// the request that will present its reminder.
	carried := sub.sess.jobNotificationsAwaitingRequest()
	var carriedCompletion bool
	for _, d := range carried {
		if d.Notification.JobID == "job_failed_deferral" {
			carriedCompletion = true
		}
	}
	if !carriedCompletion {
		t.Fatalf("notifications awaiting the request = %#v, want the ordinary completion", carried)
	}

	// While the append is still refused, a second split keeps the notice owed
	// rather than dropping it.
	applyUnleasedWatchSplit(t, sub.sess)
	if queuedWatchNotices(t, sub.sess) != 1 {
		t.Fatal("a failed deferral consumed the notice: nothing would ever present it")
	}

	// With the append working again the split makes the notice durable attention
	// and the queue lets go of it.
	setFoldFault(nil)
	if kept := applyUnleasedWatchSplit(t, sub.sess); len(kept) != 0 {
		t.Fatalf("notices carried by the recovered split = %v, want the watch notice deferred and nothing else", carriedNotificationJobIDs(kept))
	}
	if got := queuedWatchNotices(t, sub.sess); got != 0 {
		t.Fatalf("watch notices still queued = %d, want 0 after the append succeeded", got)
	}
	fold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	if !slices.ContainsFunc(fold.Order, func(id string) bool {
		return strings.HasPrefix(id, deferredWatchAttentionPrefix)
	}) {
		t.Fatalf("child attention rows = %v, want the recovered watch notice under %q", fold.Order, deferredWatchAttentionPrefix)
	}
}

// TestDelegateResourceSupervision_ForcedFoldWithholdsAPendingWatchRow pins the
// pending-watch projection filter on the FORCED fold path, which every
// compact_context, model-recovery and /compact fold shares.
//
// A forced fold is a summarizer call on an unleased turn, so it obeys the same
// rule as a request: a pending watch row must not ride into the summary,
// because the summary is what later requests expand. Without the filter the row
// is folded into the summary and the leased generation that was owed it never
// presents it.
//
// The observable is the fold's own layer event: the checkpoint layer reports
// the history it was handed. The row sits mid-history with ordinary turns on
// both sides, so its omission shortens the input the fold sees by exactly one
// turn.
//
// Two invariants ride beside it. Publication must still merge from the
// UNFILTERED snapshot length: the turns after the withheld row are already in
// the snapshot the fold took, so a boundary lowered to the filtered length
// would re-append them as concurrent arrivals and duplicate ordinary history.
// And the row itself must survive the fold: it is pending durable attention, so
// the leased generation it waits for is still owed it.
func TestDelegateResourceSupervision_ForcedFoldWithholdsAPendingWatchRow(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)
	if !sub.sess.stableChildTurnNeedsLease(context.Background()) {
		t.Fatal("the child is not the unleased stable-turn case this test needs")
	}

	// The row is a real deferral: the split below writes it under the identity
	// the filter reads back, so this test cannot pass on a row the production
	// deferral path would never have produced.
	deferred := watchSendDiagnosticNotification("watch:forced-fold-withhold", "job:forced-fold-withhold", "watch send failed: delivery_id=forced-fold")
	// Hold the wake the deferral arms. Its leased generation presents the row,
	// so running it here would settle the very row this fold must withhold.
	sub.sess.mu.Lock()
	previousNotify := sub.sess.notifyFunc
	sub.sess.mu.Unlock()
	sub.sess.SetNotifyFunc(func() {})
	t.Cleanup(func() { sub.sess.SetNotifyFunc(previousNotify) })
	sub.sess.enqueueJobNotification(deferred)
	attentionID := deferredWatchAttentionID(deferred)
	if kept := applyUnleasedWatchSplit(t, sub.sess); len(kept) != 0 {
		t.Fatalf("notices carried by the split = %v, want the watch notice deferred and nothing else", carriedNotificationJobIDs(kept))
	}
	deferredFold, err := attentionfold.Read(transcriptPath(sub.sess.stateDir, sub.sess.id), sub.sess.id)
	if err != nil {
		t.Fatalf("read the child's attention fold: %v", err)
	}
	if !slices.Contains(deferredFold.PendingIDs(), attentionID) {
		t.Fatalf("pending attention rows = %v, want %q", deferredFold.PendingIDs(), attentionID)
	}

	// Ordinary turns on both sides make the withhold an interior removal, not a
	// truncation of the tail.
	const (
		lead = 10
		tail = 10
	)
	sub.sess.mu.Lock()
	var seeded []schema.Turn
	for i := range lead {
		seeded = append(seeded, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("lead %d", i))))
	}
	for i := range tail {
		seeded = append(seeded, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("tail %d", i))))
	}
	sub.sess.history = append(append([]schema.Turn{}, seeded[:lead]...), sub.sess.history...)
	sub.sess.history = append(sub.sess.history, seeded[lead:]...)
	before := len(sub.sess.history)
	rowAt := -1
	for i, turn := range sub.sess.history {
		if turn.AttentionID == attentionID {
			rowAt = i
		}
	}
	sub.sess.mu.Unlock()
	if rowAt <= 0 || rowAt >= before-1 {
		t.Fatalf("the pending watch row sits at %d of %d turns, want it interior to ordinary history", rowAt, before)
	}

	// The layer events are the fold's own report of what it was handed.
	var (
		layersMu sync.Mutex
		layers   []events.ContextCompactionData
	)
	// checkpointSeen closes the first time the reader consumes a checkpoint
	// layer event. The fold emits it synchronously, before foldWithForceCompact
	// returns, but only the reader has seen it: stopping the reader first would
	// drop the very event this proof reads.
	stopReading := make(chan struct{})
	readerDone := make(chan struct{})
	checkpointSeen := make(chan struct{})
	var stopOnce sync.Once
	t.Cleanup(func() { stopOnce.Do(func() { close(stopReading) }) })
	go func() {
		defer close(readerDone)
		var sawCheckpoint sync.Once
		for {
			select {
			case ev := <-sub.sess.Events():
				if data, ok := ev.Data.(events.ContextCompactionData); ok {
					layersMu.Lock()
					layers = append(layers, data)
					layersMu.Unlock()
					if data.Layer == "checkpoint" {
						sawCheckpoint.Do(func() { close(checkpointSeen) })
					}
				}
			case <-stopReading:
				return
			}
		}
	}()

	if ok, refusal := sub.sess.foldWithForceCompact(context.Background(), "", nil, triggerAuto, false); !ok {
		t.Fatalf("forced fold = %v %v, want it published", ok, refusal)
	}
	testwait.Until(t, "the forced fold's checkpoint layer event to reach its reader", func() bool {
		select {
		case <-checkpointSeen:
			return true
		default:
			return false
		}
	})
	stopOnce.Do(func() { close(stopReading) })
	<-readerDone
	layersMu.Lock()
	published := append([]events.ContextCompactionData(nil), layers...)
	layersMu.Unlock()
	foldedIn := -1
	for _, layer := range published {
		if layer.Layer == "checkpoint" {
			foldedIn = layer.TurnsBefore
			break
		}
	}
	// The withheld row is the only turn the fold may not see, so the fold's
	// input is the snapshot minus exactly that row. Equality with the unfiltered
	// snapshot is the red state: the row rode into the summary.
	if foldedIn < 0 {
		t.Fatal("the fold published no checkpoint layer event, so this proof never saw its input")
	}
	if foldedIn >= before {
		t.Fatalf("the fold was handed %d turns of a %d-turn snapshot, want the pending watch row withheld", foldedIn, before)
	}
	if want := before - 1; foldedIn != want {
		t.Fatalf("the fold was handed %d turns, want %d: only the pending watch row may be withheld", foldedIn, want)
	}

	sub.sess.mu.Lock()
	defer sub.sess.mu.Unlock()
	// Publication merged from the UNFILTERED snapshot length: no turn of the
	// snapshot came back a second time.
	seen := make(map[string]int, len(sub.sess.history))
	for _, turn := range sub.sess.history {
		if turn.StableTurnID != "" {
			seen[turn.StableTurnID]++
		}
	}
	for id, count := range seen {
		if count > 1 {
			t.Fatalf("the forced fold published turn %q %d times, want it exactly once: the merge boundary must stay the unfiltered snapshot length", id, count)
		}
	}
	if len(sub.sess.history) > before {
		t.Fatalf("history after the fold = %d turns, want <= %d: the fold re-appended turns it already folded", len(sub.sess.history), before)
	}
	// The row is still owed: pending durable attention survives the fold, so the
	// leased generation it waits for still presents it.
	rowKept := slices.ContainsFunc(sub.sess.history, func(turn schema.Turn) bool {
		return turn.AttentionID == attentionID
	})
	if !rowKept {
		t.Fatalf("the pending watch row is gone from history after the fold, want it preserved for its leased generation")
	}
}

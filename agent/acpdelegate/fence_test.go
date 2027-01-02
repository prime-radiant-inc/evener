package acpdelegate

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/internal/testwait"
)

// runGate is a channel one test can close to let a driver call through.
type runGate struct {
	once sync.Once
	ch   chan struct{}
}

func newRunGate() *runGate { return &runGate{ch: make(chan struct{})} }

func (g *runGate) open() { g.once.Do(func() { close(g.ch) }) }

// gatedStopDriver parks every run and close until the test releases it.
type gatedStopDriver struct {
	driverStub
	mu      sync.Mutex
	runs    map[string]*runGate
	closes  map[string]*runGate
	endings map[string]Ending
	// closeFailures counts the close attempts that must answer an error.
	closeFailures map[string]int
	// resident names the children whose vendor session the driver holds.
	resident map[string]bool
	// stale names children whose transport ended with the handle retained.
	stale map[string]bool
	// sends counts the follow-up generations the driver was asked to run.
	sends   map[string]int
	seen    []string
	order   []string
	spawned chan string
	closing chan string
	// cancelHolds keeps a cancelled run open until the test releases it.
	cancelHolds bool
}

func newGatedStopDriver() *gatedStopDriver {
	return &gatedStopDriver{
		runs:          make(map[string]*runGate),
		closes:        make(map[string]*runGate),
		endings:       make(map[string]Ending),
		closeFailures: make(map[string]int),
		resident:      make(map[string]bool),
		stale:         make(map[string]bool),
		sends:         make(map[string]int),
		spawned:       make(chan string, 8),
		closing:       make(chan string, 8),
	}
}

func (d *gatedStopDriver) gate(gates map[string]*runGate, childID string) *runGate {
	d.mu.Lock()
	defer d.mu.Unlock()
	gate, ok := gates[childID]
	if !ok {
		gate = newRunGate()
		gates[childID] = gate
	}
	return gate
}

func (d *gatedStopDriver) Spawn(ctx context.Context, child Child) (Ending, error) {
	gate := d.gate(d.runs, child.ChildID)
	d.mu.Lock()
	d.seen = append(d.seen, child.ChildID)
	d.resident[child.ChildID] = true
	d.mu.Unlock()
	d.spawned <- child.ChildID
	select {
	case <-gate.ch:
		d.mu.Lock()
		ending, configured := d.endings[child.ChildID]
		d.mu.Unlock()
		if configured {
			return ending, nil
		}
		return Ending{Status: OutcomeFailed, Reason: "unavailable"}, nil
	case <-ctx.Done():
		return Ending{Status: OutcomeFailed, Reason: "unavailable"}, ctx.Err()
	}
}

func (d *gatedStopDriver) Send(ctx context.Context, child Child) (Ending, error) {
	d.mu.Lock()
	d.sends[child.ChildID]++
	d.mu.Unlock()
	return d.Spawn(ctx, child)
}

func (d *gatedStopDriver) Cancel(_ context.Context, childID string) error {
	if !d.cancelHolds {
		d.releaseRun(childID)
	}
	return nil
}

func (d *gatedStopDriver) Close(ctx context.Context, childID string) error {
	gate := d.gate(d.closes, childID)
	d.mu.Lock()
	fail := d.closeFailures[childID] > 0
	if fail {
		d.closeFailures[childID]--
	}
	resident := d.resident[childID]
	if !resident && !fail {
		d.mu.Unlock()
		// The driver holds nothing, so the close is a confirmed no-op.
		return nil
	}
	d.order = append(d.order, childID)
	d.mu.Unlock()
	d.closing <- childID
	if fail {
		return errors.New("probe close failed")
	}
	select {
	case <-gate.ch:
		d.mu.Lock()
		delete(d.resident, childID)
		d.mu.Unlock()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// release lets one close proceed.
func (d *gatedStopDriver) release(childID string) { d.gate(d.closes, childID).open() }

// releaseRun lets one child's open run end.
func (d *gatedStopDriver) releaseRun(childID string) { d.gate(d.runs, childID).open() }

// blockNextRun installs a fresh gate for the child's next run.
func (d *gatedStopDriver) blockNextRun(childID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.runs[childID] = newRunGate()
}

// failClose makes the next n close attempts for childID answer an error.
func (d *gatedStopDriver) failClose(childID string, n int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closeFailures[childID] = n
}

// markExited makes the driver report the child's session has exited.
func (d *gatedStopDriver) markExited(childID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.resident, childID)
}

// markStale reports an ended transport with the handle still retained.
func (d *gatedStopDriver) markStale(childID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stale[childID] = true
}

// setEnding makes a child's parked run answer with the configured ending.
func (d *gatedStopDriver) setEnding(childID string, ending Ending) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.endings[childID] = ending
}

// ChildLive reports whether the driver still holds the child's vendor session.
func (d *gatedStopDriver) ChildLive(childID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.resident[childID] && !d.stale[childID]
}

// releaseAll opens every run and close gate for cleanup.
func (d *gatedStopDriver) releaseAll() {
	d.mu.Lock()
	ids := append([]string(nil), d.seen...)
	d.mu.Unlock()
	for _, childID := range ids {
		d.gate(d.runs, childID).open()
		d.release(childID)
	}
}

// waitEnteredContext closes entered when a caller first evaluates Done, which
// StopChild's bounded wait does on entry to its select.
type waitEnteredContext struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (c *waitEnteredContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.entered) })
	return c.Context.Done()
}

func (d *gatedStopDriver) closesFor(childID string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	count := 0
	for _, closed := range d.order {
		if closed == childID {
			count++
		}
	}
	return count
}

func (d *gatedStopDriver) sendsFor(childID string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sends[childID]
}

func (d *gatedStopDriver) closeOrder() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.order...)
}

func newStopTestController(t *testing.T, driver ChildDriver) *Controller {
	t.Helper()
	c, err := New(controllerOptions(t, driver))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := c.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	})
	return c
}

// newFenceTest builds a controller over gatedStopDriver and releases its parked
// driver calls when the test ends.
func newFenceTest(t *testing.T) (*Controller, *gatedStopDriver) {
	t.Helper()
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	return c, d
}

// startFencedChild admits one child whose run stays open until the test ends it.
func startFencedChild(t *testing.T, requestID string) (*Controller, *gatedStopDriver, Receipt) {
	t.Helper()
	c, d := newFenceTest(t)
	return c, d, startGated(t, c, d, requestID)
}

// startGated admits one child whose run stays open until the test ends it.
func startGated(t *testing.T, c *Controller, d *gatedStopDriver, requestID string) Receipt {
	t.Helper()
	receipt, err := c.Start(testContext(t), StartRequest{
		Harness:      "probe-harness",
		Name:         requestID,
		Brief:        "hold the run open",
		RequestID:    requestID,
		ParentTurnID: "t_probe",
	})
	if err != nil {
		t.Fatalf("Start(%q): %v", requestID, err)
	}
	nextSignal(t, d.spawned, receipt.ChildID, "spawn")
	waitChildPhase(t, c, receipt.ChildID, delegatestore.PhaseRunning)
	return receipt
}

// waitChildPhase waits for one child's folded phase to reach want.
func waitChildPhase(t *testing.T, c *Controller, childID string, want delegatestore.Phase) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.mu.Lock()
		phase := delegatestore.Phase("")
		if aggregate := c.state[childID]; aggregate != nil {
			phase = aggregate.Phase
		}
		c.mu.Unlock()
		if phase == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("child %s phase = %q, want %q", childID, phase, want)
		}
		time.Sleep(time.Millisecond)
	}
}

// runOpen reports whether a child's current generation is still unsettled.
func runOpen(c *Controller, childID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	child := c.children[childID]
	if child == nil {
		return false
	}
	rec := child.runs[child.generation]
	return rec != nil && !rec.settled
}

// pendingStopState reports a child's pending stop sequence, resumability and
// live bit under the controller lock.
func pendingStopState(c *Controller, childID string) (uint64, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	aggregate := c.state[childID]
	if aggregate == nil {
		return 0, false, c.live[childID]
	}
	return aggregate.PendingStopSeq, aggregate.Resumable, c.live[childID]
}

// readRunReport reads one run's report under the shared test deadline.
func readRunReport(t *testing.T, c *Controller, run string) RunReport {
	t.Helper()
	report, ok := c.Read(testContext(t), run)
	if !ok {
		t.Fatalf("Read(%q) found no run", run)
	}
	return report
}

// loadJournal returns the controller's current journal events.
func loadJournal(t *testing.T, c *Controller) []delegatestore.Event {
	t.Helper()
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("load the journal: %v", err)
	}
	return events
}

// assertEventCount requires exactly want journaled events of one kind for one
// child.
func assertEventCount(t *testing.T, c *Controller, childID string, kind delegatestore.EventKind, want int) {
	t.Helper()
	if got := len(delegateEventsOfKind(loadJournal(t, c), childID, kind)); got != want {
		t.Fatalf("%s events for %s = %d, want %d", kind, childID, got, want)
	}
}

// soleEvent returns the one journaled event of a kind for a child.
func soleEvent(t *testing.T, c *Controller, childID string, kind delegatestore.EventKind) delegatestore.Event {
	t.Helper()
	matched := delegateEventsOfKind(loadJournal(t, c), childID, kind)
	if len(matched) != 1 {
		t.Fatalf("%s events for %s = %d, want exactly 1", kind, childID, len(matched))
	}
	return matched[0]
}

// assertClosedStop requires the closed answer for a permanent stop.
func assertClosedStop(t *testing.T, stop ChildStop) {
	t.Helper()
	if stop.Status != string(delegatestore.PhaseClosed) || stop.Outcome != StopOutcomeClosed {
		t.Fatalf("stop = %+v, want the closed answer", stop)
	}
}

// assertStoppedReport requires the stopped/stopped_by_parent settlement.
func assertStoppedReport(t *testing.T, c *Controller, run string) RunReport {
	t.Helper()
	report := readRunReport(t, c, run)
	if report.Outcome != string(delegatestore.OutcomeStopped) || report.Reason != delegatestore.ReasonStoppedByParent {
		t.Fatalf("stopped run = %+v, want stopped/stopped_by_parent", report)
	}
	return report
}

// assertFenceCleared requires no pending stop, resumability or liveness left.
func assertFenceCleared(t *testing.T, c *Controller, childID string) {
	t.Helper()
	if seq, resumable, live := pendingStopState(c, childID); seq != 0 || resumable || live {
		t.Fatalf("child %s state = seq %d resumable %v live %v, want it cleared", childID, seq, resumable, live)
	}
}

// settleChild releases one child's run and waits for its idle phase.
func settleChild(t *testing.T, c *Controller, d *gatedStopDriver, childID string) {
	t.Helper()
	d.releaseRun(childID)
	waitChildPhase(t, c, childID, delegatestore.PhaseIdle)
}

// failTeardown makes the next close fail and requires StopChild to report it.
func failTeardown(t *testing.T, c *Controller, d *gatedStopDriver, childID string) {
	t.Helper()
	d.failClose(childID, 1)
	if stop, err := c.StopChild(context.Background(), childID, 10*time.Second); err == nil {
		t.Fatalf("StopChild(%s) reported %+v despite the failed teardown", childID, stop)
	}
}

func closeFailureRecorded(c *Controller, childID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeFailed[childID]
}

// startSecondGeneration parks a follow-up generation for an idle child.
func startSecondGeneration(t *testing.T, c *Controller, d *gatedStopDriver, child Receipt, requestID string) Receipt {
	t.Helper()
	d.blockNextRun(child.ChildID)
	followUp, err := c.Send(context.Background(), SendRequest{
		ChildID: child.ChildID, AfterRun: child.Run, Brief: "generation two", RequestID: requestID,
	})
	if err != nil {
		t.Fatalf("Send(%s): %v", child.ChildID, err)
	}
	nextSignal(t, d.spawned, child.ChildID, "spawn")
	return followUp
}

// assertStopJournal requires one completed stop fence and wantFinished runs.
func assertStopJournal(t *testing.T, c *Controller, childID string, requestSeq uint64, wantFinished int) {
	t.Helper()
	assertEventCount(t, c, childID, delegatestore.EventDelegateSubtreeStopRequested, 1)
	assertEventCount(t, c, childID, delegatestore.EventDelegateRunFinished, wantFinished)
	completed := soleEvent(t, c, childID, delegatestore.EventDelegateSubtreeStopCompleted)
	if got := completed.SubtreeStopCompleted.RequestSeq; got != requestSeq {
		t.Fatalf("completed subtree stop request_seq = %d, want the pending %d", got, requestSeq)
	}
}

// nextSignal returns the child whose driver call of the named kind entered next.
func nextSignal(t *testing.T, signals <-chan string, want, kind string) {
	t.Helper()
	select {
	case childID := <-signals:
		if childID != want {
			t.Fatalf("%s entered for %q, want %q", kind, childID, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("no %s entered for %q", kind, want)
	}
}

func nextClose(t *testing.T, d *gatedStopDriver, want string) {
	t.Helper()
	nextSignal(t, d.closing, want, "close")
}

// TestStopChildSerializesDifferentTargetsInRequestOrder: stops run in request order.
func TestStopChildSerializesDifferentTargetsInRequestOrder(t *testing.T) {
	t.Parallel()
	c, d := newFenceTest(t)
	first := startGated(t, c, d, "req-fence-first")
	second := startGated(t, c, d, "req-fence-second")

	for _, child := range []Receipt{first, second} {
		stop, err := c.StopChild(context.Background(), child.ChildID, 0)
		if err != nil {
			t.Fatalf("StopChild(%s): %v", child.ChildID, err)
		}
		if stop.Status != string(delegatestore.PhaseStopping) || stop.Outcome != StopOutcomeRequested {
			t.Fatalf("StopChild(%s) = %+v, want the in-memory stopping fence", child.ChildID, stop)
		}
	}

	nextClose(t, d, first.ChildID)
	c.mu.Lock()
	firstSeq, secondSeq := c.state[first.ChildID].PendingStopSeq, c.state[second.ChildID].PendingStopSeq
	c.mu.Unlock()
	if firstSeq == 0 || secondSeq != 0 {
		t.Fatalf("pending subtree stops = %d/%d, want only %s's request committed while its close is in flight", firstSeq, secondSeq, first.ChildID)
	}
	if !runOpen(c, second.ChildID) {
		t.Fatalf("child %s settled while %s's close still held the queue", second.ChildID, first.ChildID)
	}
	d.release(first.ChildID)
	nextClose(t, d, second.ChildID)
	d.release(second.ChildID)

	waitChildPhase(t, c, first.ChildID, delegatestore.PhaseClosed)
	waitChildPhase(t, c, second.ChildID, delegatestore.PhaseClosed)
	if order := d.closeOrder(); len(order) != 2 || order[0] != first.ChildID || order[1] != second.ChildID {
		t.Fatalf("close order = %v, want [%s %s]", order, first.ChildID, second.ChildID)
	}
}

func TestRetirementWaitsForDelegateStop(t *testing.T) {
	t.Parallel()
	c, d, child := startFencedChild(t, "req-retire")
	if !c.RetirementBlocked() {
		t.Fatal("retirement admitted during a run")
	}
	if _, err := c.StopChild(t.Context(), child.ChildID, 0); err != nil {
		t.Fatal(err)
	}
	nextClose(t, d, child.ChildID)
	if !c.RetirementBlocked() {
		t.Fatal("retirement admitted before teardown completed")
	}
	d.release(child.ChildID)
	if _, err := c.StopChild(t.Context(), child.ChildID, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if c.RetirementBlocked() {
		t.Fatal("closed child blocks retirement")
	}
}

// TestStopChildHoldsConcurrencySlotUntilSettled: a stopping run holds its slot.
func TestStopChildHoldsConcurrencySlotUntilSettled(t *testing.T) {
	t.Parallel()
	d := newGatedStopDriver()
	d.cancelHolds = true
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	first := startGated(t, c, d, "req-slot-first")
	startGated(t, c, d, "req-slot-second")

	if _, err := c.StopChild(context.Background(), first.ChildID, 0); err != nil {
		t.Fatalf("StopChild(%s): %v", first.ChildID, err)
	}
	waitChildPhase(t, c, first.ChildID, delegatestore.PhaseStopping)

	_, err := c.Start(testContext(t), StartRequest{
		Harness:      "probe-harness",
		Name:         "req-slot-third",
		Brief:        "must wait for the stopping run",
		RequestID:    "req-slot-third",
		ParentTurnID: "t_probe",
	})
	if !isRefusal(err, RefusalConcurrencyLimit) {
		t.Fatalf("start while a stopped run is still executing = %v, want the typed %q refusal", err, RefusalConcurrencyLimit)
	}

	d.releaseRun(first.ChildID)
	nextClose(t, d, first.ChildID)
	d.release(first.ChildID)
	waitChildPhase(t, c, first.ChildID, delegatestore.PhaseClosed)

	startGated(t, c, d, "req-slot-replacement")
}

// TestStopChildFencesSendsToAQueuedTarget: a queued stop target refuses sends.
func TestStopChildFencesSendsToAQueuedTarget(t *testing.T) {
	t.Parallel()
	c, d := newFenceTest(t)
	running := startGated(t, c, d, "req-fence-send-running")
	queued := startGated(t, c, d, "req-fence-send-queued")
	// The second child settles and stays resumable, so its follow-up would
	// otherwise be admitted.
	settleChild(t, c, d, queued.ChildID)

	if _, err := c.StopChild(context.Background(), running.ChildID, 0); err != nil {
		t.Fatalf("StopChild(%s): %v", running.ChildID, err)
	}
	if _, err := c.StopChild(context.Background(), queued.ChildID, 0); err != nil {
		t.Fatalf("StopChild(%s): %v", queued.ChildID, err)
	}
	nextClose(t, d, running.ChildID)
	_, err := c.Send(context.Background(), SendRequest{
		ChildID:   queued.ChildID,
		AfterRun:  queued.Run,
		Brief:     "too late",
		RequestID: "req-fence-send-late",
	})
	if !isRefusal(err, RefusalChildClosed) {
		t.Fatalf("send to a queued stop target = %v, want the typed %q refusal", err, RefusalChildClosed)
	}
	d.release(running.ChildID)
	nextClose(t, d, queued.ChildID)
	d.release(queued.ChildID)
	waitChildPhase(t, c, running.ChildID, delegatestore.PhaseClosed)
	waitChildPhase(t, c, queued.ChildID, delegatestore.PhaseClosed)
}

// TestStopChildJoinsTheQueuedPlanForTheSameTarget: a repeat stop joins one plan.
func TestStopChildJoinsTheQueuedPlanForTheSameTarget(t *testing.T) {
	t.Parallel()
	c, d, child := startFencedChild(t, "req-fence-dedup")

	if stop, err := c.StopChild(context.Background(), child.ChildID, 0); err != nil || stop.Outcome != StopOutcomeRequested {
		t.Fatalf("queued stop = %+v with error %v, want a requested stop", stop, err)
	}
	nextClose(t, d, child.ChildID)

	entered := make(chan struct{})
	joinedCh := make(chan ChildStop, 1)
	errCh := make(chan error, 1)
	go func() {
		joined, err := c.StopChild(&waitEnteredContext{Context: context.Background(), entered: entered}, child.ChildID, 10*time.Second)
		joinedCh <- joined
		errCh <- err
	}()
	testwait.Receive(t, "the repeat StopChild to enter its wait", entered)
	d.release(child.ChildID)
	joined, err := <-joinedCh, <-errCh
	if err != nil {
		t.Fatalf("repeat StopChild: %v", err)
	}
	assertClosedStop(t, joined)
	if closes := d.closesFor(child.ChildID); closes != 1 {
		t.Fatalf("driver closes = %d, want the one plan's close", closes)
	}
	again, err := c.StopChild(context.Background(), child.ChildID, 0)
	if err != nil {
		t.Fatalf("StopChild after close: %v", err)
	}
	if again.Outcome != StopOutcomeAlreadyClosed || again.Status != string(delegatestore.PhaseClosed) {
		t.Fatalf("stop after close = %+v, want already_closed", again)
	}
}

// TestShutdownChildrenFencesEveryLifecycleVerb: shutdown fences every verb.
func TestShutdownChildrenFencesEveryLifecycleVerb(t *testing.T) {
	t.Parallel()
	c, _, child := startFencedChild(t, "req-fence-latch")

	c.BeginShutdown()
	ctx := context.Background()
	refuse := func(what string, err error) {
		t.Helper()
		if !isRefusal(err, RefusalShuttingDown) {
			t.Fatalf("%s during shutdown = %v, want the typed %q refusal", what, err, RefusalShuttingDown)
		}
	}
	_, err := c.Start(ctx, StartRequest{
		Harness: "probe-harness", Name: "late", Brief: "too late", RequestID: "req-fence-late", ParentTurnID: "t_late",
	})
	refuse("start", err)
	_, err = c.Send(ctx, SendRequest{
		ChildID: child.ChildID, AfterRun: child.Run, Brief: "too late", RequestID: "req-fence-late-send",
	})
	refuse("send", err)
	_, err = c.StopRun(ctx, StopRequest{ChildID: child.ChildID, AfterRun: child.Run, RequestID: "req-fence-late-stop"})
	refuse("stop run", err)
	_, err = c.StopLatestRun(ctx, child.ChildID)
	refuse("stop latest run", err)
	_, err = c.StopChild(ctx, child.ChildID, 0)
	refuse("stop child", err)
}

// TestShutdownChildrenRepeatsAsANoOp: a repeated drain closes nothing again.
func TestShutdownChildrenRepeatsAsANoOp(t *testing.T) {
	t.Parallel()
	c, d := newFenceTest(t)
	running := startGated(t, c, d, "req-fence-repeat-running")
	idle := startGated(t, c, d, "req-fence-repeat-idle")
	settleChild(t, c, d, idle.ChildID)

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		c.ShutdownChildren(context.Background())
	}()
	for _, childID := range []string{running.ChildID, idle.ChildID} {
		nextClose(t, d, childID)
		d.release(childID)
	}
	<-drained

	c.ShutdownChildren(context.Background())
	for _, childID := range []string{running.ChildID, idle.ChildID} {
		if closes := d.closesFor(childID); closes != 1 {
			t.Fatalf("child %s closed %d times across two shutdowns, want 1", childID, closes)
		}
	}
}

// TestStopChildSettlesTheStoppingRun: the stop settlement keeps the captured report.
func TestStopChildSettlesTheStoppingRun(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, requestID string
		ending          *Ending
		wantText        string
		wantTruncated   bool
	}{
		{"captured partial report", "req-fence-captured",
			&Ending{Status: OutcomeCancelled, Reason: interruptedReason, Text: "partial captured work", Truncated: true},
			"partial captured work", true},
		{"synthetic stop packet", "req-fence-empty",
			&Ending{Status: OutcomeCancelled, Reason: interruptedReason}, stopPacketReason, false},
		{"raced completed ending", "req-fence-raced",
			&Ending{Status: OutcomeCompleted, Text: "raced report"}, "raced report", false},
		{"stopping phase while the close is queued", "req-fence-classify", nil, stopPacketReason, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, d, child := startFencedChild(t, tc.requestID)
			if tc.ending != nil {
				d.setEnding(child.ChildID, *tc.ending)
			}

			stop, err := c.StopChild(context.Background(), child.ChildID, 0)
			if err != nil || stop.Status != string(delegatestore.PhaseStopping) {
				t.Fatalf("queued stop = %+v with error %v, want the stopping phase", stop, err)
			}
			nextClose(t, d, child.ChildID)
			report := assertStoppedReport(t, c, child.Run)
			if report.Text != tc.wantText || report.Truncated != tc.wantTruncated {
				t.Fatalf("stopped run = %+v, want text %q truncated %v", report, tc.wantText, tc.wantTruncated)
			}
			d.release(child.ChildID)
			waitChildPhase(t, c, child.ChildID, delegatestore.PhaseClosed)
			closed := RunReport{}
			for _, view := range c.Children() {
				if view.ChildID == child.ChildID {
					closed = view
				}
			}
			if closed.Phase != string(delegatestore.PhaseClosed) || closed.Resumable {
				t.Fatalf("closed child = %+v, want a closed non-resumable child", closed)
			}
		})
	}
}

// TestShutdownChildrenPreservesTheCapturedReport: shutdown keeps the captured work.
func TestShutdownChildrenPreservesTheCapturedReport(t *testing.T) {
	t.Parallel()
	c, d, child := startFencedChild(t, "req-fence-shutdown-captured")
	d.setEnding(child.ChildID, Ending{
		Status:    OutcomeCancelled,
		Reason:    interruptedReason,
		Text:      "partial captured work",
		Truncated: true,
	})

	drained := make(chan struct{})
	go func() {
		defer close(drained)
		c.ShutdownChildren(context.Background())
	}()
	nextClose(t, d, child.ChildID)
	report := readRunReport(t, c, child.Run)
	if report.Outcome != string(OutcomeCancelled) || report.Reason != interruptedReason {
		t.Fatalf("shutdown run = %+v, want cancelled/%s", report, interruptedReason)
	}
	if report.Text != "partial captured work" || !report.Truncated {
		t.Fatalf("shutdown run = %+v, want the captured partial report marked truncated", report)
	}
	d.release(child.ChildID)
	<-drained
	waitChildPhase(t, c, child.ChildID, delegatestore.PhaseClosed)
	if closes := d.closesFor(child.ChildID); closes != 1 {
		t.Fatalf("child %s closed %d times, want 1", child.ChildID, closes)
	}
}

// TestStopChildRetriesTeardownAfterTheCloseFails: a retry completes the fence.
func TestStopChildRetriesTeardownAfterTheCloseFails(t *testing.T) {
	t.Parallel()
	c, d, child := startFencedChild(t, "req-fence-teardown-retry")
	d.setEnding(child.ChildID, Ending{
		Status:    OutcomeCancelled,
		Reason:    interruptedReason,
		Text:      "partial captured work",
		Truncated: true,
	})
	d.failClose(child.ChildID, 1)

	stop, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second)
	if err == nil {
		t.Fatalf("StopChild(%s) reported %+v, want the teardown error", child.ChildID, stop)
	}
	if closes := d.closesFor(child.ChildID); closes != 1 {
		t.Fatalf("driver closes = %d after the failed teardown, want 1", closes)
	}

	requestSeq, resumable, live := pendingStopState(c, child.ChildID)
	if !resumable || requestSeq == 0 || !live {
		t.Fatalf("failed teardown state = seq %d resumable %v live %v, want a pending resumable live child", requestSeq, resumable, live)
	}
	if stop.Outcome != StopOutcomeRequested || stop.Status != string(delegatestore.PhaseStopping) {
		t.Fatalf("failed stop = %+v, want the stopping fence rather than a closed answer", stop)
	}

	assertEventCount(t, c, child.ChildID, delegatestore.EventDelegateSubtreeStopCompleted, 0)
	assertEventCount(t, c, child.ChildID, delegatestore.EventDelegateSubtreeStopRequested, 1)
	assertEventCount(t, c, child.ChildID, delegatestore.EventDelegateRunFinished, 1)

	report := assertStoppedReport(t, c, child.Run)
	if report.Text != "partial captured work" || !report.Truncated {
		t.Fatalf("stopped run after the failed teardown = %+v, want the captured partial report marked truncated", report)
	}

	d.release(child.ChildID)
	retry, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second)
	if err != nil {
		t.Fatalf("retried StopChild(%s): %v", child.ChildID, err)
	}
	assertClosedStop(t, retry)
	assertFenceCleared(t, c, child.ChildID)
	assertStopJournal(t, c, child.ChildID, requestSeq, 1)

	report = readRunReport(t, c, child.Run)
	if report.Text != "partial captured work" || !report.Truncated {
		t.Fatalf("stopped run after the retry = %+v, want the settled captured report preserved", report)
	}
}

// TestSendRefusesAChildWhoseTeardownFailed: a failed teardown refuses follow-ups.
func TestSendRefusesAChildWhoseTeardownFailed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, requestID string
		settleFirst     bool
	}{
		{"running generation", "req-fence-send-after-failed-stop", false},
		{"idle generation", "req-fence-idle-teardown", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, d, child := startFencedChild(t, tc.requestID)
			if tc.settleFirst {
				settleChild(t, c, d, child.ChildID)
			}
			failTeardown(t, c, d, child.ChildID)
			if !closeFailureRecorded(c, child.ChildID) {
				t.Fatalf("failed teardown did not record the close failure for %s", child.ChildID)
			}
			d.release(child.ChildID)

			_, err := c.Send(context.Background(), SendRequest{
				ChildID:   child.ChildID,
				AfterRun:  child.Run,
				Brief:     "must not start",
				RequestID: "req-fence-send-after-failed-stop-retry",
			})
			if !isRefusal(err, RefusalChildClosed) {
				t.Fatalf("send after failed teardown = %v, want the typed %q refusal", err, RefusalChildClosed)
			}
			if sent := d.sendsFor(child.ChildID); sent != 0 {
				t.Fatalf("driver ran %d follow-up generations after the failed teardown, want none", sent)
			}

			retry, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second)
			if err != nil {
				t.Fatalf("retried StopChild(%s): %v", child.ChildID, err)
			}
			assertClosedStop(t, retry)
			assertFenceCleared(t, c, child.ChildID)
			if closeFailureRecorded(c, child.ChildID) {
				t.Fatalf("successful retry left the close failure recorded for %s", child.ChildID)
			}
		})
	}
}

// TestStopChildRetriesAGenTwoTeardownAfterRepeatedCloseFailures: only the fence retries.
func TestStopChildRetriesAGenTwoTeardownAfterRepeatedCloseFailures(t *testing.T) {
	t.Parallel()
	c, d, child := startFencedChild(t, "req-fence-gen-two-retry")
	settleChild(t, c, d, child.ChildID)

	followUp := startSecondGeneration(t, c, d, child, "req-fence-gen-two-retry-send")
	d.setEnding(child.ChildID, Ending{
		Status:    OutcomeCancelled,
		Reason:    interruptedReason,
		Text:      "generation-two captured work",
		Truncated: true,
	})
	d.failClose(child.ChildID, 2)

	first, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second)
	if err == nil {
		t.Fatalf("first StopChild(%s) reported %+v, want the teardown error", child.ChildID, first)
	}
	if first.Outcome != StopOutcomeRequested || first.Status != string(delegatestore.PhaseStopping) {
		t.Fatalf("first failed stop = %+v, want the stopping fence", first)
	}
	requestSeq, resumable, live := pendingStopState(c, child.ChildID)
	if resumable || requestSeq == 0 || !live {
		t.Fatalf("generation-two stop state = seq %d resumable %v live %v, want a pending closed live child", requestSeq, resumable, live)
	}
	assertEventCount(t, c, child.ChildID, delegatestore.EventDelegateSubtreeStopCompleted, 0)

	// Only the pending stop sequence keeps the retry alive.
	second, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second)
	if err == nil {
		t.Fatalf("second StopChild(%s) reported %+v, want the teardown error", child.ChildID, second)
	}
	stillSeq, stillResumable, stillLive := pendingStopState(c, child.ChildID)
	if stillSeq != requestSeq || stillResumable || !stillLive {
		t.Fatalf("second failed teardown state = seq %d resumable %v live %v, want the original fence %d, closed and live", stillSeq, stillResumable, stillLive, requestSeq)
	}
	if closes := d.closesFor(child.ChildID); closes != 2 {
		t.Fatalf("driver closes = %d after two failed teardowns, want one close attempt each", closes)
	}

	d.release(child.ChildID)
	third, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second)
	if err != nil {
		t.Fatalf("final retried StopChild(%s): %v", child.ChildID, err)
	}
	assertClosedStop(t, third)
	if closes := d.closesFor(child.ChildID); closes != 3 {
		t.Fatalf("driver closes = %d after the successful retry, want one attempt per stop and no spend-retirement race", closes)
	}
	assertFenceCleared(t, c, child.ChildID)
	assertStopJournal(t, c, child.ChildID, requestSeq, 2)

	report := readRunReport(t, c, followUp.Run)
	if report.Text != "generation-two captured work" || !report.Truncated {
		t.Fatalf("generation-two report = %+v, want the captured partial report preserved", report)
	}
}

// TestShutdownChildrenCompletesAFailedTeardownFence: shutdown completes the fence.
func TestShutdownChildrenCompletesAFailedTeardownFence(t *testing.T) {
	t.Parallel()
	c, d, child := startFencedChild(t, "req-fence-shutdown-failed")
	failTeardown(t, c, d, child.ChildID)
	requestSeq, resumable, live := pendingStopState(c, child.ChildID)
	if requestSeq == 0 || !resumable || !live {
		t.Fatalf("failed teardown state = seq %d resumable %v live %v, want a pending resumable live child", requestSeq, resumable, live)
	}

	d.release(child.ChildID)
	c.ShutdownChildren(context.Background())
	assertFenceCleared(t, c, child.ChildID)
	assertStopJournal(t, c, child.ChildID, requestSeq, 1)
}

// TestStopChildClosesAChildTheControllerDoesNotReportLive: the driver owns close.
func TestStopChildClosesAChildTheControllerDoesNotReportLive(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, requestID string
		stale           bool
	}{
		{"controller has not marked it live", "req-fence-unmarked-live", false},
		{"driver transport ended with a retained handle", "req-fence-driver-authority", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, d, child := startFencedChild(t, tc.requestID)
			settleChild(t, c, d, child.ChildID)
			c.mu.Lock()
			delete(c.live, child.ChildID)
			c.mu.Unlock()
			if tc.stale {
				d.markStale(child.ChildID)
			}
			if live := d.ChildLive(child.ChildID); live != !tc.stale {
				t.Fatalf("driver liveness = %v with stale = %v, want %v", live, tc.stale, !tc.stale)
			}

			type stopResult struct {
				stop ChildStop
				err  error
			}
			result := make(chan stopResult, 1)
			go func() {
				stop, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second)
				result <- stopResult{stop: stop, err: err}
			}()
			select {
			case <-d.closing:
				d.release(child.ChildID)
			case <-time.After(10 * time.Second):
				t.Fatal("the stop never asked the driver to close the retained handle")
			}
			got := <-result
			if got.err != nil {
				t.Fatalf("StopChild(%s): %v", child.ChildID, got.err)
			}
			if closes := d.closesFor(child.ChildID); closes != 1 {
				t.Fatalf("driver closes = %d for a retained handle, want the stop to ask the driver", closes)
			}
			assertClosedStop(t, got.stop)
			assertFenceCleared(t, c, child.ChildID)
			if closeFailureRecorded(c, child.ChildID) {
				t.Fatalf("stop kept the close failure after the driver confirmed the close")
			}
		})
	}
}

// TestStopChildClearsAStaleCloseFailureAfterTheChildExits: retry clears the failure.
func TestStopChildClearsAStaleCloseFailureAfterTheChildExits(t *testing.T) {
	t.Parallel()
	c, d, child := startFencedChild(t, "req-fence-stale-close")
	settleChild(t, c, d, child.ChildID)
	failTeardown(t, c, d, child.ChildID)
	d.markExited(child.ChildID)
	d.release(child.ChildID)

	stop, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second)
	if err != nil {
		t.Fatalf("retried StopChild(%s): %v", child.ChildID, err)
	}
	assertClosedStop(t, stop)
	assertFenceCleared(t, c, child.ChildID)
	if closeFailureRecorded(c, child.ChildID) {
		t.Fatalf("retried stop kept the close failure for a child that exited")
	}
	// After the exit the driver holds nothing, so only the failed attempt tore down.
	if closes := d.closesFor(child.ChildID); closes != 1 {
		t.Fatalf("driver closes = %d after the transport exited, want the failed attempt", closes)
	}
}

// TestRetireSpentChildLeavesAPendingStopAlone: retirement leaves the fence alone.
func TestRetireSpentChildLeavesAPendingStopAlone(t *testing.T) {
	t.Parallel()
	c, d, child := startFencedChild(t, "req-fence-spent-retire")
	settleChild(t, c, d, child.ChildID)

	startSecondGeneration(t, c, d, child, "req-fence-spent-retire-send")
	d.setEnding(child.ChildID, Ending{
		Status: OutcomeCancelled,
		Reason: interruptedReason,
		Text:   "generation-two captured work",
	})
	failTeardown(t, c, d, child.ChildID)
	seq, _, _ := pendingStopState(c, child.ChildID)
	if seq == 0 {
		t.Fatalf("failed teardown left no pending stop fence")
	}
	closes := d.closesFor(child.ChildID)

	c.retireSpentChild(child.ChildID, 2)
	if got := d.closesFor(child.ChildID); got != closes {
		t.Fatalf("spent retirement made %d close attempts, want none while the stop fence pends", got-closes)
	}
	if got, _, _ := pendingStopState(c, child.ChildID); got != seq {
		t.Fatalf("spent retirement changed the pending stop from %d to %d", seq, got)
	}
}

// TestStopChildClosesADisjointChildWhileAnotherStopPends: fences are per child.
func TestStopChildClosesADisjointChildWhileAnotherStopPends(t *testing.T) {
	t.Parallel()
	c, d := newFenceTest(t)
	first := startGated(t, c, d, "req-fence-disjoint-first")
	second := startGated(t, c, d, "req-fence-disjoint-second")
	settleChild(t, c, d, second.ChildID)

	failTeardown(t, c, d, first.ChildID)
	firstSeq, _, firstLive := pendingStopState(c, first.ChildID)
	if firstSeq == 0 || !firstLive {
		t.Fatalf("first failed stop = seq %d live %v, want a pending fence on a retained handle", firstSeq, firstLive)
	}

	d.release(second.ChildID)
	stop, err := c.StopChild(context.Background(), second.ChildID, 10*time.Second)
	if err != nil {
		t.Fatalf("disjoint StopChild(%s): %v", second.ChildID, err)
	}
	assertClosedStop(t, stop)
	if got, _, _ := pendingStopState(c, first.ChildID); got != firstSeq {
		t.Fatalf("first pending stop changed to %d while the disjoint child stopped, want %d", got, firstSeq)
	}

	d.release(first.ChildID)
	retry, err := c.StopChild(context.Background(), first.ChildID, 10*time.Second)
	if err != nil {
		t.Fatalf("retried StopChild(%s): %v", first.ChildID, err)
	}
	assertClosedStop(t, retry)
	assertFenceCleared(t, c, first.ChildID)
	assertStopJournal(t, c, first.ChildID, firstSeq, 1)
}

// TestStopRunRefusesAChildWhosePermanentStopIsPending: run stops answer child_closed.
func TestStopRunRefusesAChildWhosePermanentStopIsPending(t *testing.T) {
	t.Parallel()
	c, d, child := startFencedChild(t, "req-stop-pending-run-stop")

	queued, err := c.StopChild(context.Background(), child.ChildID, 0)
	if err != nil {
		t.Fatalf("StopChild(%s): %v", child.ChildID, err)
	}
	if queued.Outcome != StopOutcomeRequested || queued.Status != string(delegatestore.PhaseStopping) {
		t.Fatalf("queued permanent stop = %+v, want the stopping fence", queued)
	}

	_, err = c.StopRun(context.Background(), StopRequest{
		ChildID:   child.ChildID,
		AfterRun:  child.Run,
		RequestID: "req-stop-pending-run-stop-late",
	})
	if !isRefusal(err, RefusalChildClosed) {
		t.Fatalf("delegate_stop of a stop-pending child = %v, want the typed %q refusal", err, RefusalChildClosed)
	}
	if _, err := c.StopLatestRun(context.Background(), child.ChildID); !isRefusal(err, RefusalChildClosed) {
		t.Fatalf("evener/delegate/stop of a stop-pending child = %v, want the typed %q refusal", err, RefusalChildClosed)
	}

	d.release(child.ChildID)
	waitChildPhase(t, c, child.ChildID, delegatestore.PhaseClosed)
	assertStoppedReport(t, c, child.Run)
}

// TestStopRunAnswersCancelRequestedForARunningChild: cancel_requested replays.
func TestStopRunAnswersCancelRequestedForARunningChild(t *testing.T) {
	t.Parallel()
	c, _, child := startFencedChild(t, "req-stop-run-status")

	request := StopRequest{
		ChildID:   child.ChildID,
		AfterRun:  child.Run,
		RequestID: "req-stop-run-status-stop",
	}
	answer, err := c.StopRun(context.Background(), request)
	if err != nil {
		t.Fatalf("StopRun(%s): %v", child.ChildID, err)
	}
	if answer.Status != "cancel_requested" {
		t.Fatalf("delegate_stop status = %q, want %q", answer.Status, "cancel_requested")
	}
	if answer.ChildID != child.ChildID || answer.Run != child.Run {
		t.Fatalf("delegate_stop answered child %q run %q, want %q / %q", answer.ChildID, answer.Run, child.ChildID, child.Run)
	}
	replay, err := c.StopRun(context.Background(), request)
	if err != nil {
		t.Fatalf("replayed StopRun(%s): %v", child.ChildID, err)
	}
	if replay != answer {
		t.Fatalf("replayed delegate_stop = %+v, want the original receipt %+v", replay, answer)
	}
}

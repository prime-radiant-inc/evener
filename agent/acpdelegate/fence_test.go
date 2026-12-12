package acpdelegate

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// runGate is a channel one test can close to let a driver call through.
type runGate struct {
	once sync.Once
	ch   chan struct{}
}

func newRunGate() *runGate { return &runGate{ch: make(chan struct{})} }

func (g *runGate) open() { g.once.Do(func() { close(g.ch) }) }

// gatedStopDriver keeps every run open until its child is cancelled and parks
// every close until the test releases it, so one stop in flight can be observed
// while the queue behind it is still untouched.
type gatedStopDriver struct {
	mu      sync.Mutex
	runs    map[string]*runGate
	closes  map[string]*runGate
	endings map[string]Ending
	// closeFailures counts the close attempts for a child that must answer an
	// error before the driver retires its vendor group.
	closeFailures map[string]int
	// resident names the children whose vendor session the driver holds.
	resident map[string]bool
	// stale names the children whose transport ended while the driver still
	// retains the handle whose close must be attempted.
	stale map[string]bool
	// sends counts the follow-up generations the driver was asked to run.
	sends   map[string]int
	seen    []string
	order   []string
	spawned chan string
	closing chan string
	// cancelHolds keeps a cancelled run open until the test releases it, so a
	// stop in flight can be observed while the prompt still executes. Set it
	// before the controller starts.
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

// ChildLive reports whether the driver still holds the child's vendor session.
func (d *gatedStopDriver) ChildLive(childID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.resident[childID] && !d.stale[childID]
}

func (d *gatedStopDriver) ReconcileChild(context.Context, Child, bool) (bool, error) {
	return false, nil
}

func (d *gatedStopDriver) CheckAdmission(context.Context, string) (LaunchState, error) {
	return LaunchReady, nil
}

// release lets one close proceed.
func (d *gatedStopDriver) release(childID string) { d.gate(d.closes, childID).open() }

// releaseRun lets one child's open run end.
func (d *gatedStopDriver) releaseRun(childID string) { d.gate(d.runs, childID).open() }

// blockNextRun installs a fresh unopened gate, so the child's next run stays
// open until releaseRun even when an earlier generation already used its gate.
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

// markStale makes the driver report the child's transport has ended while it
// still retains the handle whose close was never confirmed.
func (d *gatedStopDriver) markStale(childID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stale[childID] = true
}

// setEnding makes a child's parked run answer with the configured ending once
// its cancel releases it.
func (d *gatedStopDriver) setEnding(childID string, ending Ending) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.endings[childID] = ending
}

// releaseAll opens every run and close gate, so a test cleanup never waits on a
// driver call it stopped observing.
func (d *gatedStopDriver) releaseAll() {
	d.mu.Lock()
	ids := append([]string(nil), d.seen...)
	d.mu.Unlock()
	for _, childID := range ids {
		d.gate(d.runs, childID).open()
		d.release(childID)
	}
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

// sendsFor reports how many follow-up generations the driver was asked to run.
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

// startGated admits one child whose run stays open until the test ends it.
func startGated(t *testing.T, c *Controller, d *gatedStopDriver, requestID string) Receipt {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	receipt, err := c.Start(ctx, StartRequest{
		Harness:      "probe-harness",
		Name:         requestID,
		Brief:        "hold the run open",
		RequestID:    requestID,
		ParentTurnID: "t_probe",
	})
	if err != nil {
		t.Fatalf("Start(%q): %v", requestID, err)
	}
	nextSpawn(t, d, receipt.ChildID)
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

// nextClose returns the child whose close the driver entered next.
func nextClose(t *testing.T, d *gatedStopDriver, want string) {
	t.Helper()
	select {
	case childID := <-d.closing:
		if childID != want {
			t.Fatalf("close entered for %q, want %q", childID, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("no close entered for %q", want)
	}
}

// nextSpawn returns the child whose run the driver entered next.
func nextSpawn(t *testing.T, d *gatedStopDriver, want string) {
	t.Helper()
	select {
	case childID := <-d.spawned:
		if childID != want {
			t.Fatalf("spawn entered for %q, want %q", childID, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("no spawn entered for %q", want)
	}
}

// TestStopChildSerializesDifferentTargetsInRequestOrder pins the queue: two
// different-target stops run one at a time in request order, so the second
// child's run is untouched while the first child's close is in flight.
func TestStopChildSerializesDifferentTargetsInRequestOrder(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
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

	// The queue took the first request; its close is the point the second
	// request cannot pass.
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

// TestStopChildHoldsConcurrencySlotUntilSettled pins the concurrency slot: a
// child stopped while its prompt is still running keeps counting against the
// run limit until its run settles, so a third start cannot begin while two
// prompts are in flight.
func TestStopChildHoldsConcurrencySlotUntilSettled(t *testing.T) {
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

	_, err := c.Start(context.Background(), StartRequest{
		Harness:      "probe-harness",
		Name:         "req-slot-third",
		Brief:        "must wait for the stopping run",
		RequestID:    "req-slot-third",
		ParentTurnID: "t_probe",
	})
	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Code != RefusalConcurrencyLimit {
		t.Fatalf("start while a stopped run is still executing = %v, want the typed %q refusal", err, RefusalConcurrencyLimit)
	}

	d.releaseRun(first.ChildID)
	nextClose(t, d, first.ChildID)
	d.release(first.ChildID)
	waitChildPhase(t, c, first.ChildID, delegatestore.PhaseClosed)

	startGated(t, c, d, "req-slot-replacement")
}

// TestStopChildFencesSendsToAQueuedTarget pins the in-memory admission fence: a
// child whose stop is queued behind another close refuses a follow-up before
// its journal stop request is committed.
func TestStopChildFencesSendsToAQueuedTarget(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	running := startGated(t, c, d, "req-fence-send-running")
	queued := startGated(t, c, d, "req-fence-send-queued")
	// The second child settles and stays resumable, so its follow-up would
	// otherwise be admitted.
	d.releaseRun(queued.ChildID)
	waitChildPhase(t, c, queued.ChildID, delegatestore.PhaseIdle)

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
	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Code != RefusalChildClosed {
		t.Fatalf("send to a queued stop target = %v, want the typed %q refusal", err, RefusalChildClosed)
	}
	d.release(running.ChildID)
	nextClose(t, d, queued.ChildID)
	d.release(queued.ChildID)
	waitChildPhase(t, c, running.ChildID, delegatestore.PhaseClosed)
	waitChildPhase(t, c, queued.ChildID, delegatestore.PhaseClosed)
}

// TestStopChildJoinsTheQueuedPlanForTheSameTarget pins the dedup: a repeat stop
// of a child already being closed waits on that plan instead of queueing a
// second close, and a stop after the close answers already_closed.
func TestStopChildJoinsTheQueuedPlanForTheSameTarget(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-dedup")

	if stop, err := c.StopChild(context.Background(), child.ChildID, 0); err != nil || stop.Outcome != StopOutcomeRequested {
		t.Fatalf("queued stop = %+v with error %v, want a requested stop", stop, err)
	}
	nextClose(t, d, child.ChildID)

	released := make(chan struct{})
	go func() {
		d.release(child.ChildID)
		close(released)
	}()
	joined, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second)
	<-released
	if err != nil {
		t.Fatalf("repeat StopChild: %v", err)
	}
	if joined.Status != string(delegatestore.PhaseClosed) || joined.Outcome != StopOutcomeClosed {
		t.Fatalf("joined stop = %+v, want the plan's closed answer", joined)
	}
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

// TestStopChildReportsTheStoppingPhaseUntilTheCloseLands pins the classification
// a caller reads: the stopping phase answers stop_requested while the close is
// queued, and closed with the stopped run once it lands. The fold classifies a
// run finished while its subtree stop is pending as stopped/stopped_by_parent;
// only a run cancel (delegate_stop) settles cancelled/parent_interrupt.
func TestStopChildReportsTheStoppingPhaseUntilTheCloseLands(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-classify")

	if stop, err := c.StopChild(context.Background(), child.ChildID, 0); err != nil || stop.Status != string(delegatestore.PhaseStopping) {
		t.Fatalf("queued stop = %+v with error %v, want the stopping phase", stop, err)
	}
	nextClose(t, d, child.ChildID)
	// The run settles before the driver teardown, so the journal already
	// reports the stop while the close is still in flight.
	report, ok := c.Read(context.Background(), child.Run)
	if !ok {
		t.Fatalf("Read(%q) found no run", child.Run)
	}
	if report.Outcome != string(delegatestore.OutcomeStopped) || report.Reason != delegatestore.ReasonStoppedByParent {
		t.Fatalf("stopped run = %+v, want %q with reason %q", report, delegatestore.OutcomeStopped, delegatestore.ReasonStoppedByParent)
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
}

// TestShutdownChildrenFencesEveryLifecycleVerb pins the latch: once a shutdown
// begins, starts, sends, run stops and permanent closes are all refused with the
// typed shutting_down code.
func TestShutdownChildrenFencesEveryLifecycleVerb(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-latch")

	c.BeginShutdown()
	ctx := context.Background()
	for name, err := range map[string]error{
		"start": func() error {
			_, startErr := c.Start(ctx, StartRequest{
				Harness: "probe-harness", Name: "late", Brief: "too late", RequestID: "req-fence-late", ParentTurnID: "t_late",
			})
			return startErr
		}(),
		"send": func() error {
			_, sendErr := c.Send(ctx, SendRequest{
				ChildID: child.ChildID, AfterRun: child.Run, Brief: "too late", RequestID: "req-fence-late-send",
			})
			return sendErr
		}(),
		"stop run": func() error {
			_, stopErr := c.StopRun(ctx, StopRequest{ChildID: child.ChildID, AfterRun: child.Run, RequestID: "req-fence-late-stop"})
			return stopErr
		}(),
		"stop latest run": func() error {
			_, stopErr := c.StopLatestRun(ctx, child.ChildID)
			return stopErr
		}(),
		"stop child": func() error {
			_, stopErr := c.StopChild(ctx, child.ChildID, 0)
			return stopErr
		}(),
	} {
		var refusal *RefusalError
		if !errors.As(err, &refusal) || refusal.Code != RefusalShuttingDown {
			t.Fatalf("%s during shutdown = %v, want the typed %q refusal", name, err, RefusalShuttingDown)
		}
	}
}

// TestShutdownChildrenRepeatsAsANoOp pins the repeat shutdown: the first drain
// closes every child once, and a second drain finds nothing resumable, so no
// child is cancelled or closed twice.
func TestShutdownChildrenRepeatsAsANoOp(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	running := startGated(t, c, d, "req-fence-repeat-running")
	idle := startGated(t, c, d, "req-fence-repeat-idle")
	d.releaseRun(idle.ChildID)
	waitChildPhase(t, c, idle.ChildID, delegatestore.PhaseIdle)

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

// TestStopChildPreservesTheCapturedReport pins the permanent stop's report: the
// prompt answers its cancel with partial work, which delegate_read surfaces
// instead of the synthetic stop packet.
func TestStopChildPreservesTheCapturedReport(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-captured")
	d.setEnding(child.ChildID, Ending{
		Status:    OutcomeCancelled,
		Reason:    interruptedReason,
		Text:      "partial captured work",
		Truncated: true,
	})

	if _, err := c.StopChild(context.Background(), child.ChildID, 0); err != nil {
		t.Fatalf("StopChild(%s): %v", child.ChildID, err)
	}
	nextClose(t, d, child.ChildID)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	report, ok := c.Read(ctx, child.Run)
	if !ok {
		t.Fatalf("Read(%q) found no run", child.Run)
	}
	if report.Outcome != string(delegatestore.OutcomeStopped) || report.Reason != delegatestore.ReasonStoppedByParent {
		t.Fatalf("stopped run = %+v, want stopped/stopped_by_parent", report)
	}
	if report.Text != "partial captured work" || !report.Truncated {
		t.Fatalf("stopped run = %+v, want the captured partial report marked truncated", report)
	}
	d.release(child.ChildID)
	waitChildPhase(t, c, child.ChildID, delegatestore.PhaseClosed)
}

// TestStopChildFallsBackToTheSyntheticStopPacket pins the empty report: a prompt
// that answers its cancel with no text still settles as the stop packet.
func TestStopChildFallsBackToTheSyntheticStopPacket(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-empty")
	d.setEnding(child.ChildID, Ending{Status: OutcomeCancelled, Reason: interruptedReason})

	if _, err := c.StopChild(context.Background(), child.ChildID, 0); err != nil {
		t.Fatalf("StopChild(%s): %v", child.ChildID, err)
	}
	nextClose(t, d, child.ChildID)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	report, ok := c.Read(ctx, child.Run)
	if !ok {
		t.Fatalf("Read(%q) found no run", child.Run)
	}
	if report.Outcome != string(delegatestore.OutcomeStopped) || report.Reason != delegatestore.ReasonStoppedByParent {
		t.Fatalf("stopped run = %+v, want stopped/stopped_by_parent", report)
	}
	if report.Text != stopPacketReason || report.Truncated {
		t.Fatalf("stopped run = %+v, want the synthetic %q packet", report, stopPacketReason)
	}
	d.release(child.ChildID)
	waitChildPhase(t, c, child.ChildID, delegatestore.PhaseClosed)
}

// TestStopChildSettlesARacedCompletedEndingAsStopped pins the stopping phase's
// precedence: the fold forbids a prepared terminal there, so a prompt that
// completes after the stop was requested still settles stopped with its text.
func TestStopChildSettlesARacedCompletedEndingAsStopped(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-raced")
	d.setEnding(child.ChildID, Ending{Status: OutcomeCompleted, Text: "raced report"})

	if _, err := c.StopChild(context.Background(), child.ChildID, 0); err != nil {
		t.Fatalf("StopChild(%s): %v", child.ChildID, err)
	}
	nextClose(t, d, child.ChildID)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	report, ok := c.Read(ctx, child.Run)
	if !ok {
		t.Fatalf("Read(%q) found no run", child.Run)
	}
	if report.Outcome != string(delegatestore.OutcomeStopped) || report.Reason != delegatestore.ReasonStoppedByParent {
		t.Fatalf("stopped run = %+v, want stopped/stopped_by_parent", report)
	}
	if report.Text != "raced report" {
		t.Fatalf("stopped run = %+v, want the captured raced report", report)
	}
	d.release(child.ChildID)
	waitChildPhase(t, c, child.ChildID, delegatestore.PhaseClosed)
}

// TestShutdownChildrenPreservesTheCapturedReport pins the shutdown's report: a
// child whose prompt answers the parent's cancel with partial work settles
// cancelled/parent_interrupt with that work and is closed exactly once.
func TestShutdownChildrenPreservesTheCapturedReport(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-shutdown-captured")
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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	report, ok := c.Read(ctx, child.Run)
	if !ok {
		t.Fatalf("Read(%q) found no run", child.Run)
	}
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

// TestStopChildRetriesTeardownAfterTheCloseFails pins the teardown error: a
// permanent stop whose driver close fails reports the error, keeps the child
// resumable with its pending stop fence in place, and a retry completes the
// original fence once the close succeeds without settling the run twice.
func TestStopChildRetriesTeardownAfterTheCloseFails(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-teardown-retry")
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
	if !resumable {
		t.Fatalf("child %s stopped resumability on a failed teardown, want it still resumable", child.ChildID)
	}
	if requestSeq == 0 {
		t.Fatalf("child %s lost its pending stop fence on a failed teardown", child.ChildID)
	}
	if !live {
		t.Fatalf("child %s dropped liveness on a failed teardown, want the vendor claim retained", child.ChildID)
	}
	if stop.Outcome != StopOutcomeRequested || stop.Status != string(delegatestore.PhaseStopping) {
		t.Fatalf("failed stop = %+v, want the stopping fence rather than a closed answer", stop)
	}

	events, loadErr := c.store.Load()
	if loadErr != nil {
		t.Fatalf("load the journal after the failed teardown: %v", loadErr)
	}
	if completed := delegateEventsOfKind(events, child.ChildID, delegatestore.EventDelegateSubtreeStopCompleted); len(completed) != 0 {
		t.Fatalf("failed teardown completed %d subtree stops, want none", len(completed))
	}
	if requests := delegateEventsOfKind(events, child.ChildID, delegatestore.EventDelegateSubtreeStopRequested); len(requests) != 1 {
		t.Fatalf("failed teardown committed %d subtree stop requests, want 1", len(requests))
	}
	if finished := delegateEventsOfKind(events, child.ChildID, delegatestore.EventDelegateRunFinished); len(finished) != 1 {
		t.Fatalf("failed teardown settled %d runs, want 1", len(finished))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	report, ok := c.Read(ctx, child.Run)
	if !ok {
		t.Fatalf("Read(%q) found no run", child.Run)
	}
	if report.Outcome != string(delegatestore.OutcomeStopped) || report.Reason != delegatestore.ReasonStoppedByParent {
		t.Fatalf("stopped run after the failed teardown = %+v, want stopped/stopped_by_parent", report)
	}
	if report.Text != "partial captured work" || !report.Truncated {
		t.Fatalf("stopped run after the failed teardown = %+v, want the captured partial report marked truncated", report)
	}

	d.release(child.ChildID)
	retry, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second)
	if err != nil {
		t.Fatalf("retried StopChild(%s): %v", child.ChildID, err)
	}
	if retry.Status != string(delegatestore.PhaseClosed) || retry.Outcome != StopOutcomeClosed {
		t.Fatalf("retried stop = %+v, want the closed answer", retry)
	}

	pending, resumable, live := pendingStopState(c, child.ChildID)
	if resumable {
		t.Fatalf("child %s is still resumable after the successful retry", child.ChildID)
	}
	if pending != 0 {
		t.Fatalf("child %s still carries pending stop %d after the successful retry", child.ChildID, pending)
	}
	if live {
		t.Fatalf("child %s is still live after the successful retry", child.ChildID)
	}

	events, loadErr = c.store.Load()
	if loadErr != nil {
		t.Fatalf("load the journal after the retried teardown: %v", loadErr)
	}
	if requests := delegateEventsOfKind(events, child.ChildID, delegatestore.EventDelegateSubtreeStopRequested); len(requests) != 1 {
		t.Fatalf("retried teardown committed %d subtree stop requests, want the original 1", len(requests))
	}
	if finished := delegateEventsOfKind(events, child.ChildID, delegatestore.EventDelegateRunFinished); len(finished) != 1 {
		t.Fatalf("retried teardown settled %d runs, want the original 1", len(finished))
	}
	completed := delegateEventsOfKind(events, child.ChildID, delegatestore.EventDelegateSubtreeStopCompleted)
	if len(completed) != 1 {
		t.Fatalf("retried teardown completed %d subtree stops, want 1", len(completed))
	}
	if got := completed[0].SubtreeStopCompleted.RequestSeq; got != requestSeq {
		t.Fatalf("completed subtree stop request_seq = %d, want the original pending %d", got, requestSeq)
	}

	report, ok = c.Read(ctx, child.Run)
	if !ok {
		t.Fatalf("Read(%q) found no run after the retry", child.Run)
	}
	if report.Text != "partial captured work" || !report.Truncated {
		t.Fatalf("stopped run after the retry = %+v, want the settled captured report preserved", report)
	}
}

// TestSendRefusesAChildWhoseTeardownFailed pins the admission fence a failed
// permanent stop keeps: the aggregate is still stopping and resumable while
// the process teardown is unfinished, so a follow-up must answer the typed
// child_closed refusal and never reach the driver.
func TestSendRefusesAChildWhoseTeardownFailed(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-send-after-failed-stop")
	d.failClose(child.ChildID, 1)
	if _, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second); err == nil {
		t.Fatalf("StopChild(%s) succeeded despite the failed teardown", child.ChildID)
	}
	d.release(child.ChildID)

	_, err := c.Send(context.Background(), SendRequest{
		ChildID:   child.ChildID,
		AfterRun:  child.Run,
		Brief:     "must not start",
		RequestID: "req-fence-send-after-failed-stop-retry",
	})
	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Code != RefusalChildClosed {
		t.Fatalf("send after failed teardown = %v, want the typed %q refusal", err, RefusalChildClosed)
	}
	if sent := d.sendsFor(child.ChildID); sent != 0 {
		t.Fatalf("driver ran %d follow-up generations after the failed teardown, want none", sent)
	}
}

// TestStopChildRetriesAGenTwoTeardownAfterRepeatedCloseFailures pins the final
// generation's retry: its settlement closes resumability, so only the pending
// stop sequence says the child still owes teardown. Repeated close failures
// must keep answering the teardown error and retrying the driver close, and the
// eventual success must complete the original fence exactly once.
func TestStopChildRetriesAGenTwoTeardownAfterRepeatedCloseFailures(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-gen-two-retry")
	d.releaseRun(child.ChildID)
	waitChildPhase(t, c, child.ChildID, delegatestore.PhaseIdle)

	d.blockNextRun(child.ChildID)
	followUp, err := c.Send(context.Background(), SendRequest{
		ChildID:   child.ChildID,
		AfterRun:  child.Run,
		Brief:     "generation two",
		RequestID: "req-fence-gen-two-retry-send",
	})
	if err != nil {
		t.Fatalf("Send(%s): %v", child.ChildID, err)
	}
	nextSpawn(t, d, child.ChildID)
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
	if resumable {
		t.Fatalf("generation-two stop left the child resumable, want the final-generation closure")
	}
	if requestSeq == 0 {
		t.Fatalf("generation-two stop lost its pending fence")
	}
	if !live {
		t.Fatalf("generation-two stop dropped liveness on a failed teardown")
	}
	events, loadErr := c.store.Load()
	if loadErr != nil {
		t.Fatalf("load the journal after the first failed teardown: %v", loadErr)
	}
	if completed := delegateEventsOfKind(events, child.ChildID, delegatestore.EventDelegateSubtreeStopCompleted); len(completed) != 0 {
		t.Fatalf("first failed teardown completed %d subtree stops, want none", len(completed))
	}

	// The final generation's resumability is already closed, so only the
	// pending stop sequence keeps the retry alive.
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
	if third.Status != string(delegatestore.PhaseClosed) || third.Outcome != StopOutcomeClosed {
		t.Fatalf("final retried stop = %+v, want the closed answer", third)
	}
	if closes := d.closesFor(child.ChildID); closes != 3 {
		t.Fatalf("driver closes = %d after the successful retry, want one attempt per stop and no spend-retirement race", closes)
	}
	finalSeq, finalResumable, finalLive := pendingStopState(c, child.ChildID)
	if finalSeq != 0 || finalResumable || finalLive {
		t.Fatalf("final stop state = seq %d resumable %v live %v, want the fence cleared, closed and not live", finalSeq, finalResumable, finalLive)
	}

	events, loadErr = c.store.Load()
	if loadErr != nil {
		t.Fatalf("load the journal after the successful retry: %v", loadErr)
	}
	if requests := delegateEventsOfKind(events, child.ChildID, delegatestore.EventDelegateSubtreeStopRequested); len(requests) != 1 {
		t.Fatalf("gen-two stop committed %d subtree stop requests, want 1", len(requests))
	}
	if finished := delegateEventsOfKind(events, child.ChildID, delegatestore.EventDelegateRunFinished); len(finished) != 2 {
		t.Fatalf("gen-two stop settled %d runs across both generations, want 2", len(finished))
	}
	completed := delegateEventsOfKind(events, child.ChildID, delegatestore.EventDelegateSubtreeStopCompleted)
	if len(completed) != 1 {
		t.Fatalf("gen-two stop completed %d subtree stops, want exactly 1", len(completed))
	}
	if got := completed[0].SubtreeStopCompleted.RequestSeq; got != requestSeq {
		t.Fatalf("completed subtree stop request_seq = %d, want the original pending %d", got, requestSeq)
	}

	readCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	report, ok := c.Read(readCtx, followUp.Run)
	if !ok {
		t.Fatalf("Read(%q) found no run", followUp.Run)
	}
	if report.Text != "generation-two captured work" || !report.Truncated {
		t.Fatalf("generation-two report = %+v, want the captured partial report preserved", report)
	}
}

// TestShutdownChildrenCompletesAFailedTeardownFence pins the shutdown repair: a
// stranded pending stop from a failed teardown is completed by the shutdown's
// own close, so the journal is not left with a pending sequence.
func TestShutdownChildrenCompletesAFailedTeardownFence(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-shutdown-failed")
	d.failClose(child.ChildID, 1)
	if _, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second); err == nil {
		t.Fatalf("StopChild(%s) succeeded despite the failed teardown", child.ChildID)
	}
	requestSeq, resumable, live := pendingStopState(c, child.ChildID)
	if requestSeq == 0 || !resumable || !live {
		t.Fatalf("failed teardown state = seq %d resumable %v live %v, want a pending resumable live child", requestSeq, resumable, live)
	}

	d.release(child.ChildID)
	c.ShutdownChildren(context.Background())

	finalSeq, finalResumable, finalLive := pendingStopState(c, child.ChildID)
	if finalSeq != 0 || finalResumable || finalLive {
		t.Fatalf("shutdown state = seq %d resumable %v live %v, want the stranded fence completed and the child closed", finalSeq, finalResumable, finalLive)
	}
	events, err := c.store.Load()
	if err != nil {
		t.Fatalf("load the journal after shutdown: %v", err)
	}
	completed := delegateEventsOfKind(events, child.ChildID, delegatestore.EventDelegateSubtreeStopCompleted)
	if len(completed) != 1 {
		t.Fatalf("shutdown completed %d subtree stops, want exactly 1", len(completed))
	}
	if got := completed[0].SubtreeStopCompleted.RequestSeq; got != requestSeq {
		t.Fatalf("shutdown completed request_seq = %d, want the stranded %d", got, requestSeq)
	}
}

// TestSendRefusesAChildWhoseIdleTeardownFailed pins the idle close failure: an
// idle child's failed teardown leaves no pending stop fence, so the close
// failure itself must keep follow-ups refused until a stop retry succeeds.
func TestSendRefusesAChildWhoseIdleTeardownFailed(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-idle-teardown")
	d.releaseRun(child.ChildID)
	waitChildPhase(t, c, child.ChildID, delegatestore.PhaseIdle)
	d.failClose(child.ChildID, 1)
	if _, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second); err == nil {
		t.Fatalf("StopChild(%s) succeeded despite the failed teardown", child.ChildID)
	}
	c.mu.Lock()
	closeFailed := c.closeFailed[child.ChildID]
	c.mu.Unlock()
	if !closeFailed {
		t.Fatalf("idle failed teardown did not record the close failure for %s", child.ChildID)
	}

	_, err := c.Send(context.Background(), SendRequest{
		ChildID:   child.ChildID,
		AfterRun:  child.Run,
		Brief:     "must not start",
		RequestID: "req-fence-idle-teardown-send",
	})
	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Code != RefusalChildClosed {
		t.Fatalf("send after an idle failed teardown = %v, want the typed %q refusal", err, RefusalChildClosed)
	}
	if sent := d.sendsFor(child.ChildID); sent != 0 {
		t.Fatalf("driver ran %d follow-up generations after an idle failed teardown, want none", sent)
	}

	d.release(child.ChildID)
	retry, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second)
	if err != nil {
		t.Fatalf("retried StopChild(%s): %v", child.ChildID, err)
	}
	if retry.Status != string(delegatestore.PhaseClosed) || retry.Outcome != StopOutcomeClosed {
		t.Fatalf("retried stop = %+v, want the closed answer", retry)
	}
	finalSeq, finalResumable, finalLive := pendingStopState(c, child.ChildID)
	if finalSeq != 0 || finalResumable || finalLive {
		t.Fatalf("retried stop state = seq %d resumable %v live %v, want the child closed", finalSeq, finalResumable, finalLive)
	}
	c.mu.Lock()
	closeFailed = c.closeFailed[child.ChildID]
	c.mu.Unlock()
	if closeFailed {
		t.Fatalf("successful retry left the close failure recorded for %s", child.ChildID)
	}
}

// TestStopChildClosesAChildTheControllerHasNotMarkedLive pins the resume-bind
// window: the driver can hold a child whose admission the controller has not
// marked live yet, so a stop landing there must still close the vendor session
// instead of finalizing the child around a live handle.
func TestStopChildClosesAChildTheControllerHasNotMarkedLive(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-unmarked-live")
	d.releaseRun(child.ChildID)
	waitChildPhase(t, c, child.ChildID, delegatestore.PhaseIdle)

	// The driver holds the session; the controller's live bit has not landed.
	c.mu.Lock()
	delete(c.live, child.ChildID)
	c.mu.Unlock()
	d.release(child.ChildID)

	stop, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second)
	if err != nil {
		t.Fatalf("StopChild(%s): %v", child.ChildID, err)
	}
	if stop.Status != string(delegatestore.PhaseClosed) || stop.Outcome != StopOutcomeClosed {
		t.Fatalf("stop = %+v, want the closed answer", stop)
	}
	if closes := d.closesFor(child.ChildID); closes != 1 {
		t.Fatalf("driver closes = %d for a child the driver held, want 1", closes)
	}
	if _, _, live := pendingStopState(c, child.ChildID); live {
		t.Fatalf("stop left the driver-held child live")
	}
}

// TestStopChildClearsAStaleCloseFailureAfterTheChildExits pins the retry after a
// failed close whose transport has since ended: the resident handle may still
// own an unreaped process, so the retried stop must ask the driver to close it
// and only then clear the live bit and close failure.
func TestStopChildClearsAStaleCloseFailureAfterTheChildExits(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-stale-close")
	d.releaseRun(child.ChildID)
	waitChildPhase(t, c, child.ChildID, delegatestore.PhaseIdle)
	d.failClose(child.ChildID, 1)

	if stop, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second); err == nil {
		t.Fatalf("StopChild(%s) reported %+v despite the failed teardown", child.ChildID, stop)
	}
	d.markExited(child.ChildID)
	d.release(child.ChildID)

	stop, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second)
	if err != nil {
		t.Fatalf("retried StopChild(%s): %v", child.ChildID, err)
	}
	if stop.Status != string(delegatestore.PhaseClosed) || stop.Outcome != StopOutcomeClosed {
		t.Fatalf("retried stop = %+v, want the closed answer", stop)
	}
	seq, resumable, live := pendingStopState(c, child.ChildID)
	if seq != 0 || resumable || live {
		t.Fatalf("retried stop state = seq %d resumable %v live %v, want the child cleared", seq, resumable, live)
	}
	c.mu.Lock()
	closeFailed := c.closeFailed[child.ChildID]
	c.mu.Unlock()
	if closeFailed {
		t.Fatalf("retried stop kept the close failure for a child that exited")
	}
	// The retry asks the driver again, but the driver holds nothing after the
	// exit, so only the failed attempt was an actual teardown.
	if closes := d.closesFor(child.ChildID); closes != 1 {
		t.Fatalf("driver closes = %d after the transport exited, want the failed attempt", closes)
	}
}

// TestStopChildAsksTheDriverForAHandleItNoLongerReportsLive pins the driver's
// teardown authority: a child the controller never marked live, whose driver
// transport ended while the handle remains, must still be closed by the driver
// rather than reported stopped on the controller's own bookkeeping.
func TestStopChildAsksTheDriverForAHandleItNoLongerReportsLive(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-driver-authority")
	d.releaseRun(child.ChildID)
	waitChildPhase(t, c, child.ChildID, delegatestore.PhaseIdle)
	c.mu.Lock()
	delete(c.live, child.ChildID)
	c.mu.Unlock()
	d.markStale(child.ChildID)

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
	case <-time.After(2 * time.Second):
	}
	got := <-result
	if got.err != nil {
		t.Fatalf("StopChild(%s): %v", child.ChildID, got.err)
	}
	if closes := d.closesFor(child.ChildID); closes != 1 {
		t.Fatalf("driver closes = %d for a retained handle, want the stop to ask the driver", closes)
	}
	if got.stop.Status != string(delegatestore.PhaseClosed) || got.stop.Outcome != StopOutcomeClosed {
		t.Fatalf("stop = %+v, want the closed answer", got.stop)
	}
	c.mu.Lock()
	closeFailed := c.closeFailed[child.ChildID]
	c.mu.Unlock()
	if closeFailed {
		t.Fatalf("stop kept the close failure after the driver confirmed the close")
	}
}

// TestRetireSpentChildLeavesAPendingStopAlone pins the ownership rule: while a
// permanent stop's fence is pending, spent-generation retirement must not spend
// the retry's close or consume its failure.
func TestRetireSpentChildLeavesAPendingStopAlone(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	child := startGated(t, c, d, "req-fence-spent-retire")
	d.releaseRun(child.ChildID)
	waitChildPhase(t, c, child.ChildID, delegatestore.PhaseIdle)

	d.blockNextRun(child.ChildID)
	if _, err := c.Send(context.Background(), SendRequest{
		ChildID:   child.ChildID,
		AfterRun:  child.Run,
		Brief:     "generation two",
		RequestID: "req-fence-spent-retire-send",
	}); err != nil {
		t.Fatalf("Send(%s): %v", child.ChildID, err)
	}
	nextSpawn(t, d, child.ChildID)
	d.setEnding(child.ChildID, Ending{
		Status: OutcomeCancelled,
		Reason: interruptedReason,
		Text:   "generation-two captured work",
	})
	d.failClose(child.ChildID, 1)
	if stop, err := c.StopChild(context.Background(), child.ChildID, 10*time.Second); err == nil {
		t.Fatalf("StopChild(%s) reported %+v despite the failed teardown", child.ChildID, stop)
	}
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

// TestStopChildClosesADisjointChildWhileAnotherStopPends pins the fold
// contract at the controller: one child's failed teardown leaves its own fence
// pending without blocking a permanent stop of an unrelated child.
func TestStopChildClosesADisjointChildWhileAnotherStopPends(t *testing.T) {
	d := newGatedStopDriver()
	c := newStopTestController(t, d)
	t.Cleanup(d.releaseAll)
	first := startGated(t, c, d, "req-fence-disjoint-first")
	second := startGated(t, c, d, "req-fence-disjoint-second")
	d.releaseRun(second.ChildID)
	waitChildPhase(t, c, second.ChildID, delegatestore.PhaseIdle)

	d.failClose(first.ChildID, 1)
	if stop, err := c.StopChild(context.Background(), first.ChildID, 10*time.Second); err == nil {
		t.Fatalf("StopChild(%s) reported %+v despite the failed teardown", first.ChildID, stop)
	}
	firstSeq, _, firstLive := pendingStopState(c, first.ChildID)
	if firstSeq == 0 || !firstLive {
		t.Fatalf("first failed stop = seq %d live %v, want a pending fence on a retained handle", firstSeq, firstLive)
	}

	d.release(second.ChildID)
	stop, err := c.StopChild(context.Background(), second.ChildID, 10*time.Second)
	if err != nil {
		t.Fatalf("disjoint StopChild(%s): %v", second.ChildID, err)
	}
	if stop.Status != string(delegatestore.PhaseClosed) || stop.Outcome != StopOutcomeClosed {
		t.Fatalf("disjoint stop = %+v, want the closed answer", stop)
	}
	if got, _, _ := pendingStopState(c, first.ChildID); got != firstSeq {
		t.Fatalf("first pending stop changed to %d while the disjoint child stopped, want %d", got, firstSeq)
	}

	d.release(first.ChildID)
	retry, err := c.StopChild(context.Background(), first.ChildID, 10*time.Second)
	if err != nil {
		t.Fatalf("retried StopChild(%s): %v", first.ChildID, err)
	}
	if retry.Status != string(delegatestore.PhaseClosed) || retry.Outcome != StopOutcomeClosed {
		t.Fatalf("retried stop = %+v, want the closed answer", retry)
	}
	if seq, resumable, live := pendingStopState(c, first.ChildID); seq != 0 || resumable || live {
		t.Fatalf("first child after retry = seq %d resumable %v live %v, want it cleared", seq, resumable, live)
	}

	events, loadErr := c.store.Load()
	if loadErr != nil {
		t.Fatalf("load the journal: %v", loadErr)
	}
	completed := delegateEventsOfKind(events, first.ChildID, delegatestore.EventDelegateSubtreeStopCompleted)
	if len(completed) != 1 || completed[0].SubtreeStopCompleted.RequestSeq != firstSeq {
		t.Fatalf("first child completions = %+v, want exactly its original fence %d", completed, firstSeq)
	}
}

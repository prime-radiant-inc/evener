package acpdelegate

import (
	"context"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// slowCancelDriver keeps the first generation's run open until the test
// releases it and records each cancel, so a stop's wait can be observed.
type slowCancelDriver struct {
	spawned    chan Child
	cancelSeen chan struct{}
	sent       chan Child
	runRelease chan struct{}
	release    sync.Once
	mu         sync.Mutex
	sends      int
	// spawnEnding is the ending a stopping first generation answers with, so a
	// stop's settlement can be proved against the report its prompt captured.
	spawnEnding Ending
}

func newSlowCancelDriver() *slowCancelDriver {
	return &slowCancelDriver{
		spawned:     make(chan Child, 4),
		cancelSeen:  make(chan struct{}, 4),
		sent:        make(chan Child, 4),
		runRelease:  make(chan struct{}),
		spawnEnding: Ending{Status: OutcomeCancelled, Reason: "parent_interrupt"},
	}
}

func (d *slowCancelDriver) Spawn(ctx context.Context, child Child) (Ending, error) {
	d.spawned <- child
	select {
	case <-d.runRelease:
		return d.spawnEnding, nil
	case <-ctx.Done():
		return Ending{Status: OutcomeFailed, Reason: "unavailable"}, ctx.Err()
	}
}

func (d *slowCancelDriver) Send(context.Context, Child) (Ending, error) {
	d.sent <- Child{}
	d.mu.Lock()
	d.sends++
	d.mu.Unlock()
	return Ending{Status: OutcomeCompleted, Text: "follow-up"}, nil
}

func (d *slowCancelDriver) Cancel(context.Context, string) error {
	select {
	case d.cancelSeen <- struct{}{}:
	default:
	}
	return nil
}

func (d *slowCancelDriver) Close(context.Context, string) error { return nil }

func (d *slowCancelDriver) ReconcileChild(context.Context, Child, bool) (bool, error) {
	return true, nil
}

func (d *slowCancelDriver) CheckAdmission(context.Context, string) (LaunchState, error) {
	return LaunchReady, nil
}

func (d *slowCancelDriver) releaseRun() { d.release.Do(func() { close(d.runRelease) }) }

func (d *slowCancelDriver) sendCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sends
}

// waitSend waits for one dispatched follow-up, which the controller runs in its
// own goroutine.
func (d *slowCancelDriver) waitSend(t *testing.T) {
	t.Helper()
	select {
	case <-d.sent:
	case <-time.After(10 * time.Second):
		t.Fatal("the driver never served the follow-up")
	}
}

// startSlowCancelChild admits one child under the named parent turn and waits
// until its driver call is in flight.
func startSlowCancelChild(t *testing.T, c *Controller, d *slowCancelDriver, requestID, turn string) Receipt {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	receipt, err := c.Start(ctx, StartRequest{
		Harness:      "probe-harness",
		Name:         requestID,
		Brief:        "hold until cancelled",
		RequestID:    requestID,
		ParentTurnID: turn,
	})
	if err != nil {
		t.Fatalf("Start(%q): %v", requestID, err)
	}
	select {
	case <-d.spawned:
	case <-time.After(10 * time.Second):
		t.Fatalf("child %s never started its run", receipt.ChildID)
	}
	waitChildPhase(t, c, receipt.ChildID, delegatestore.PhaseRunning)
	return receipt
}

// stopCallAnswer is one stop call's answer relayed from the goroutine that ran
// it while the test observed the in-flight cancellation.
type stopCallAnswer struct {
	stop RunStop
	err  error
}

// waitStopAnswer waits for one stop call to answer cancel_requested.
func waitStopAnswer(t *testing.T, answer chan stopCallAnswer) {
	t.Helper()
	select {
	case result := <-answer:
		if result.err != nil {
			t.Fatalf("stop answered %v", result.err)
		}
		if result.stop.Status != "cancel_requested" {
			t.Fatalf("stop status = %q, want %q", result.stop.Status, "cancel_requested")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stop never returned after the prompt answered its cancel")
	}
}

// TestStopRunWaitsForCancelledPromptBeforeSettling pins the single-run stop's
// ordering: the run stays open, and a follow-up is refused, until the active
// prompt has answered its cancel; only then does the run settle and the
// follow-up become eligible for the resident child.
func TestStopRunWaitsForCancelledPromptBeforeSettling(t *testing.T) {
	d := newSlowCancelDriver()
	c := newStopTestController(t, d)
	child := startSlowCancelChild(t, c, d, "req-stop-wait", "t_stop")

	answer := make(chan stopCallAnswer, 1)
	go func() {
		stop, err := c.StopRun(context.Background(), StopRequest{
			ChildID: child.ChildID, AfterRun: child.Run, RequestID: "req-stop-wait-stop",
		})
		answer <- stopCallAnswer{stop: stop, err: err}
	}()
	select {
	case <-d.cancelSeen:
	case <-time.After(10 * time.Second):
		t.Fatal("the stop never reached the driver's cancel")
	}
	if !runOpen(c, child.ChildID) {
		t.Fatal("the run settled while its cancellation was still in flight")
	}
	if _, err := c.Send(context.Background(), SendRequest{
		ChildID: child.ChildID, AfterRun: child.Run, Brief: "too early",
		RequestID: "req-stop-wait-send", ParentTurnID: "t_followup",
	}); !isRefusal(err, RefusalChildClosed) {
		t.Fatalf("follow-up during an in-flight stop = %v, want the typed %q refusal", err, RefusalChildClosed)
	}
	if got := d.sendCount(); got != 0 {
		t.Fatalf("the driver served %d follow-ups while the stop was still cancelling the prompt", got)
	}

	d.releaseRun()
	waitStopAnswer(t, answer)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	report, ok := c.Read(ctx, child.Run)
	if !ok || report.Outcome != string(OutcomeCancelled) || report.Reason != "parent_interrupt" {
		t.Fatalf("stopped run = %+v, want cancelled/parent_interrupt", report)
	}
	// A stopped generation-1 run keeps the child resumable: its follow-up is
	// still ahead of it.
	if report.Phase != string(delegatestore.PhaseIdle) || !report.Resumable {
		t.Fatalf("stopped generation-1 run = %+v, want a resumable idle child", report)
	}
	if _, err := c.Send(context.Background(), SendRequest{
		ChildID: child.ChildID, AfterRun: child.Run, Brief: "after the cancel",
		RequestID: "req-stop-wait-send-2", ParentTurnID: "t_followup",
	}); err != nil {
		t.Fatalf("follow-up after the stop settled: %v", err)
	}
	d.waitSend(t)
	if got := d.sendCount(); got != 1 {
		t.Fatalf("driver served %d follow-ups after the stop, want 1", got)
	}
}

// TestInterruptParentTurnWaitsForCancelledPromptBeforeSettling pins the
// interrupt's ordering: the interrupted run stays open, and a follow-up is
// refused, until the active prompt has answered its cancel.
func TestInterruptParentTurnWaitsForCancelledPromptBeforeSettling(t *testing.T) {
	d := newSlowCancelDriver()
	c := newStopTestController(t, d)
	child := startSlowCancelChild(t, c, d, "req-interrupt-wait", "t_interrupt")

	interrupted := make(chan struct{})
	go func() {
		defer close(interrupted)
		c.InterruptParentTurn("t_interrupt")
	}()
	select {
	case <-d.cancelSeen:
	case <-time.After(10 * time.Second):
		t.Fatal("the interrupt never reached the driver's cancel")
	}
	if !runOpen(c, child.ChildID) {
		t.Fatal("the interrupted run settled while its cancellation was still in flight")
	}
	if _, err := c.Send(context.Background(), SendRequest{
		ChildID: child.ChildID, AfterRun: child.Run, Brief: "too early",
		RequestID: "req-interrupt-wait-send", ParentTurnID: "t_followup",
	}); !isRefusal(err, RefusalChildClosed) {
		t.Fatalf("follow-up during an in-flight interrupt = %v, want the typed %q refusal", err, RefusalChildClosed)
	}

	d.releaseRun()
	select {
	case <-interrupted:
	case <-time.After(10 * time.Second):
		t.Fatal("the interrupt never returned after the prompt answered its cancel")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	report, ok := c.Read(ctx, child.Run)
	if !ok || report.Outcome != string(OutcomeCancelled) || report.Reason != "parent_interrupt" {
		t.Fatalf("interrupted run = %+v, want cancelled/parent_interrupt", report)
	}
	if _, err := c.Send(context.Background(), SendRequest{
		ChildID: child.ChildID, AfterRun: child.Run, Brief: "after the interrupt",
		RequestID: "req-interrupt-wait-send-2", ParentTurnID: "t_followup",
	}); err != nil {
		t.Fatalf("follow-up after the interrupt settled: %v", err)
	}
}

// TestInterruptParentTurnSettlesWithCapturedReport pins the report a stopped
// generation keeps: when its prompt answers the cancel with partial work, the
// settlement reports that work instead of the synthetic stop packet.
func TestInterruptParentTurnSettlesWithCapturedReport(t *testing.T) {
	d := newSlowCancelDriver()
	d.spawnEnding = Ending{
		Status:    OutcomeCancelled,
		Reason:    "parent_interrupt",
		Text:      "partial captured work",
		Truncated: true,
	}
	c := newStopTestController(t, d)
	child := startSlowCancelChild(t, c, d, "req-interrupt-report", "t_interrupt_report")

	interrupted := make(chan struct{})
	go func() {
		defer close(interrupted)
		c.InterruptParentTurn("t_interrupt_report")
	}()
	select {
	case <-d.cancelSeen:
	case <-time.After(10 * time.Second):
		t.Fatal("the interrupt never reached the driver's cancel")
	}
	d.releaseRun()
	select {
	case <-interrupted:
	case <-time.After(10 * time.Second):
		t.Fatal("the interrupt never returned after the prompt answered its cancel")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	report, ok := c.Read(ctx, child.Run)
	if !ok || report.Outcome != string(OutcomeCancelled) || report.Reason != "parent_interrupt" {
		t.Fatalf("interrupted run = %+v, want cancelled/parent_interrupt", report)
	}
	if report.Text != "partial captured work" || !report.Truncated {
		t.Fatalf("interrupted run = %+v, want the captured partial report marked truncated", report)
	}
}

// followupStopDriver settles a first generation at once and holds the follow-up
// generation open until its parent stops it. answerCancel selects a vendor that
// answers a cancel with a cancelled ending versus one that never answers, so
// both stop settlement paths are exercised.
type followupStopDriver struct {
	answerCancel bool

	spawned    chan struct{}
	sent       chan struct{}
	cancelSeen chan struct{}
	closed     chan struct{}
	release    chan struct{}
	closeOnce  sync.Once

	mu sync.Mutex
	// resident records whether the driver still holds a vendor session for the
	// child, so a repeated close is a confirmed no-op rather than a teardown.
	resident bool
	sends    int
	closes   int
}

func newFollowupStopDriver(answerCancel bool) *followupStopDriver {
	return &followupStopDriver{
		answerCancel: answerCancel,
		spawned:      make(chan struct{}, 1),
		sent:         make(chan struct{}, 1),
		cancelSeen:   make(chan struct{}, 1),
		closed:       make(chan struct{}),
		release:      make(chan struct{}),
	}
}

func (d *followupStopDriver) Spawn(context.Context, Child) (Ending, error) {
	d.mu.Lock()
	d.resident = true
	d.mu.Unlock()
	d.spawned <- struct{}{}
	return Ending{Status: OutcomeCompleted, Text: "first generation"}, nil
}

func (d *followupStopDriver) Send(ctx context.Context, _ Child) (Ending, error) {
	d.mu.Lock()
	d.resident = true
	d.sends++
	d.mu.Unlock()
	d.sent <- struct{}{}
	select {
	case <-d.cancelSeen:
		if d.answerCancel {
			return Ending{Status: OutcomeCancelled, Reason: "parent_interrupt"}, nil
		}
		// The vendor never answers its cancel; only the owner's close ends it.
		<-d.release
		return Ending{Status: OutcomeFailed, Reason: "unavailable"}, nil
	case <-ctx.Done():
		return Ending{Status: OutcomeFailed, Reason: "unavailable"}, ctx.Err()
	}
}

func (d *followupStopDriver) Cancel(context.Context, string) error {
	select {
	case d.cancelSeen <- struct{}{}:
	default:
	}
	return nil
}

func (d *followupStopDriver) Close(context.Context, string) error {
	d.mu.Lock()
	if d.resident {
		d.closes++
		d.resident = false
	}
	d.mu.Unlock()
	d.closeOnce.Do(func() {
		close(d.closed)
		close(d.release)
	})
	return nil
}

func (d *followupStopDriver) ReconcileChild(context.Context, Child, bool) (bool, error) {
	return true, nil
}

func (d *followupStopDriver) CheckAdmission(context.Context, string) (LaunchState, error) {
	return LaunchReady, nil
}

func (d *followupStopDriver) closeCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closes
}

// startFollowupChild admits one child whose first generation settles at once.
func startFollowupChild(t *testing.T, c *Controller, d *followupStopDriver, requestID string) Receipt {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	receipt, err := c.Start(ctx, StartRequest{
		Harness:      "probe-harness",
		Name:         requestID,
		Brief:        "settle the first generation",
		RequestID:    requestID,
		ParentTurnID: "t_first",
	})
	if err != nil {
		t.Fatalf("Start(%q): %v", requestID, err)
	}
	select {
	case <-d.spawned:
	case <-time.After(10 * time.Second):
		t.Fatalf("child %s never started its first run", receipt.ChildID)
	}
	waitChildPhase(t, c, receipt.ChildID, delegatestore.PhaseIdle)
	return receipt
}

// sendFollowupGeneration admits the child's follow-up and waits until the
// driver is serving it.
func sendFollowupGeneration(t *testing.T, c *Controller, d *followupStopDriver, first Receipt, requestID string) Receipt {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	second, err := c.Send(ctx, SendRequest{
		ChildID:      first.ChildID,
		AfterRun:     first.Run,
		Brief:        "hold the follow-up open",
		RequestID:    requestID,
		ParentTurnID: "t_followup",
	})
	if err != nil {
		t.Fatalf("Send(%q): %v", requestID, err)
	}
	select {
	case <-d.sent:
	case <-time.After(10 * time.Second):
		t.Fatalf("the driver never served child %s's follow-up", second.ChildID)
	}
	return second
}

// waitDriverClosed waits for the driver's first close of the stopped child.
func waitDriverClosed(t *testing.T, d *followupStopDriver) {
	t.Helper()
	select {
	case <-d.closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the spent follow-up child was never closed")
	}
}

// assertFollowupStopClosed pins one stopped generation-2 settlement: the run
// stays cancelled/parent_interrupt, while the child is closed for the spent
// follow-up and a third send refuses followup_limit.
func assertFollowupStopClosed(t *testing.T, c *Controller, childID, run string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	report, ok := c.Read(ctx, run)
	if !ok || report.Outcome != string(OutcomeCancelled) || report.Reason != "parent_interrupt" {
		t.Fatalf("stopped follow-up run = %+v, want cancelled/parent_interrupt", report)
	}
	if report.Phase != string(delegatestore.PhaseClosed) || report.Resumable {
		t.Fatalf("stopped follow-up run = %+v, want a closed non-resumable child", report)
	}
	c.mu.Lock()
	aggregate := c.state[childID]
	c.mu.Unlock()
	if aggregate == nil || aggregate.Resumable || aggregate.NotResumableReason != "followup_limit" {
		t.Fatalf("child %s aggregate = %+v, want a followup_limit closure", childID, aggregate)
	}
	if _, err := c.Send(context.Background(), SendRequest{
		ChildID: childID, AfterRun: run, Brief: "a third generation",
		RequestID: "req-followup-stop-third", ParentTurnID: "t_third",
	}); !isRefusal(err, RefusalFollowupLimit) {
		t.Fatalf("a third send after a stopped follow-up = %v, want the typed %q refusal", err, RefusalFollowupLimit)
	}
}

// TestStopFollowupRunClosesResumability pins the stopped last generation: when
// the vendor answers the cancel, the settlement batch closes the spent
// follow-up, so the journal and delegate_read never report the child as idle
// and resumable while its process is being retired.
func TestStopFollowupRunClosesResumability(t *testing.T) {
	d := newFollowupStopDriver(true)
	c := newStopTestController(t, d)
	first := startFollowupChild(t, c, d, "req-followup-stop")
	second := sendFollowupGeneration(t, c, d, first, "req-followup-stop-send")

	stop, err := c.StopRun(context.Background(), StopRequest{
		ChildID: first.ChildID, AfterRun: second.Run, RequestID: "req-followup-stop-cancel",
	})
	if err != nil {
		t.Fatalf("StopRun: %v", err)
	}
	if stop.Status != "cancel_requested" {
		t.Fatalf("StopRun status = %q, want cancel_requested", stop.Status)
	}
	waitDriverClosed(t, d)
	assertFollowupStopClosed(t, c, first.ChildID, second.Run)
	if closes := d.closeCount(); closes != 1 {
		t.Fatalf("the stopped follow-up child was closed %d times, want once", closes)
	}
}

// TestStopFollowupRunTimeoutClosesResumability pins the same closure when the
// vendor never answers its cancel: the stop's timeout fallback closes the
// process and the settlement still reports the spent follow-up as closed.
func TestStopFollowupRunTimeoutClosesResumability(t *testing.T) {
	d := newFollowupStopDriver(false)
	c := newStopTestController(t, d)
	first := startFollowupChild(t, c, d, "req-followup-timeout")
	second := sendFollowupGeneration(t, c, d, first, "req-followup-timeout-send")

	if _, err := c.StopRun(context.Background(), StopRequest{
		ChildID: first.ChildID, AfterRun: second.Run, RequestID: "req-followup-timeout-cancel",
	}); err != nil {
		t.Fatalf("StopRun: %v", err)
	}
	waitDriverClosed(t, d)
	assertFollowupStopClosed(t, c, first.ChildID, second.Run)
}

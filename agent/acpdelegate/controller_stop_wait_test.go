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
}

func newSlowCancelDriver() *slowCancelDriver {
	return &slowCancelDriver{
		spawned:    make(chan Child, 4),
		cancelSeen: make(chan struct{}, 4),
		sent:       make(chan Child, 4),
		runRelease: make(chan struct{}),
	}
}

func (d *slowCancelDriver) Spawn(ctx context.Context, child Child) (Ending, error) {
	d.spawned <- child
	select {
	case <-d.runRelease:
		return Ending{Status: OutcomeCancelled, Reason: "parent_interrupt"}, nil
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

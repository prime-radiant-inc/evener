package acpdelegate

import (
	"context"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// slowCancelDriver parks the first run until released and records each cancel.
type slowCancelDriver struct {
	driverStub
	spawned    chan Child
	cancelSeen chan struct{}
	sent       chan Child
	runRelease chan struct{}
	release    sync.Once
	mu         sync.Mutex
	sends      int
	// spawnEnding is the ending a stopping first generation answers with.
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
	d.mu.Lock()
	d.sends++
	d.mu.Unlock()
	d.sent <- Child{}
	return Ending{Status: OutcomeCompleted, Text: "follow-up"}, nil
}

func (d *slowCancelDriver) Cancel(context.Context, string) error {
	select {
	case d.cancelSeen <- struct{}{}:
	default:
	}
	return nil
}

func (d *slowCancelDriver) ReconcileChild(context.Context, Child, bool) (bool, error) {
	return true, nil
}

func (d *slowCancelDriver) releaseRun() { d.release.Do(func() { close(d.runRelease) }) }

func (d *slowCancelDriver) sendCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sends
}

// waitSend waits for one follow-up the controller dispatched.
func (d *slowCancelDriver) waitSend(t *testing.T) {
	t.Helper()
	select {
	case <-d.sent:
	case <-time.After(10 * time.Second):
		t.Fatal("the driver never served the follow-up")
	}
}

// startSlowCancelChild admits a child whose run is in flight.
func startSlowCancelChild(t *testing.T, c *Controller, d *slowCancelDriver, requestID, turn string) Receipt {
	t.Helper()
	receipt, err := c.Start(testContext(t), StartRequest{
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

// TestStopWaitsForCancelledPromptBeforeSettling: the run waits for its cancel.
func TestStopWaitsForCancelledPromptBeforeSettling(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, requestID, turn string
		interrupt, captured   bool
	}{
		{"run stop", "req-stop-wait", "t_stop", false, false},
		{"parent interrupt", "req-interrupt-wait", "t_interrupt", true, false},
		{"interrupt settles with the captured report", "req-interrupt-report", "t_interrupt_report", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newSlowCancelDriver()
			if tc.captured {
				d.spawnEnding = Ending{
					Status:    OutcomeCancelled,
					Reason:    "parent_interrupt",
					Text:      "partial captured work",
					Truncated: true,
				}
			}
			c := newStopTestController(t, d)
			child := startSlowCancelChild(t, c, d, tc.requestID, tc.turn)

			type answer struct {
				stop RunStop
				err  error
			}
			triggered := make(chan answer, 1)
			if tc.interrupt {
				go func() {
					c.InterruptParentTurn(tc.turn)
					triggered <- answer{}
				}()
			} else {
				go func() {
					stop, err := c.StopRun(context.Background(), StopRequest{
						ChildID: child.ChildID, AfterRun: child.Run, RequestID: tc.requestID + "-stop",
					})
					triggered <- answer{stop: stop, err: err}
				}()
			}
			select {
			case <-d.cancelSeen:
			case <-time.After(10 * time.Second):
				t.Fatalf("the %s never reached the driver's cancel", tc.name)
			}
			if !runOpen(c, child.ChildID) {
				t.Fatalf("the run settled while the %s was still in flight", tc.name)
			}
			if _, err := c.Send(context.Background(), SendRequest{
				ChildID: child.ChildID, AfterRun: child.Run, Brief: "too early",
				RequestID: tc.requestID + "-send", ParentTurnID: "t_followup",
			}); !isRefusal(err, RefusalChildClosed) {
				t.Fatalf("follow-up during an in-flight %s = %v, want the typed %q refusal", tc.name, err, RefusalChildClosed)
			}
			if got := d.sendCount(); got != 0 {
				t.Fatalf("the driver served %d follow-ups while the %s was cancelling the prompt", got, tc.name)
			}

			d.releaseRun()
			select {
			case result := <-triggered:
				if !tc.interrupt {
					if result.err != nil {
						t.Fatalf("stop answered %v", result.err)
					}
					if result.stop.Status != "cancel_requested" {
						t.Fatalf("stop status = %q, want %q", result.stop.Status, "cancel_requested")
					}
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("the %s never returned after the prompt answered its cancel", tc.name)
			}
			report := readRunReport(t, c, child.Run)
			if report.Outcome != string(OutcomeCancelled) || report.Reason != "parent_interrupt" {
				t.Fatalf("%s run = %+v, want cancelled/parent_interrupt", tc.name, report)
			}
			// A stopped generation-1 run keeps the child resumable.
			if report.Phase != string(delegatestore.PhaseIdle) || !report.Resumable {
				t.Fatalf("%s run = %+v, want a resumable idle child", tc.name, report)
			}
			if tc.captured && (report.Text != "partial captured work" || !report.Truncated) {
				t.Fatalf("%s run = %+v, want the captured partial report marked truncated", tc.name, report)
			}
			if _, err := c.Send(context.Background(), SendRequest{
				ChildID: child.ChildID, AfterRun: child.Run, Brief: "after the " + tc.name,
				RequestID: tc.requestID + "-send-2", ParentTurnID: "t_followup",
			}); err != nil {
				t.Fatalf("follow-up after the %s settled: %v", tc.name, err)
			}
			d.waitSend(t)
			if got := d.sendCount(); got != 1 {
				t.Fatalf("driver served %d follow-ups after the %s, want 1", got, tc.name)
			}
		})
	}
}

// followupStopDriver holds the follow-up open; answerCancel selects the vendor.
type followupStopDriver struct {
	driverStub
	answerCancel bool

	spawned    chan struct{}
	sent       chan struct{}
	cancelSeen chan struct{}
	closed     chan struct{}
	release    chan struct{}
	closeOnce  sync.Once

	mu sync.Mutex
	// resident records whether the driver still holds a vendor session.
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

func (d *followupStopDriver) closeCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closes
}

// startFollowupChild admits one child whose first generation settles at once.
func startFollowupChild(t *testing.T, c *Controller, d *followupStopDriver, requestID string) Receipt {
	t.Helper()
	receipt, err := c.Start(testContext(t), StartRequest{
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

// sendFollowupGeneration admits the follow-up and waits for the driver.
func sendFollowupGeneration(t *testing.T, c *Controller, d *followupStopDriver, first Receipt, requestID string) Receipt {
	t.Helper()
	second, err := c.Send(testContext(t), SendRequest{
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

// assertFollowupStopClosed: the spent follow-up is closed and refuses a third send.
func assertFollowupStopClosed(t *testing.T, c *Controller, childID, run string) {
	t.Helper()
	report := readRunReport(t, c, run)
	if report.Outcome != string(OutcomeCancelled) || report.Reason != "parent_interrupt" {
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

// TestStopFollowupRunClosesResumability: a stopped last generation closes.
func TestStopFollowupRunClosesResumability(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		answerCancel bool
	}{
		{"vendor answers the cancel", true},
		{"vendor never answers the cancel", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newFollowupStopDriver(tc.answerCancel)
			c := newStopTestController(t, d)
			first := startFollowupChild(t, c, d, "req-followup-stop")
			second := sendFollowupGeneration(t, c, d, first, "req-followup-stop-send")

			stop, err := c.StopRun(context.Background(), StopRequest{
				ChildID: first.ChildID, AfterRun: second.Run, RequestID: "req-followup-stop-cancel",
			})
			if err != nil {
				t.Fatalf("StopRun: %v", err)
			}
			if tc.answerCancel {
				if stop.Status != "cancel_requested" {
					t.Fatalf("StopRun status = %q, want cancel_requested", stop.Status)
				}
			}
			waitDriverClosed(t, d)
			assertFollowupStopClosed(t, c, first.ChildID, second.Run)
			if tc.answerCancel {
				if closes := d.closeCount(); closes != 1 {
					t.Fatalf("the stopped follow-up child was closed %d times, want once", closes)
				}
			}
		})
	}
}

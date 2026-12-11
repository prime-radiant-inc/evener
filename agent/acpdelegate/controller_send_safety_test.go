package acpdelegate

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type blockingSpawnDriver struct {
	mu      sync.Mutex
	entered chan struct{}
	release chan struct{}
	closed  []string
}

func (d *blockingSpawnDriver) Spawn(ctx context.Context, child Child) (Ending, error) {
	if child.Name == "idle-first" {
		return Ending{Status: OutcomeCompleted, Text: "done"}, nil
	}
	select {
	case d.entered <- struct{}{}:
	default:
	}
	select {
	case <-d.release:
		return Ending{Status: OutcomeCompleted, Text: "released"}, nil
	case <-ctx.Done():
		return Ending{Status: OutcomeCancelled, Reason: "parent_interrupt"}, nil
	}
}

func (d *blockingSpawnDriver) Send(context.Context, Child) (Ending, error) {
	return Ending{Status: OutcomeCompleted, Text: "gen2"}, nil
}

func (d *blockingSpawnDriver) Cancel(context.Context, string) error { return nil }

func (d *blockingSpawnDriver) Close(_ context.Context, childID string) error {
	d.mu.Lock()
	d.closed = append(d.closed, childID)
	d.mu.Unlock()
	return nil
}

func (d *blockingSpawnDriver) ReconcileChild(context.Context, Child, bool) (bool, error) {
	return true, nil
}

func (d *blockingSpawnDriver) CheckAdmission(context.Context, string) (LaunchState, error) {
	return LaunchReady, nil
}

func newCloseTrackingResumeDriver() *closeTrackingResumeDriver {
	d := &closeTrackingResumeDriver{}
	d.entered = make(chan struct{})
	d.release = make(chan struct{})
	return d
}

type closeTrackingResumeDriver struct {
	resumeGateDriver
	mu     sync.Mutex
	closed []string
}

func (d *closeTrackingResumeDriver) Close(_ context.Context, childID string) error {
	d.mu.Lock()
	d.closed = append(d.closed, childID)
	d.mu.Unlock()
	return nil
}

func (d *closeTrackingResumeDriver) closedCount(childID string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, id := range d.closed {
		if id == childID {
			n++
		}
	}
	return n
}

// TestSendEnforcesConcurrencyLimit pins that delegate_send respects the two
// concurrent running children limit just like delegate_start.
func TestSendEnforcesConcurrencyLimit(t *testing.T) {
	t.Parallel()
	driver := &blockingSpawnDriver{
		entered: make(chan struct{}, 4),
		release: make(chan struct{}),
	}
	c, err := New(controllerOptions(t, driver))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() {
		close(driver.release)
		_ = c.Close()
	}()

	idle, err := c.Start(context.Background(), StartRequest{
		Harness: "probe-harness", Name: "idle-first", Brief: "finish", RequestID: "req-idle", ParentTurnID: "t1",
	})
	if err != nil {
		t.Fatalf("Start idle: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if rep, ok := c.Read(waitCtx, idle.Run); !ok || rep.Outcome == "" {
		t.Fatalf("idle child did not settle: %+v ok=%t", rep, ok)
	}
	for _, id := range []string{"req-run-1", "req-run-2"} {
		if _, err := c.Start(context.Background(), StartRequest{
			Harness: "probe-harness", Name: id, Brief: "hold", RequestID: id, ParentTurnID: "t1",
		}); err != nil {
			t.Fatalf("Start %s: %v", id, err)
		}
		<-driver.entered
	}

	_, err = c.Send(context.Background(), SendRequest{
		ChildID: idle.ChildID, AfterRun: idle.Run, Brief: "third concurrent", RequestID: "req-send-3rd", ParentTurnID: "t1",
	})
	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Code != RefusalConcurrencyLimit {
		t.Fatalf("Send with 2 children running = %v, want %q", err, RefusalConcurrencyLimit)
	}
}

// TestSendReChecksShutdownAndClosesResumedChildOnCommitRefusal pins that if
// shutdown begins while ResumeChild runs outside c.mu, commitSend refuses with
// shutting_down and closes the newly resumed vendor child instead of leaking it.
func TestSendReChecksShutdownAndClosesResumedChildOnCommitRefusal(t *testing.T) {
	t.Parallel()
	base := controllerOptions(t, settledDriver{text: "generation one"})
	first, err := New(base)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	receipt := startProbe(t, first)
	if err := first.Close(); err != nil {
		t.Fatalf("close first: %v", err)
	}

	driver := newCloseTrackingResumeDriver()
	base.Driver = driver
	second, err := New(base)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = second.Close() }()

	errCh := make(chan error, 1)
	go func() {
		_, sendErr := second.Send(context.Background(), SendRequest{
			ChildID: receipt.ChildID, AfterRun: receipt.Run, Brief: "follow up", RequestID: "req-shutdown-race", ParentTurnID: "t2",
		})
		errCh <- sendErr
	}()
	<-driver.entered
	second.BeginShutdown()
	close(driver.release)

	err = <-errCh
	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Code != RefusalShuttingDown {
		t.Fatalf("Send across BeginShutdown = %v, want %q", err, RefusalShuttingDown)
	}
	if got := driver.closedCount(receipt.ChildID); got != 1 {
		t.Fatalf("driver.Close calls for leaked resumed child = %d, want 1", got)
	}
}

// TestSendReChecksInterruptAcrossResume pins that if the parent turn is
// interrupted while ResumeChild runs outside c.mu, commitSend refuses with
// parent_interrupted and closes the newly resumed vendor child.
func TestSendReChecksInterruptAcrossResume(t *testing.T) {
	t.Parallel()
	base := controllerOptions(t, settledDriver{text: "generation one"})
	first, err := New(base)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	receipt := startProbe(t, first)
	if err := first.Close(); err != nil {
		t.Fatalf("close first: %v", err)
	}

	driver := newCloseTrackingResumeDriver()
	base.Driver = driver
	second, err := New(base)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = second.Close() }()

	errCh := make(chan error, 1)
	go func() {
		_, sendErr := second.Send(context.Background(), SendRequest{
			ChildID: receipt.ChildID, AfterRun: receipt.Run, Brief: "follow up", RequestID: "req-interrupt-race", ParentTurnID: "t-int",
		})
		errCh <- sendErr
	}()
	<-driver.entered
	second.InterruptParentTurn("t-int")
	close(driver.release)

	err = <-errCh
	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Code != RefusalParentInterrupted {
		t.Fatalf("Send across InterruptParentTurn = %v, want %q", err, RefusalParentInterrupted)
	}
	if got := driver.closedCount(receipt.ChildID); got != 1 {
		t.Fatalf("driver.Close calls for leaked resumed child = %d, want 1", got)
	}
}

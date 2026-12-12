package acpdelegate

import (
	"context"
	"sync"
	"testing"
	"time"
)

// resumeGateDriver re-establishes a child's session only when the test releases
// it. Every other method settles immediately: the controller's lock scope is
// what this driver exercises.
type resumeGateDriver struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (d *resumeGateDriver) Spawn(context.Context, Child) (Ending, error) {
	return Ending{Status: OutcomeCompleted, Text: "generation one"}, nil
}

func (d *resumeGateDriver) Send(context.Context, Child) (Ending, error) {
	return Ending{Status: OutcomeCompleted, Text: "generation two"}, nil
}

func (d *resumeGateDriver) Cancel(context.Context, string) error { return nil }

func (d *resumeGateDriver) Close(context.Context, string) error { return nil }

func (d *resumeGateDriver) ReconcileChild(context.Context, Child, bool) (bool, error) {
	return false, nil
}

func (d *resumeGateDriver) CheckAdmission(context.Context, string) (LaunchState, error) {
	return LaunchReady, nil
}

func (d *resumeGateDriver) ResumeChild(ctx context.Context, _ Child) (bool, error) {
	d.once.Do(func() { close(d.entered) })
	select {
	case <-d.release:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// TestSendResumeDoesNotHoldTheControllerLock pins resume as a side effect
// outside the controller's critical section: while ResumeChild is blocked, a
// settled run's report and the child manifest must still answer. The controller
// admits the follow-up, resigns the vendor session, and only then commits the
// new generation under the lock.
func TestSendResumeDoesNotHoldTheControllerLock(t *testing.T) {
	base := controllerOptions(t, settledDriver{text: "generation one"})
	first, err := New(base)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	receipt := startProbe(t, first)
	if err := first.Close(); err != nil {
		t.Fatalf("close the first controller: %v", err)
	}

	driver := &resumeGateDriver{entered: make(chan struct{}), release: make(chan struct{})}
	opts := base
	opts.Driver = driver
	controller, err := New(opts)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = controller.Close() }()

	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(driver.release) }) }
	defer release()

	sendDone := make(chan error, 1)
	go func() {
		_, sendErr := controller.Send(context.Background(), SendRequest{
			ChildID:   receipt.ChildID,
			AfterRun:  receipt.Run,
			Brief:     "generation two",
			RequestID: "req-send-resume-lock",
		})
		sendDone <- sendErr
	}()
	select {
	case <-driver.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("Send never reached the resume path for a child from an earlier controller")
	}

	readDone := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = controller.Read(ctx, receipt.Run)
		close(readDone)
	}()
	select {
	case <-readDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Read blocked for 2s while ResumeChild was blocked: Send held the controller lock across resume")
	}

	release()
	select {
	case err := <-sendDone:
		if err != nil {
			t.Fatalf("Send: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Send did not finish after the resume was released")
	}
}

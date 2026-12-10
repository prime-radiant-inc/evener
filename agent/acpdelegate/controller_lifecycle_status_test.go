package acpdelegate

import (
	"context"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delegatestore"
)

// TestTransitionKeepsLifecycleRunningWhileStopping pins the published read
// model's shape: Lifecycle and Status stay in {"idle","running"} exactly as a
// native delegate row does, and the durable phase rides in Phase alone. A
// settling or stopping child is still work in flight; reporting the phase in
// Lifecycle makes every status-mapped client treat it as terminal.
func TestTransitionKeepsLifecycleRunningWhileStopping(t *testing.T) {
	d := newGatedStopDriver()
	transitions := make(chan events.DelegateUpdatedData, 64)
	opts := controllerOptions(t, d)
	opts.OnTransition = func(data events.DelegateUpdatedData) {
		select {
		case transitions <- data:
		default:
		}
	}
	c, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := c.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	})
	t.Cleanup(d.releaseAll)

	child := startGated(t, c, d, "req-lifecycle-stop")
	if stop, err := c.StopChild(context.Background(), child.ChildID, 0); err != nil || stop.Status != string(delegatestore.PhaseStopping) {
		t.Fatalf("StopChild(%s) = %+v with error %v, want the stopping phase", child.ChildID, stop, err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		var stopping *events.DelegateUpdatedData
		for draining := true; draining; {
			select {
			case data := <-transitions:
				if data.DelegateID == child.ChildID && data.Phase == string(delegatestore.PhaseStopping) {
					copied := data
					stopping = &copied
				}
			default:
				draining = false
			}
		}
		if stopping != nil {
			if stopping.Lifecycle != "running" || stopping.Status != "running" {
				t.Fatalf("stopping child published Lifecycle=%q Status=%q, want both %q with Phase %q",
					stopping.Lifecycle, stopping.Status, "running", stopping.Phase)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("child %s never published the stopping transition", child.ChildID)
		}
		time.Sleep(time.Millisecond)
	}
}

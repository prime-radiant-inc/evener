package acpdelegate

import (
	"context"
	"sync"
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

// TestTransitionPublishesTheFoldedProjection pins the pushed frame's revision
// source: a transition carries the delegate journal's folded
// ProjectionRevision and RunStartedAt, the same values delegates/list reads,
// never a controller-local counter or an empty run start.
func TestTransitionPublishesTheFoldedProjection(t *testing.T) {
	d := newGatedStopDriver()
	var mu sync.Mutex
	frames := make(map[string][]events.DelegateUpdatedData)
	opts := controllerOptions(t, d)
	opts.OnTransition = func(data events.DelegateUpdatedData) {
		mu.Lock()
		frames[data.DelegateID] = append(frames[data.DelegateID], data)
		mu.Unlock()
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

	child := startGated(t, c, d, "req-projection")

	// Each committed batch publishes its frames after the whole batch is
	// folded, so the frames a batch added all carry the aggregate revision the
	// journal holds once that batch is durable.
	assertFramesMatchAggregate := func(step string, from int) int {
		t.Helper()
		c.mu.Lock()
		aggregate := c.state[child.ChildID]
		var revision uint64
		var runStartedAt string
		if aggregate != nil {
			revision = aggregate.ProjectionRevision
			if !aggregate.RunStartedAt.IsZero() {
				runStartedAt = aggregate.RunStartedAt.UTC().Format(time.RFC3339Nano)
			}
		}
		c.mu.Unlock()
		if aggregate == nil || runStartedAt == "" {
			t.Fatalf("%s: child %s aggregate carries no run start", step, child.ChildID)
		}
		mu.Lock()
		captured := append([]events.DelegateUpdatedData(nil), frames[child.ChildID]...)
		mu.Unlock()
		if len(captured) == from {
			t.Fatalf("%s: child %s published no new transitions", step, child.ChildID)
		}
		for _, frame := range captured[from:] {
			if frame.ProjectionRevision != revision {
				t.Fatalf("%s: pushed frame revision = %d, want the journal's folded %d", step, frame.ProjectionRevision, revision)
			}
			if frame.RunStartedAt != runStartedAt {
				t.Fatalf("%s: pushed run_started_at = %q, want the journal's %q", step, frame.RunStartedAt, runStartedAt)
			}
		}
		return len(captured)
	}
	seen := assertFramesMatchAggregate("after admission", 0)

	d.releaseRun(child.ChildID)
	waitChildPhase(t, c, child.ChildID, delegatestore.PhaseIdle)
	assertFramesMatchAggregate("after settlement", seen)
}

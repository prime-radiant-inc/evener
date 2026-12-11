package acpdelegate

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestStartRefusesInterruptedParentTurn pins the parent-interrupt latch: a start
// that belongs to an interrupted parent turn refuses parent_interrupted, while a
// start for another live turn still admits. The latch is turn-scoped, not a
// whole-controller fence.
func TestStartRefusesInterruptedParentTurn(t *testing.T) {
	c, err := New(controllerOptions(t, settledDriver{text: "still admitted"}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = c.Close() }()

	interrupter, ok := any(c).(interface{ InterruptParentTurn(string) })
	if !ok {
		t.Fatalf("Controller exposes no parent-turn interrupt latch")
	}
	interrupter.InterruptParentTurn("t_interrupted")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Start(ctx, StartRequest{
		Harness:      "probe-harness",
		Name:         "interrupted",
		Brief:        "belongs to an interrupted turn",
		RequestID:    "req-interrupted-1",
		ParentTurnID: "t_interrupted",
	}); !isRefusal(err, "parent_interrupted") {
		t.Fatalf("Start on an interrupted parent turn = %v, want the typed %q refusal", err, "parent_interrupted")
	}
	startProbe(t, c)
}

// TestStartRefusesOnceShutdownBegins pins the shutdown latch: after the
// controller begins shutting down, a start refuses shutting_down rather than
// admitting work whose teardown is already draining.
func TestStartRefusesOnceShutdownBegins(t *testing.T) {
	c, err := New(controllerOptions(t, settledDriver{text: "never admitted"}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = c.Close() }()

	shutdown, ok := any(c).(interface{ BeginShutdown() })
	if !ok {
		t.Fatalf("Controller exposes no shutdown fence")
	}
	shutdown.BeginShutdown()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Start(ctx, StartRequest{
		Harness:      "probe-harness",
		Name:         "after-shutdown",
		Brief:        "must never be admitted",
		RequestID:    "req-shutdown-1",
		ParentTurnID: "t_probe",
	}); !isRefusal(err, "shutting_down") {
		t.Fatalf("Start after shutdown began = %v, want the typed %q refusal", err, "shutting_down")
	}
}

// isRefusal reports whether err is the named typed delegation refusal.
func isRefusal(err error, code string) bool {
	var refusal *RefusalError
	return errors.As(err, &refusal) && refusal.Code == code
}

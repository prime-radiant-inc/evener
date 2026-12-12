package acpdelegate

import (
	"context"
	"testing"
)

// TestStopRunAnswersCancelRequestedForARunningChild pins the single-run stop's
// wire status: ending a running generation answers cancel_requested, and a
// replayed request id answers the same receipt.
func TestStopRunAnswersCancelRequestedForARunningChild(t *testing.T) {
	driver := newGatedStopDriver()
	c := newStopTestController(t, driver)
	t.Cleanup(driver.releaseAll)
	child := startGated(t, c, driver, "req-stop-run-status")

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

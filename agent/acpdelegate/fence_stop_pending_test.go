package acpdelegate

import (
	"context"
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// TestStopRunRefusesAChildWhosePermanentStopIsPending pins the admission fence
// a permanently stopping child owes the single-run stop verbs: while its
// stopped close is still executing in memory, delegate_stop and
// evener/delegate/stop must answer the typed child_closed refusal instead of
// settling or cancelling the run the permanent stop already owns.
func TestStopRunRefusesAChildWhosePermanentStopIsPending(t *testing.T) {
	driver := newGatedStopDriver()
	c := newStopTestController(t, driver)
	t.Cleanup(driver.releaseAll)
	child := startGated(t, c, driver, "req-stop-pending-run-stop")

	queued, err := c.StopChild(context.Background(), child.ChildID, 0)
	if err != nil {
		t.Fatalf("StopChild(%s): %v", child.ChildID, err)
	}
	if queued.Outcome != StopOutcomeRequested || queued.Status != string(delegatestore.PhaseStopping) {
		t.Fatalf("queued permanent stop = %+v, want the stopping fence", queued)
	}

	_, err = c.StopRun(context.Background(), StopRequest{
		ChildID:   child.ChildID,
		AfterRun:  child.Run,
		RequestID: "req-stop-pending-run-stop-late",
	})
	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Code != RefusalChildClosed {
		t.Fatalf("delegate_stop of a stop-pending child = %v, want the typed %q refusal", err, RefusalChildClosed)
	}
	if _, err := c.StopLatestRun(context.Background(), child.ChildID); !errors.As(err, &refusal) || refusal.Code != RefusalChildClosed {
		t.Fatalf("evener/delegate/stop of a stop-pending child = %v, want the typed %q refusal", err, RefusalChildClosed)
	}

	driver.release(child.ChildID)
	waitChildPhase(t, c, child.ChildID, delegatestore.PhaseClosed)

	readCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	report, ok := c.Read(readCtx, child.Run)
	if !ok {
		t.Fatalf("Read(%q) found no run", child.Run)
	}
	if report.Outcome != string(delegatestore.OutcomeStopped) || report.Reason != delegatestore.ReasonStoppedByParent {
		t.Fatalf("run outcome after the permanent stop = %q/%q, want stopped/stopped_by_parent", report.Outcome, report.Reason)
	}
}

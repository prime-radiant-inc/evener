package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/shelltool"
)

// A background shell whose start cannot be forwarded to its parent is recorded
// as failed with the forward_failed reason and does not stay in the running set.
func TestJobCommitDelayedShellForwardFaultRecordsFailedStart(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.parentJobID = "parent"
	want := errors.New("forward fault")
	jm.forward = func(jobstore.Event) error { return want }
	run, err := jm.newDelayedShell(shelltool.Request{Command: "true", Background: true})
	if err != nil {
		t.Fatal(err)
	}

	err = jm.commitDelayedShell(run)
	if !errors.Is(err, errDelayedShellStartForwardFailed) || !errors.Is(err, want) || errors.Is(err, errDelayedShellStartForwardTerminalFailed) {
		t.Fatalf("commitDelayedShell = %v, want the delayed start forward failure wrapping the fault", err)
	}
	recs, _, err := jm.listWithError(jobview.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var got *jobstore.JobRecord
	for _, rec := range recs {
		if rec.JobID == run.rec.JobID {
			got = rec
			break
		}
	}
	if got == nil || got.Status != jobstore.StatusFailed || got.Reason != "forward_failed" {
		t.Fatalf("journaled job = %+v, want failed/forward_failed", got)
	}
	if jm.hasLiveRuns() {
		t.Fatal("job stayed in the running set after its failed start was recorded")
	}
}

// When the failed start cannot be recorded either, the job stays running with
// forwarding disabled so a durable retry can still finish it, and that retry
// ends it as failed without ever forwarding to the parent.
func TestJobCommitDelayedShellDoubleStartFaultLeavesJobForDurableRetry(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.parentJobID = "parent"
	forwardFault := errors.New("forward fault")
	appendFault := errors.New("terminal append fault")
	forwards := 0
	jm.forward = func(jobstore.Event) error { forwards++; return forwardFault }
	realAppend := jm.appendEvent
	failingTerminal := true
	jm.appendEvent = func(e jobstore.Event) error {
		if failingTerminal && e.Kind == jobstore.EventJobFinished {
			return appendFault
		}
		return realAppend(e)
	}
	run, err := jm.newDelayedShell(shelltool.Request{Command: "true", Background: true})
	if err != nil {
		t.Fatal(err)
	}

	err = jm.commitDelayedShell(run)
	if !errors.Is(err, errDelayedShellStartForwardTerminalFailed) || !errors.Is(err, forwardFault) || !errors.Is(err, appendFault) {
		t.Fatalf("commitDelayedShell = %v, want the terminal failure wrapping both faults", err)
	}
	if _, live := jm.jobDone(run.rec.JobID); !live {
		t.Fatal("job left the running set although its failure was never recorded")
	}
	recs, _, err := jm.listWithError(jobview.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var got *jobstore.JobRecord
	for _, rec := range recs {
		if rec.JobID == run.rec.JobID {
			got = rec
			break
		}
	}
	if got == nil || got.Status != jobstore.StatusRunning {
		t.Fatalf("journaled job = %+v, want the start recorded and still running", got)
	}

	failingTerminal = false
	if err := jm.finalize(run.rec.JobID, jobstore.StatusFailed, "forward_failed", nil); err != nil {
		t.Fatalf("durable retry: %v", err)
	}
	recs, _, err = jm.listWithError(jobview.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	for _, rec := range recs {
		if rec.JobID == run.rec.JobID {
			got = rec
			break
		}
	}
	if got.Status != jobstore.StatusFailed || got.Reason != "forward_failed" {
		t.Fatalf("job after retry = %+v, want failed/forward_failed", got)
	}
	if jm.hasLiveRuns() {
		t.Fatal("job stayed running after the durable retry")
	}
	if forwards != 1 {
		t.Fatalf("forward attempts = %d, want only the failed start forward", forwards)
	}
}

// A background shell whose start record cannot be saved is not started: the
// caller sees the save failure, nothing is forwarded, and the job is not left
// running or journaled.
func TestJobCommitDelayedShellStartSaveFaultReportsFailureAndStartsNothing(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.parentJobID = "parent"
	fault := errors.New("start save fault")
	forwards := 0
	jm.forward = func(jobstore.Event) error { forwards++; return nil }
	jm.appendEvent = func(e jobstore.Event) error {
		if e.Kind == jobstore.EventJobStarted {
			return fault
		}
		return nil
	}
	run, err := jm.newDelayedShell(shelltool.Request{Command: "true", Background: true})
	if err != nil {
		t.Fatal(err)
	}

	if err := jm.commitDelayedShell(run); !errors.Is(err, fault) {
		t.Fatalf("commitDelayedShell = %v, want the start save fault", err)
	}
	if forwards != 0 {
		t.Fatalf("forwarded %d events for a start that was never saved", forwards)
	}
	recs, _, err := jm.listWithError(jobview.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var got *jobstore.JobRecord
	for _, rec := range recs {
		if rec.JobID == run.rec.JobID {
			got = rec
			break
		}
	}
	if got != nil {
		t.Fatalf("journaled %+v for a start that was never saved", got)
	}
}

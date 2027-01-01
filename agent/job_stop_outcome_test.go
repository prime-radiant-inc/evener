package agent

import (
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// A stop that finds the job already ended by something other than the stop
// reports that end as completed_during_stop, whichever terminal status the
// job's own finish recorded.
func TestClassifyStopOutcomeReportsAJobsOwnEndAsCompletedDuringStop(t *testing.T) {
	t.Parallel()
	for _, status := range []jobstore.Status{
		jobstore.StatusFailed,
		jobstore.StatusStopped,
		jobstore.StatusCommandExitedNonzero,
		jobstore.StatusCommandKilled,
	} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			got := classifyStopOutcome(jobstore.StatusRunning, &jobstore.JobRecord{Status: status})
			if got != "completed_during_stop" {
				t.Fatalf("classifyStopOutcome(running, %s) = %q, want completed_during_stop", status, got)
			}
		})
	}
}

// TestClassifyStopOutcome covers all branches of classifyStopOutcome.
func TestClassifyStopOutcome(t *testing.T) {
	t.Parallel()
	// Previous terminal.
	if got := classifyStopOutcome(jobstore.StatusCompleted, &jobstore.JobRecord{Status: jobstore.StatusCompleted}); got != "already_terminal" {
		t.Fatalf("already terminal: %q", got)
	}
	// Nil record.
	if got := classifyStopOutcome(jobstore.StatusRunning, nil); got != "stop_requested" {
		t.Fatalf("nil rec: %q", got)
	}
	// Non-terminal record.
	if got := classifyStopOutcome(jobstore.StatusRunning, &jobstore.JobRecord{Status: jobstore.StatusRunning}); got != "stop_requested" {
		t.Fatalf("non-terminal: %q", got)
	}
	// Cancelled by request.
	if got := classifyStopOutcome(jobstore.StatusRunning, &jobstore.JobRecord{Status: jobstore.StatusCancelled}); got != "cancelled_by_request" {
		t.Fatalf("cancelled: %q", got)
	}
	// Completed during stop.
	if got := classifyStopOutcome(jobstore.StatusRunning, &jobstore.JobRecord{Status: jobstore.StatusCompleted}); got != "completed_during_stop" {
		t.Fatalf("completed: %q", got)
	}
}

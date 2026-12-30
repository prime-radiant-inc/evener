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

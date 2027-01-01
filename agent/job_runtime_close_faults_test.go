package agent

import (
	"context"
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
)

// Closing the runtime cancels every running job and signals it, and a watch
// teardown that cannot be journaled is reported to the caller rather than
// swallowed.
func TestCloseRuntimeStateCancelsRunningJobsAndReportsTeardownFault(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		fault error
	}{
		{name: "clean"},
		{name: "teardown_fault", fault: errors.New("teardown append fault")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			if tc.fault != nil {
				jm.appendTeardown = func([]watchSendTerminalSnapshot, []watchConfigTerminalSnapshot) error { return tc.fault }
			}
			signals := 0
			run := job.NewRun(&jobstore.JobRecord{JobID: "closing", Status: jobstore.StatusRunning}, nil, func() { signals++ })
			run.CloseDone()
			jm.runs.Put(run)

			err := jm.closeRuntimeState(context.Background())
			if tc.fault == nil && err != nil {
				t.Fatalf("closeRuntimeState = %v, want success", err)
			}
			if tc.fault != nil && !errors.Is(err, tc.fault) {
				t.Fatalf("closeRuntimeState = %v, want the teardown fault", err)
			}
			if run.StopStatus != jobstore.StatusCancelled || run.StopReason != "stopped_by_parent" || signals != 1 {
				t.Fatalf("running job stop = %q/%q after %d signals, want cancelled/stopped_by_parent after 1", run.StopStatus, run.StopReason, signals)
			}
		})
	}
}

// Abandoning the running jobs always releases whoever waits on them and empties
// the running set, and when its watch cleanup cannot be journaled the model is
// told through a watch notice.
func TestAbandonRunningJobsReleasesWaitersAndReportsCleanupFault(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		fault       error
		wantNotices int
	}{
		{name: "clean"},
		{name: "cleanup_fault", fault: errors.New("abandon cleanup fault"), wantNotices: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			var notices []delivery.JobNotification
			jm.enqueue = func(n delivery.JobNotification) { notices = append(notices, n) }
			if tc.fault != nil {
				jm.appendAbandonSnapshots = func([]watchSendTerminalSnapshot) ([]watchSendTerminalSnapshot, error) { return nil, tc.fault }
			}
			var waiters []<-chan struct{}
			for _, id := range []string{"abandoned-a", "abandoned-b"} {
				run := job.NewRun(&jobstore.JobRecord{JobID: id}, nil, nil)
				waiters = append(waiters, run.Done())
				jm.runs.Put(run)
			}

			jm.abandonRunningJobs()

			for i, done := range waiters {
				select {
				case <-done:
				default:
					t.Fatalf("job %d was not released", i)
				}
			}
			if jm.hasLiveRuns() {
				t.Fatal("running set is not empty after abandon, want none")
			}
			if len(notices) != tc.wantNotices || (len(notices) == 1 && !notices[0].IsWatch()) {
				t.Fatalf("notices = %+v, want %d watch notices", notices, tc.wantNotices)
			}
		})
	}
}

package agent

import (
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
)

// A queued job notification no turn has accepted yet is work the drain still
// owes the model, so it counts as outstanding and as a live component even when
// the session owns no running job.
func TestDrainTreatsAQueuedJobNotificationAsOutstandingWork(t *testing.T) {
	t.Parallel()
	s := newSession(t)

	if outstanding, err := s.treeHasOutstandingWorkBesidesOwnJobs(); err != nil || outstanding {
		t.Fatalf("idle session: outstanding = %v, err = %v; want false", outstanding, err)
	}
	if live, err := s.subtreeHasLiveComponent(); err != nil || live {
		t.Fatalf("idle session: live = %v, err = %v; want false", live, err)
	}

	s.enqueueJobNotification(delivery.FromRecord(&jobstore.JobRecord{
		JobID:          "job-queued",
		Type:           jobstore.JobShell,
		OwnerSessionID: s.id,
		Status:         jobstore.StatusCompleted,
		Reason:         "exit_zero",
		TerminalGen:    jobstore.NewTerminalGeneration(),
	}))

	if outstanding, err := s.treeHasOutstandingWorkBesidesOwnJobs(); err != nil || !outstanding {
		t.Fatalf("queued notification: outstanding = %v, err = %v; want true", outstanding, err)
	}
	if live, err := s.subtreeHasLiveComponent(); err != nil || !live {
		t.Fatalf("queued notification: live = %v, err = %v; want true", live, err)
	}
}

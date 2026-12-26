package agent

import "testing"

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

	s.pendingJobNotifsMu.Lock()
	s.pendingJobNotifs = append(s.pendingJobNotifs, jobNotification{
		Kind:   jobNotificationKindTerminal,
		JobID:  "job-queued",
		Status: "completed",
	})
	s.pendingJobNotifsMu.Unlock()

	if outstanding, err := s.treeHasOutstandingWorkBesidesOwnJobs(); err != nil || !outstanding {
		t.Fatalf("queued notification: outstanding = %v, err = %v; want true", outstanding, err)
	}
	if live, err := s.subtreeHasLiveComponent(); err != nil || !live {
		t.Fatalf("queued notification: live = %v, err = %v; want true", live, err)
	}
}

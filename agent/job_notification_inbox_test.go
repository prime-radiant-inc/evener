package agent

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
)

// pendingJobNotifications snapshots the queued notices without draining the
// live inbox: the caller holds pendingJobNotifsMu as it did for the raw
// queue, the copy is what drains, and only the detached slice is cloned.
func pendingJobNotifications(inbox *delivery.Inbox[watchSendSettlement]) []delivery.JobNotification {
	snapshot := *inbox
	return slices.Clone(snapshot.Drain())
}

func inboxQueuedWatchIDs(notifs []delivery.JobNotification) []string {
	ids := make([]string, 0, len(notifs))
	for _, n := range notifs {
		ids = append(ids, n.WatchID)
	}
	return ids
}

// A requeued batch and the queue it rejoins rebuild through one transition:
// every notice in the rebuilt queue is news for its job, so the job_status poll
// evidence recorded for the pending entry after the drain is dropped too, and
// prefolded repeats in the returned batch fold again.
func TestJobNotificationInboxRequeueResetsPollsAndFoldsTheWholeRebuiltQueue(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{}))
	sess.enqueueJobNotification(delivery.JobNotification{Kind: delivery.JobNotificationKindWatch, JobID: "job-pending", WatchID: "timer-pending"})
	sess.jobStatusPolls.repeatsWithoutNews("job-pending", "running")
	sess.jobStatusPolls.repeatsWithoutNews("job-back", "running")
	sess.requeueJobNotifications([]delivery.JobNotification{
		{Kind: delivery.JobNotificationKindWatch, JobID: "job-back", WatchID: "timer-back", Fires: 1},
		{Kind: delivery.JobNotificationKindWatch, JobID: "job-back", WatchID: "timer-back", Fires: 1},
	})
	if sess.jobStatusPolls.repeatsWithoutNews("job-pending", "running") || sess.jobStatusPolls.repeatsWithoutNews("job-back", "running") {
		t.Fatal("a job_status poll after the requeue was refused as a repeat: the requeue did not reset the poll evidence of every notice in the rebuilt queue")
	}
	queued := sess.drainJobNotifications()
	if got := inboxQueuedWatchIDs(queued); !slices.Equal(got, []string{"timer-back", "timer-pending"}) {
		t.Fatalf("rebuilt queue = %v, want the returned ticks folded ahead of the pending entry", got)
	}
	if queued[0].Fires != 2 {
		t.Fatalf("returned timer-back ticks folded to %d fires, want 2", queued[0].Fires)
	}
}

package agent

import (
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

// When a job ends under a watch that never saw its condition, the watch's end
// notice is queued before the job's own terminal notice, so the watcher reads
// why the wait is over and then the outcome.
func TestJobFinishQueuesTheWatchEndNoticeBeforeTheTerminalNotice(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var order []bool
	jm.enqueue = func(n delivery.JobNotification) {
		order = append(order, n.Status == delivery.JobNotificationEventWatch)
	}
	rec, err := jm.createShell(createShellOpts{Command: "go test ./..."})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "never printed"}); err != nil {
		t.Fatal(err)
	}

	code := 1
	if err := jm.finalize(rec.JobID, jobstore.StatusFailed, "exit_nonzero", &code); err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 || !order[0] || order[1] {
		t.Fatalf("queued notices (true = watch) = %v, want the watch end notice and then the terminal notice", order)
	}
}

package agent

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

// newOutputWatchManager returns a job manager whose shell records never launch
// a process: createShell journals the record and opens its output file, and
// the tests append the output they want watched.
func newOutputWatchManager(t *testing.T) *jobManager {
	t.Helper()
	jm := newTestJM(t)
	t.Cleanup(func() {
		jm.abandonRunningJobs()
		_ = jm.close()
	})
	return jm
}

func createJobWithOutput(t *testing.T, jm *jobManager, output string) *jobstore.JobRecord {
	t.Helper()
	rec, err := jm.createShell(createShellOpts{Command: "watch attach fixture"})
	if err != nil {
		t.Fatalf("create fixture shell: %v", err)
	}
	run, _, _ := jm.recordForRead(rec.JobID)
	if run == nil || run.output == nil {
		t.Fatalf("fixture job %q has no running output", rec.JobID)
	}
	if _, err := jm.appendJobOutput(rec.JobID, run.output, []byte(output)); err != nil {
		t.Fatalf("append fixture output: %v", err)
	}
	return rec
}

func countNotificationsMentioning(notifications []delivery.JobNotification, text string) int {
	count := 0
	for _, notification := range notifications {
		if strings.Contains(notification.Reason, text) {
			count++
		}
	}
	return count
}

// Attaching an output_match watch scans the output that already exists and
// fires once for the last match. It does not replay the earlier matches, and
// later output fires the watch again exactly once per new match.
func TestOutputMatchAttachFiresOnceForTheLastExistingMatch(t *testing.T) {
	jm := newOutputWatchManager(t)
	var notifications []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notifications = append(notifications, n) }

	rec := createJobWithOutput(t, jm, "noise\nneedle first\nneedle final\n")
	result, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "needle"})
	if err != nil {
		t.Fatalf("configure attach watch: %v", err)
	}
	if !result.Watching || !result.Fired {
		t.Fatalf("attach result = %+v, want a live watch that fired", result)
	}
	if len(notifications) != 1 || countNotificationsMentioning(notifications, "needle final") != 1 {
		t.Fatalf("attach notifications = %+v, want one notification for the last match", notifications)
	}

	run, _, _ := jm.recordForRead(rec.JobID)
	if _, err := jm.appendJobOutput(rec.JobID, run.output, []byte("needle live\n")); err != nil {
		t.Fatalf("append live output: %v", err)
	}
	if len(notifications) != 2 || countNotificationsMentioning(notifications, "needle live") != 1 {
		t.Fatalf("live notifications = %+v, want exactly one new match", notifications)
	}
}

// An attach-time match on a watch with a send sidecar leaves one pending
// delivery for the caller, carrying the matched output.
func TestOutputMatchAttachWithSendLeavesOnePendingDelivery(t *testing.T) {
	jm := newOutputWatchManager(t)
	rec := createJobWithOutput(t, jm, "before\nneedle sidecar\n")
	result, err := jm.configureWatch(watch.Request{
		Target:      rec.JobID,
		OutputMatch: "needle",
		Send:        &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("configure sidecar attach watch: %v", err)
	}
	if !result.Watching || !result.Fired {
		t.Fatalf("sidecar attach result = %+v, want a live watch that fired", result)
	}
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) != 1 || pending[0].state.Key.ResolvedSendTo != watch.Caller || !strings.Contains(pending[0].state.TriggerReason, "needle sidecar") {
		t.Fatalf("pending deliveries = %+v, want one for the caller carrying the match", pending)
	}
}

// Watching a job that has already finished catches up once from its retained
// output and installs no live watch. With a send sidecar the catch-up leaves
// its delivery pending for the caller.
func TestOutputMatchOnAFinishedJobCatchesUpWithoutInstallingAWatch(t *testing.T) {
	jm := newOutputWatchManager(t)
	var notifications []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notifications = append(notifications, n) }
	rec := createJobWithOutput(t, jm, "terminal needle-done")
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "fixture complete", nil); err != nil {
		t.Fatalf("finalize fixture: %v", err)
	}

	result, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "needle"})
	if err != nil {
		t.Fatalf("configure terminal catch-up: %v", err)
	}
	if result.Watching || !result.TerminalCatchup || !result.Fired || result.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("terminal catch-up result = %+v", result)
	}
	if len(notifications) == 0 || !strings.Contains(notifications[len(notifications)-1].Reason, "terminal needle-done") {
		t.Fatalf("terminal catch-up notifications = %+v, want the matched output", notifications)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("terminal catch-up left %d live watches", jm.watchCount())
	}

	sendResult, err := jm.configureWatch(watch.Request{
		Target:      rec.JobID,
		OutputMatch: "needle",
		Send:        &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("configure terminal sidecar catch-up: %v", err)
	}
	if sendResult.Watching || !sendResult.TerminalCatchup || !sendResult.Fired {
		t.Fatalf("terminal sidecar catch-up result = %+v", sendResult)
	}
	pending := jm.pendingWatchSendDeliveries()
	if len(pending) != 1 || pending[0].state.Key.ResolvedSendTo != watch.Caller {
		t.Fatalf("terminal sidecar pending = %+v, want one delivery for the caller", pending)
	}
}

// A match that is not newline-terminated still fires at attach time. When the
// job later finishes, the terminal flush does not deliver those bytes a second
// time, and the finished job keeps no live watch.
func TestOutputMatchWithoutNewlineFiresAtAttachAndIsNotReplayedAtFinish(t *testing.T) {
	jm := newOutputWatchManager(t)
	var notifications []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notifications = append(notifications, n) }
	rec := createJobWithOutput(t, jm, "unterminated needle flush")

	result, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "needle"})
	if err != nil {
		t.Fatalf("configure watch: %v", err)
	}
	if !result.Watching || !result.Fired {
		t.Fatalf("unterminated attach result = %+v, want a live watch that fired", result)
	}
	if got := countNotificationsMentioning(notifications, "needle flush"); got != 1 {
		t.Fatalf("attach notifications = %+v, want one match", notifications)
	}

	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "fixture complete", nil); err != nil {
		t.Fatalf("finalize fixture: %v", err)
	}
	if got := countNotificationsMentioning(notifications, "needle flush"); got != 1 {
		t.Fatalf("notifications after finish = %+v, want no replay of the match", notifications)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("finished job retained %d live watches", jm.watchCount())
	}
}

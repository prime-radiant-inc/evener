package agent

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
)

// longRunningJobSilenceInterval is the output-silence window that triggers a
// reminder for a background shell job, aligned 5 minutes inside a 1-hour KV
// cache window so both wakes in a silent stretch hit a warm 1-hour cache.
const longRunningJobSilenceInterval = 55 * time.Minute

// longRunningJobMaxRemindersPerStretch bounds how many automatic silence
// reminders fire for a single job during one continuous silent stretch
// (55m, then +55m, then stop until new output arrives or the job exits).
const longRunningJobMaxRemindersPerStretch = 2

const longRunningJobCommandMaxChars = 120

// longRunningJobsReason tags the reminder notification.
const longRunningJobsReason = "long_running_jobs"

func longRunningJobLastOutput(rec *jobstore.JobRecord) time.Time {
	if rec.LastActivity != nil {
		return *rec.LastActivity
	}
	return rec.StartedAt
}

// longRunningJobNextDue returns the instant run next earns a silence reminder,
// or false when run is not an eligible live shell job or has already hit
// longRunningJobMaxRemindersPerStretch for its current silent stretch.
// Callers must hold jm.mu.
func longRunningJobNextDue(run *runningJob) (time.Time, bool) {
	if run == nil || run.rec == nil || run.rec.Type != jobstore.JobShell || run.terminal != nil {
		return time.Time{}, false
	}
	if run.silentRemindersSent >= longRunningJobMaxRemindersPerStretch {
		return time.Time{}, false
	}
	if run.silentRemindersSent == 0 {
		return longRunningJobLastOutput(run.rec).Add(longRunningJobSilenceInterval), true
	}
	return run.lastSilentReminderAt.Add(longRunningJobSilenceInterval), true
}

// armLongRunningReminder reconciles the owner's silence-reminder timer when a
// shell job becomes a background job (explicit background start or promotion),
// so a job still inside its foreground window holds no timer.
func (jm *jobManager) armLongRunningReminder() {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	jm.reconcileLongRunningTimerLocked(jm.now())
}

// reconcileLongRunningTimerLocked schedules jm.longRunningTimer for the
// earliest upcoming silence deadline across live shell jobs, pulling an
// existing timer forward if needed and clearing it once no job remains
// eligible. Callers must hold jm.mu.
func (jm *jobManager) reconcileLongRunningTimerLocked(now time.Time) {
	if jm.closing {
		jm.stopLongRunningReminderLocked()
		return
	}
	var earliest time.Time
	hasEligible := false
	for _, run := range jm.running {
		due, ok := longRunningJobNextDue(run)
		if !ok {
			continue
		}
		if !hasEligible || due.Before(earliest) {
			earliest = due
			hasEligible = true
		}
	}
	if !hasEligible {
		jm.stopLongRunningReminderLocked()
		return
	}
	if jm.longRunningTimer != nil && !earliest.Before(jm.longRunningTimerAt) {
		return
	}
	jm.stopLongRunningReminderLocked()
	delay := max(earliest.Sub(now), 0)
	jm.longRunningTimerGen++
	gen := jm.longRunningTimerGen
	jm.longRunningTimerAt = earliest
	jm.longRunningTimer = jm.reminderClock.AfterFunc(delay, func() {
		jm.fireLongRunningReminder(gen)
	})
}

// stopLongRunningReminderLocked ends the silence-reminder timer. The caller
// holds jm.mu.
func (jm *jobManager) stopLongRunningReminderLocked() {
	jm.longRunningTimerGen++
	if jm.longRunningTimer != nil {
		jm.longRunningTimer.Stop()
		jm.longRunningTimer = nil
	}
	jm.longRunningTimerAt = time.Time{}
}

// fireLongRunningReminder sends the owner ONE notification listing every shell
// job whose silence deadline has arrived, on the same rail a job completion
// uses, so an idle session is woken and an active turn receives it with its
// next model request. Active jobs that keep producing output are skipped and
// push the timer forward lazily with zero wake-ups.
func (jm *jobManager) fireLongRunningReminder(gen uint64) {
	jm.mu.Lock()
	if jm.closing || jm.longRunningTimer == nil || jm.longRunningTimerGen != gen {
		jm.mu.Unlock()
		return
	}
	now := jm.now()
	var due []*jobstore.JobRecord
	var finalJobIDs []string
	for _, run := range jm.running {
		nextDue, ok := longRunningJobNextDue(run)
		if !ok || now.Before(nextDue) {
			continue
		}
		run.silentRemindersSent++
		run.lastSilentReminderAt = now
		rec := *run.rec
		due = append(due, &rec)
		if run.silentRemindersSent >= longRunningJobMaxRemindersPerStretch {
			finalJobIDs = append(finalJobIDs, rec.JobID)
		}
	}
	jm.longRunningTimer = nil
	jm.longRunningTimerAt = time.Time{}
	jm.reconcileLongRunningTimerLocked(now)
	jm.mu.Unlock()

	if len(due) == 0 {
		return
	}
	sort.Strings(finalJobIDs)
	jm.enqueueNotifications([]jobNotification{longRunningJobsNotification(due, finalJobIDs, now, jobstore.NewWatchSendDeliveryID())})
}

// longRunningJobsNotification builds the reminder for one silence-reminder
// fire. deliveryID is that fire's own identity and rides the notice's lineage,
// so deferredWatchAttentionID derives this fire's durable attention identity
// from it: two fires for the same job derive distinct durable attention
// identities, while a retry of the SAME notice keeps the ID it was built with
// and deduplicates against its own row.
func longRunningJobsNotification(jobs []*jobstore.JobRecord, finalJobIDs []string, now time.Time, deliveryID string) jobNotification {
	sort.Slice(jobs, func(i, j int) bool {
		if !jobs[i].StartedAt.Equal(jobs[j].StartedAt) {
			return jobs[i].StartedAt.Before(jobs[j].StartedAt)
		}
		return jobs[i].JobID < jobs[j].JobID
	})
	var b strings.Builder
	fmt.Fprintf(&b, "%d shell job(s) have had no output for over %d minutes and are still running. If one is stuck or unexpected, stop it with job_stop.", len(jobs), int(longRunningJobSilenceInterval.Minutes()))
	for _, rec := range jobs {
		lastOutput := longRunningJobLastOutput(rec)
		command := limitWatchText(strings.Join(strings.Fields(rec.Command), " "), longRunningJobCommandMaxChars)
		fmt.Fprintf(&b, "\n- %s: running %dm, last output %dm ago: %s", rec.JobID, int(now.Sub(rec.StartedAt).Minutes()), int(now.Sub(lastOutput).Minutes()), command)
	}
	n := watchNotification("", longRunningJobsReason)
	n.Note = b.String()
	n.Provenance = provenance.WithMessage(n.Provenance, "", deliveryID)
	n.finalSilenceReminderJobs = finalJobIDs
	return n
}

// isLongRunningJobsReminder reports whether n is the reminder built by
// longRunningJobsNotification. Its identity on the wire is the reason attr.
func (n jobNotification) isLongRunningJobsReminder() bool {
	return n.isWatch() && n.JobID == "" && n.WatchID == "" && n.Reason == longRunningJobsReason
}

// longRunningJobsFinalNotice renders the trailing system notification appended
// when one or more listed jobs just reached longRunningJobMaxRemindersPerStretch
// for their current silent stretch.
func longRunningJobsFinalNotice(jobIDs []string, canWatch bool) string {
	joined := strings.Join(jobIDs, ", ")
	if canWatch {
		return systemNotificationf("This is the final automatic silence reminder for %s unless new output arrives. Exit still wakes you automatically; set a watch or timer with job_watch if you want another check-in.", joined)
	}
	return systemNotificationf("This is the final automatic silence reminder for %s unless new output arrives. Exit still wakes you automatically.", joined)
}

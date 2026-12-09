package agent

import (
	"fmt"
	"maps"
	"slices"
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

// silentReminderSnapshot holds one live shell job's cloned record and final-cap
// state at a reminder tick so replacing an undelivered reminder in
// pendingJobNotifs can preserve still-silent jobs without taking jm.mu.
type silentReminderSnapshot struct {
	rec      *jobstore.JobRecord
	final    bool
	goalHold bool
}

type longRunningReminderState struct {
	at          time.Time
	listed      map[string]silentReminderSnapshot
	stillSilent map[string]silentReminderSnapshot
}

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

// goalHoldJobNextDueLocked returns the instant run next earns a bounded
// check-in while an active goal is parked on this manager, regardless of
// ongoing output. Returns false when no goal is parked or run has exhausted
// its automatic goal-hold wake budget. Callers must hold jm.mu.
func (jm *jobManager) goalHoldJobNextDueLocked(run *runningJob) (time.Time, bool) {
	if !jm.goalHoldActive || run == nil || run.rec == nil || run.rec.Type != jobstore.JobShell || !run.rec.Background || run.terminal != nil {
		return time.Time{}, false
	}
	if run.goalHoldRemindersSent >= longRunningJobMaxRemindersPerStretch {
		return time.Time{}, false
	}
	if run.goalHoldRemindersSent == 0 {
		anchor := jm.goalHoldSince
		if run.rec.StartedAt.After(anchor) {
			anchor = run.rec.StartedAt
		}
		return anchor.Add(longRunningJobSilenceInterval), true
	}
	return run.lastGoalHoldReminderAt.Add(longRunningJobSilenceInterval), true
}

// syncGoalHold mirrors the owning session's parked goal hold into the
// reminder timer using a monotonic epoch so concurrent park/unpark transitions
// outside s.mu cannot reorder.
func (jm *jobManager) syncGoalHold(active bool, epoch uint64) {
	if jm == nil || epoch == 0 {
		return
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if epoch < jm.goalHoldEpoch {
		return
	}
	jm.goalHoldEpoch = epoch
	if jm.goalHoldActive == active {
		return
	}
	now := jm.now()
	jm.goalHoldActive = active
	if active {
		jm.goalHoldSince = now
	} else {
		jm.goalHoldSince = time.Time{}
	}
	jm.reconcileLongRunningTimerLocked(now)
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
// earliest upcoming silence or goal-hold deadline across live shell jobs,
// pulling an existing timer forward if needed and clearing it once no job
// remains eligible. Callers must hold jm.mu.
func (jm *jobManager) reconcileLongRunningTimerLocked(now time.Time) {
	if jm.closing {
		jm.stopLongRunningReminderLocked()
		return
	}
	var earliest time.Time
	for _, run := range jm.running {
		if due, ok := longRunningJobNextDue(run); ok && (earliest.IsZero() || due.Before(earliest)) {
			earliest = due
		}
		if due, ok := jm.goalHoldJobNextDueLocked(run); ok && (earliest.IsZero() || due.Before(earliest)) {
			earliest = due
		}
	}
	if earliest.IsZero() {
		jm.stopLongRunningReminderLocked()
		return
	}
	if jm.longRunningTimer != nil && !earliest.Before(jm.longRunningTimerAt) {
		return
	}
	if jm.longRunningTimer != nil {
		if !jm.longRunningTimer.Stop() {
			// The current timer's callback has already started and is waiting
			// on jm.mu; let it acquire the lock and reconcile from live state.
			return
		}
		jm.longRunningTimer = nil
		jm.longRunningTimerAt = time.Time{}
	}
	delay := max(earliest.Sub(now), 0)
	jm.longRunningTimerAt = earliest
	jm.longRunningTimer = jm.reminderClock.AfterFunc(delay, jm.fireLongRunningReminder)
}

// stopLongRunningReminderLocked ends the silence-reminder timer. The caller
// holds jm.mu.
func (jm *jobManager) stopLongRunningReminderLocked() {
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
func (jm *jobManager) fireLongRunningReminder() {
	jm.mu.Lock()
	if jm.closing {
		jm.mu.Unlock()
		return
	}
	now := jm.now()
	var due []*jobstore.JobRecord
	var finalJobIDs []string
	var goalHoldJobIDs map[string]bool
	var stillSilent map[string]silentReminderSnapshot
	for _, run := range jm.running {
		if run == nil || run.rec == nil || run.rec.Type != jobstore.JobShell || run.terminal != nil {
			continue
		}
		silenceAt, silenceOK := longRunningJobNextDue(run)
		silenceFired := silenceOK && !now.Before(silenceAt)
		goalAt, goalOK := jm.goalHoldJobNextDueLocked(run)
		goalFired := goalOK && !now.Before(goalAt)
		if !silenceFired && !goalFired {
			if run.silentRemindersSent > 0 || (jm.goalHoldActive && run.goalHoldRemindersSent > 0) {
				if stillSilent == nil {
					stillSilent = make(map[string]silentReminderSnapshot)
				}
				stillSilent[run.rec.JobID] = silentReminderSnapshot{
					rec:      run.rec.Clone(),
					final:    run.silentRemindersSent >= longRunningJobMaxRemindersPerStretch || (jm.goalHoldActive && run.goalHoldRemindersSent >= longRunningJobMaxRemindersPerStretch),
					goalHold: run.silentRemindersSent == 0 && jm.goalHoldActive && run.goalHoldRemindersSent > 0,
				}
			}
			continue
		}
		if silenceFired {
			run.silentRemindersSent++
			run.lastSilentReminderAt = now
		}
		if goalFired || (silenceFired && jm.goalHoldActive && run.rec.Background && run.goalHoldRemindersSent < longRunningJobMaxRemindersPerStretch) {
			run.goalHoldRemindersSent++
			run.lastGoalHoldReminderAt = now
		}
		due = append(due, run.rec.Clone())
		if !silenceFired {
			if goalHoldJobIDs == nil {
				goalHoldJobIDs = make(map[string]bool)
			}
			goalHoldJobIDs[run.rec.JobID] = true
		}
		if (silenceFired && run.silentRemindersSent >= longRunningJobMaxRemindersPerStretch) ||
			(jm.goalHoldActive && run.goalHoldRemindersSent >= longRunningJobMaxRemindersPerStretch) {
			finalJobIDs = append(finalJobIDs, run.rec.JobID)
		}
	}
	jm.stopLongRunningReminderLocked()
	jm.reconcileLongRunningTimerLocked(now)
	jm.mu.Unlock()

	if len(due) == 0 {
		return
	}
	slices.Sort(finalJobIDs)
	n := longRunningJobsNotification(due, finalJobIDs, goalHoldJobIDs, now, jobstore.NewWatchSendDeliveryID())
	n.longRunningReminder.stillSilent = stillSilent
	jm.enqueueNotifications([]jobNotification{n})
}

// longRunningJobsNotification builds the reminder for one long-running shell
// reminder fire. deliveryID is that fire's own identity and rides the notice's
// lineage, so deferredWatchAttentionID derives this fire's durable attention
// identity from it: two fires for the same job derive distinct durable
// attention identities, while a retry of the SAME notice keeps the ID it was
// built with and deduplicates against its own row.
func longRunningJobsNotification(jobs []*jobstore.JobRecord, finalJobIDs []string, goalHoldJobIDs map[string]bool, now time.Time, deliveryID string) jobNotification {
	sort.Slice(jobs, func(i, j int) bool {
		if !jobs[i].StartedAt.Equal(jobs[j].StartedAt) {
			return jobs[i].StartedAt.Before(jobs[j].StartedAt)
		}
		return jobs[i].JobID < jobs[j].JobID
	})
	var b strings.Builder
	if len(goalHoldJobIDs) > 0 {
		fmt.Fprintf(&b, "%d shell job(s) are still running while an active goal is waiting. If one is stuck or unexpected, stop it with job_stop.", len(jobs))
	} else {
		fmt.Fprintf(&b, "%d shell job(s) have had no output for over %d minutes and are still running. If one is stuck or unexpected, stop it with job_stop.", len(jobs), int(longRunningJobSilenceInterval.Minutes()))
	}
	for _, rec := range jobs {
		lastOutput := longRunningJobLastOutput(rec)
		command := limitWatchText(strings.Join(strings.Fields(rec.Command), " "), longRunningJobCommandMaxChars)
		fmt.Fprintf(&b, "\n- %s: running %dm, last output %dm ago: %s", rec.JobID, int(now.Sub(rec.StartedAt).Minutes()), int(now.Sub(lastOutput).Minutes()), command)
	}
	finalSet := make(map[string]bool, len(finalJobIDs))
	for _, id := range finalJobIDs {
		finalSet[id] = true
	}
	listed := make(map[string]silentReminderSnapshot, len(jobs))
	for _, rec := range jobs {
		listed[rec.JobID] = silentReminderSnapshot{
			rec:      rec,
			final:    finalSet[rec.JobID],
			goalHold: goalHoldJobIDs[rec.JobID],
		}
	}
	n := watchNotification("", longRunningJobsReason)
	n.Note = b.String()
	n.Provenance = provenance.WithMessage(n.Provenance, "", deliveryID)
	n.finalSilenceReminderJobs = finalJobIDs
	n.longRunningReminder = &longRunningReminderState{
		at:     now,
		listed: listed,
	}
	return n
}

// mergeLongRunningJobsReminder folds an undelivered reminder prev into a newer
// reminder next, carrying forward any job from prev that is still running in
// the same silent stretch (using next's live stillSilent snapshot) while
// dropping jobs that finished or emitted output.
func mergeLongRunningJobsReminder(prev, next jobNotification) jobNotification {
	if prev.longRunningReminder == nil || next.longRunningReminder == nil {
		return next
	}
	merged := make(map[string]silentReminderSnapshot, len(next.longRunningReminder.listed)+len(prev.longRunningReminder.listed))
	maps.Copy(merged, next.longRunningReminder.listed)
	for id := range prev.longRunningReminder.listed {
		if _, already := merged[id]; already {
			continue
		}
		if live, ok := next.longRunningReminder.stillSilent[id]; ok {
			merged[id] = live
		}
	}
	if len(merged) == len(next.longRunningReminder.listed) {
		return next
	}
	jobs := make([]*jobstore.JobRecord, 0, len(merged))
	var finalJobIDs []string
	var goalHoldJobIDs map[string]bool
	for id, snap := range merged {
		jobs = append(jobs, snap.rec)
		if snap.final {
			finalJobIDs = append(finalJobIDs, id)
		}
		if snap.goalHold {
			if goalHoldJobIDs == nil {
				goalHoldJobIDs = make(map[string]bool)
			}
			goalHoldJobIDs[id] = true
		}
	}
	slices.Sort(finalJobIDs)
	out := longRunningJobsNotification(jobs, finalJobIDs, goalHoldJobIDs, next.longRunningReminder.at, "")
	out.Provenance = next.Provenance
	out.longRunningReminder.stillSilent = next.longRunningReminder.stillSilent
	return out
}

// refreshLongRunningReminder re-validates a queued long_running_jobs reminder
// against live shell state at delivery time (with pendingJobNotifsMu released),
// dropping jobs that exited or (for silence-only reminders) emitted new output
// since the reminder fired.
func (s *Session) refreshLongRunningReminder(n jobNotification) (jobNotification, bool) {
	jm := s.jobManager
	if jm == nil || n.longRunningReminder == nil {
		return n, true
	}
	jm.mu.Lock()
	now := jm.now()
	var jobs []*jobstore.JobRecord
	var finalJobIDs []string
	var goalHoldJobIDs map[string]bool
	for id, snap := range n.longRunningReminder.listed {
		run := jm.running[id]
		if run == nil || run.rec == nil || run.rec.Type != jobstore.JobShell || run.terminal != nil {
			continue
		}
		if snap.goalHold {
			if !jm.goalHoldActive || run.goalHoldRemindersSent == 0 {
				continue
			}
			if goalHoldJobIDs == nil {
				goalHoldJobIDs = make(map[string]bool)
			}
			goalHoldJobIDs[id] = true
		} else if run.silentRemindersSent == 0 || !longRunningJobLastOutput(run.rec).Equal(longRunningJobLastOutput(snap.rec)) {
			continue
		}
		jobs = append(jobs, run.rec.Clone())
		if (!snap.goalHold && run.silentRemindersSent >= longRunningJobMaxRemindersPerStretch) ||
			(snap.goalHold && run.goalHoldRemindersSent >= longRunningJobMaxRemindersPerStretch) {
			finalJobIDs = append(finalJobIDs, id)
		}
	}
	jm.mu.Unlock()
	if len(jobs) == 0 {
		return jobNotification{}, false
	}
	if len(jobs) == len(n.longRunningReminder.listed) && len(finalJobIDs) == len(n.finalSilenceReminderJobs) {
		return n, true
	}
	slices.Sort(finalJobIDs)
	out := longRunningJobsNotification(jobs, finalJobIDs, goalHoldJobIDs, now, "")
	out.Provenance = n.Provenance
	return out, true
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
	suffix := "."
	if canWatch {
		suffix = "; set a watch with job_watch if you want another check-in."
	}
	return systemNotificationf("This is the final automatic silence reminder for %s unless new output arrives. Exit still wakes you automatically%s", strings.Join(jobIDs, ", "), suffix)
}

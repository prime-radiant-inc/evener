package agent

import (
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
)

// longRunningJobNextDue returns the instant run next earns a silence reminder,
// or false when run is not an eligible live shell job or has already hit
// delivery.LongRunningJobMaxRemindersPerStretch for its current silent stretch.
// Callers must hold jm.mu.
func longRunningJobNextDue(run *runningJob) (time.Time, bool) {
	if run == nil || run.rec == nil || run.rec.Type != jobstore.JobShell || run.terminal != nil {
		return time.Time{}, false
	}
	if run.silentRemindersSent >= delivery.LongRunningJobMaxRemindersPerStretch {
		return time.Time{}, false
	}
	if run.silentRemindersSent == 0 {
		return delivery.LongRunningJobLastOutput(run.rec).Add(delivery.LongRunningJobSilenceInterval), true
	}
	return run.lastSilentReminderAt.Add(delivery.LongRunningJobSilenceInterval), true
}

// goalHoldJobNextDueLocked returns the instant run next earns a bounded
// check-in while an active goal is parked on this manager, regardless of
// ongoing output. Eligibility shares runningShellGuaranteesFutureWakeLocked so
// a shell that cannot hold the goal (for example, one whose silence budget is
// already exhausted) cannot schedule a goal-hold check-in either. Callers must
// hold jm.mu.
func (jm *jobManager) goalHoldJobNextDueLocked(run *runningJob) (time.Time, bool) {
	if !jm.goalHoldActive || run == nil || !job.OwnedShell(run.rec, jm.sessionID) || !runningShellGuaranteesFutureWakeLocked(run) || run.isTransitioningLocked() {
		return time.Time{}, false
	}
	if run.goalHoldRemindersSent == 0 {
		anchor := jm.goalHoldSince
		if run.rec.StartedAt.After(anchor) {
			anchor = run.rec.StartedAt
		}
		return anchor.Add(delivery.LongRunningJobSilenceInterval), true
	}
	return run.lastGoalHoldReminderAt.Add(delivery.LongRunningJobSilenceInterval), true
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
	var stillSilent map[string]delivery.SilentReminderSnapshot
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
					stillSilent = make(map[string]delivery.SilentReminderSnapshot)
				}
				stillSilent[run.rec.JobID] = delivery.SilentReminderSnapshot{
					Rec:      run.rec.Clone(),
					Final:    run.silentRemindersSent >= delivery.LongRunningJobMaxRemindersPerStretch,
					GoalHold: run.silentRemindersSent == 0,
				}
			}
			continue
		}
		if silenceFired {
			run.silentRemindersSent++
			run.lastSilentReminderAt = now
		}
		if goalFired || (silenceFired && jm.goalHoldActive && runningShellGuaranteesFutureWakeLocked(run)) {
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
		if silenceFired && run.silentRemindersSent >= delivery.LongRunningJobMaxRemindersPerStretch {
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
	n := delivery.LongRunningJobsNotification(due, finalJobIDs, goalHoldJobIDs, now, jobstore.NewWatchSendDeliveryID())
	n.LongRunningReminder.StillSilent = stillSilent
	jm.enqueueNotifications([]delivery.JobNotification{n})
}

// refreshLongRunningReminder re-validates a queued long_running_jobs reminder
// against live shell state at delivery time (with pendingJobNotifsMu released),
// dropping jobs that exited or (for silence-only reminders) emitted new output
// since the reminder fired.
func (s *Session) refreshLongRunningReminder(n delivery.JobNotification) (delivery.JobNotification, bool) {
	jm := s.jobManager
	if jm == nil || n.LongRunningReminder == nil {
		return n, true
	}
	jm.mu.Lock()
	now := jm.now()
	var jobs []*jobstore.JobRecord
	var finalJobIDs []string
	var goalHoldJobIDs map[string]bool
	for id, snap := range n.LongRunningReminder.Listed {
		run := jm.running[id]
		if run == nil || run.rec == nil || run.rec.Type != jobstore.JobShell || run.terminal != nil {
			continue
		}
		if snap.GoalHold {
			if !jm.goalHoldActive || run.goalHoldRemindersSent == 0 {
				continue
			}
			if goalHoldJobIDs == nil {
				goalHoldJobIDs = make(map[string]bool)
			}
			goalHoldJobIDs[id] = true
		} else if run.silentRemindersSent == 0 || !delivery.LongRunningJobLastOutput(run.rec).Equal(delivery.LongRunningJobLastOutput(snap.Rec)) {
			continue
		}
		jobs = append(jobs, run.rec.Clone())
		if !snap.GoalHold && run.silentRemindersSent >= delivery.LongRunningJobMaxRemindersPerStretch {
			finalJobIDs = append(finalJobIDs, id)
		}
	}
	jm.mu.Unlock()
	if len(jobs) == 0 {
		return delivery.JobNotification{}, false
	}
	if len(jobs) == len(n.LongRunningReminder.Listed) && len(finalJobIDs) == len(n.FinalSilenceReminderJobs) {
		return n, true
	}
	slices.Sort(finalJobIDs)
	out := delivery.LongRunningJobsNotification(jobs, finalJobIDs, goalHoldJobIDs, now, "")
	out.Provenance = n.Provenance
	return out, true
}

// longRunningJobsFinalNotice renders the trailing system notification appended
// when one or more listed jobs just reached delivery.LongRunningJobMaxRemindersPerStretch
// for their current silent stretch.
func longRunningJobsFinalNotice(jobIDs []string, canWatch bool) string {
	suffix := "."
	if canWatch {
		suffix = "; set a watch with job_watch if you want another check-in."
	}
	return systemNotificationf("This is the final automatic silence reminder for %s unless new output arrives. Exit still wakes you automatically%s", strings.Join(jobIDs, ", "), suffix)
}

package delivery

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/provenance"
)

// WatchTruncatedIndicator closes a clipped watch text.
const WatchTruncatedIndicator = "\n[truncated]"

// LimitWatchText clips s to maxChars runes, ending a clipped value with the
// watch truncated indicator when it fits.
func LimitWatchText(s string, maxChars int) string {
	if maxChars <= 0 || len([]rune(s)) <= maxChars {
		return s
	}
	indicator := WatchTruncatedIndicator
	keep := maxChars - len([]rune(indicator))
	if keep <= 0 {
		return string([]rune(s)[:maxChars])
	}
	return string([]rune(s)[:keep]) + indicator
}

// LongRunningJobSilenceInterval is the output-silence window that triggers a
// reminder for a background shell job, aligned 5 minutes inside a 1-hour KV
// cache window so both wakes in a silent stretch hit a warm 1-hour cache.
const LongRunningJobSilenceInterval = 55 * time.Minute

// LongRunningJobMaxRemindersPerStretch bounds how many automatic silence
// reminders fire for a single job during one continuous silent stretch
// (55m, then +55m, then stop until new output arrives or the job exits).
const LongRunningJobMaxRemindersPerStretch = 2

const longRunningJobCommandMaxChars = 120

// longRunningJobsReason tags the reminder notification.
const longRunningJobsReason = "long_running_jobs"

// SilentReminderSnapshot holds one live shell job's cloned record and final-cap
// state at a reminder tick so replacing an undelivered reminder in the inbox
// queue can preserve still-silent jobs without taking the manager lock.
type SilentReminderSnapshot struct {
	Rec      *jobstore.JobRecord
	Final    bool
	GoalHold bool
}

// longRunningReminderState is the structured job snapshot a long_running_jobs
// reminder carries: when it fired, the jobs it listed and, from the fire that
// replaces it, which listed jobs are still silent.
type longRunningReminderState struct {
	At          time.Time
	Listed      map[string]SilentReminderSnapshot
	StillSilent map[string]SilentReminderSnapshot
}

// LongRunningJobLastOutput is when a job last produced output.
func LongRunningJobLastOutput(rec *jobstore.JobRecord) time.Time {
	if rec.LastActivity != nil {
		return *rec.LastActivity
	}
	return rec.StartedAt
}

// LongRunningJobsNotification builds the reminder for one long-running shell
// reminder fire. deliveryID is that fire's own identity and rides the notice's
// lineage, so deferredWatchAttentionID derives this fire's durable attention
// identity from it: two fires for the same job derive distinct durable
// attention identities, while a retry of the SAME notice keeps the ID it was
// built with and deduplicates against its own row.
func LongRunningJobsNotification(jobs []*jobstore.JobRecord, finalJobIDs []string, goalHoldJobIDs map[string]bool, now time.Time, deliveryID string) JobNotification {
	slices.SortFunc(jobs, jobview.CompareOldestFirst)
	var b strings.Builder
	if len(goalHoldJobIDs) > 0 {
		fmt.Fprintf(&b, "%d shell job(s) are still running while an active goal is waiting. If one is stuck or unexpected, stop it with job_stop.", len(jobs))
	} else {
		fmt.Fprintf(&b, "%d shell job(s) have had no output for over %d minutes and are still running. If one is stuck or unexpected, stop it with job_stop.", len(jobs), int(LongRunningJobSilenceInterval.Minutes()))
	}
	for _, rec := range jobs {
		lastOutput := LongRunningJobLastOutput(rec)
		command := LimitWatchText(strings.Join(strings.Fields(rec.Command), " "), longRunningJobCommandMaxChars)
		fmt.Fprintf(&b, "\n- %s: running %dm, last output %dm ago: %s", rec.JobID, int(now.Sub(rec.StartedAt).Minutes()), int(now.Sub(lastOutput).Minutes()), command)
	}
	finalSet := make(map[string]bool, len(finalJobIDs))
	for _, id := range finalJobIDs {
		finalSet[id] = true
	}
	listed := make(map[string]SilentReminderSnapshot, len(jobs))
	for _, rec := range jobs {
		listed[rec.JobID] = SilentReminderSnapshot{
			Rec:      rec,
			Final:    finalSet[rec.JobID],
			GoalHold: goalHoldJobIDs[rec.JobID],
		}
	}
	n := WatchNotification("", longRunningJobsReason)
	n.Note = b.String()
	n.Provenance = provenance.WithMessage(n.Provenance, "", deliveryID)
	n.FinalSilenceReminderJobs = finalJobIDs
	n.LongRunningReminder = &longRunningReminderState{
		At:     now,
		Listed: listed,
	}
	return n
}

// mergeLongRunningJobsReminder folds an undelivered reminder prev into a newer
// reminder next, carrying forward any job from prev that is still running in
// the same silent stretch (using next's live StillSilent snapshot) while
// dropping jobs that finished or emitted output.
func mergeLongRunningJobsReminder(prev, next JobNotification) JobNotification {
	if prev.LongRunningReminder == nil || next.LongRunningReminder == nil {
		return next
	}
	merged := make(map[string]SilentReminderSnapshot, len(next.LongRunningReminder.Listed)+len(prev.LongRunningReminder.Listed))
	maps.Copy(merged, next.LongRunningReminder.Listed)
	for id := range prev.LongRunningReminder.Listed {
		if _, already := merged[id]; already {
			continue
		}
		if live, ok := next.LongRunningReminder.StillSilent[id]; ok {
			merged[id] = live
		}
	}
	if len(merged) == len(next.LongRunningReminder.Listed) {
		return next
	}
	jobs := make([]*jobstore.JobRecord, 0, len(merged))
	var finalJobIDs []string
	var goalHoldJobIDs map[string]bool
	for id, snap := range merged {
		jobs = append(jobs, snap.Rec)
		if snap.Final {
			finalJobIDs = append(finalJobIDs, id)
		}
		if snap.GoalHold {
			if goalHoldJobIDs == nil {
				goalHoldJobIDs = make(map[string]bool)
			}
			goalHoldJobIDs[id] = true
		}
	}
	slices.Sort(finalJobIDs)
	out := LongRunningJobsNotification(jobs, finalJobIDs, goalHoldJobIDs, next.LongRunningReminder.At, "")
	out.Provenance = next.Provenance
	out.LongRunningReminder.StillSilent = next.LongRunningReminder.StillSilent
	return out
}

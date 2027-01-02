// Package jobview reads stored job records and renders the job views a
// session's activity and output tools present. It reads stored facts and
// optional live snapshots; it never touches a session, and its callers own
// every effect.
package jobview

import (
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/appwire"
)

// ActivityOutcome returns the terminal flag and rollup category for a job.
func ActivityOutcome(status jobstore.Status) (bool, string) {
	// A command that exited nonzero or was signalled is still a FAILURE for the
	// activity rollup, exactly like a machinery failure or an exhausted
	// delegate: attention follows the run, whatever broke it. The declared job
	// machine owns that split.
	return status.IsTerminal(), appwire.JobOutcome(status)
}

// ActivityJob projects a detached row. For a forwarded job, ownerRef names
// the journal holding the copy and OwnerSessionID names the original runner.
func ActivityJob(rec *jobstore.JobRecord, ownerRef string) appwire.JobActivityJob {
	if rec == nil {
		return appwire.JobActivityJob{}
	}
	description := rec.Description
	if description == "" {
		description = rec.Command
	}
	if description == "" {
		description = rec.Task
	}
	terminal, outcome := ActivityOutcome(rec.Status)
	job := appwire.JobActivityJob{
		JobID:          rec.JobID,
		OwnerSessionID: rec.OwnerSessionID,
		OwnerRef:       ownerRef,
		// jobstore.JobTranscriptRef derives the canonical "job:<id>" ref for shell jobs;
		// their records never store one.
		TranscriptRef: jobstore.JobTranscriptRef(rec),
		Type:          string(rec.Type),
		Status:        string(rec.Status),
		Outcome:       outcome,
		Terminal:      terminal,
		Background:    rec.Background,
		HasOutput:     rec.OutputPath != "" || rec.OutputBytes > 0,
		Description:   description,
		Command:       rec.Command,
		Task:          rec.Task,
		Reason:        rec.Reason,
		StartedAt:     rec.StartedAt.UTC().Format(time.RFC3339),
		OutputBytes:   rec.OutputBytes,
	}
	if rec.EndedAt != nil {
		job.EndedAt = rec.EndedAt.UTC().Format(time.RFC3339)
	}
	if rec.LastActivity != nil {
		job.LastOutputAt = rec.LastActivity.UTC().Format(time.RFC3339)
	}
	if rec.ExitCode != nil {
		exit := *rec.ExitCode
		job.ExitCode = &exit
	}
	return job
}

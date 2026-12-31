package jobview

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
)

func TestActivityOutcome(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		status   jobstore.Status
		terminal bool
		outcome  string
	}{
		{status: jobstore.StatusRunning},
		{status: jobstore.StatusFailed, terminal: true, outcome: "failure"},
		{status: jobstore.StatusCommandExitedNonzero, terminal: true, outcome: "failure"},
		{status: jobstore.StatusCommandKilled, terminal: true, outcome: "failure"},
		{status: jobstore.StatusExhausted, terminal: true, outcome: "failure"},
		{status: jobstore.StatusCompleted, terminal: true, outcome: "success"},
		{status: jobstore.StatusCancelled, terminal: true, outcome: "neutral"},
		{status: jobstore.StatusStopped, terminal: true, outcome: "neutral"},
	} {
		terminal, outcome := ActivityOutcome(test.status)
		if terminal != test.terminal || outcome != test.outcome {
			t.Fatalf("activityOutcome(%q) = (%t,%q), want (%t,%q)", test.status, terminal, outcome, test.terminal, test.outcome)
		}
	}
}

func TestProjectActivityJobStampsLastOutputAt(t *testing.T) {
	t.Parallel()
	last := time.Date(2026, 8, 5, 15, 2, 11, 0, time.UTC)
	job := ActivityJob(&jobstore.JobRecord{
		JobID: "job_live", Type: jobstore.JobShell, Status: jobstore.StatusRunning,
		Description: "make test-web", StartedAt: last.Add(-4 * time.Minute), LastActivity: &last,
	}, "ref_root")
	if job.LastOutputAt != "2026-08-05T15:02:11Z" {
		t.Fatalf("LastOutputAt=%q", job.LastOutputAt)
	}
}

func TestProjectActivityJobFields(t *testing.T) {
	t.Parallel()
	started := time.Date(2026, 7, 31, 12, 0, 0, 0, time.FixedZone("offset", 2*60*60))
	ended := started.Add(time.Minute)
	exit := 1
	rec := &jobstore.JobRecord{
		JobID:          "job_1",
		OwnerSessionID: "child",
		Type:           jobstore.JobShell,
		Status:         jobstore.StatusFailed,
		Reason:         "exit_status",
		Description:    "run tests",
		Command:        "go test ./...",
		Background:     true,
		StartedAt:      started,
		EndedAt:        &ended,
		ExitCode:       &exit,
		OutputBytes:    123,
		OutputPath:     "/tmp/out.log",
	}
	got := ActivityJob(rec, "local:child")
	if got.JobID != "job_1" || got.OwnerSessionID != "child" || got.OwnerRef != "local:child" {
		t.Errorf("identity/owner fields: %+v", got)
	}
	if got.Type != "shell" || got.Status != "failed" || !got.Terminal || got.Outcome != "failure" {
		t.Errorf("lifecycle fields: %+v", got)
	}
	if got.Description != "run tests" || got.Command != "go test ./..." || got.Reason != "exit_status" {
		t.Errorf("description fields: %+v", got)
	}
	if !got.Background || !got.HasOutput || got.OutputBytes != 123 || got.ExitCode == nil || *got.ExitCode != 1 {
		t.Errorf("runtime fields: %+v", got)
	}
	if got.StartedAt != started.UTC().Format(time.RFC3339) || got.EndedAt != ended.UTC().Format(time.RFC3339) {
		t.Errorf("timestamps: %+v", got)
	}
}

func TestProjectActivityJob_NilRecord(t *testing.T) {
	t.Parallel()
	job := ActivityJob(nil, "local:root")
	if job.JobID != "" {
		t.Fatalf("nil record job = %+v, want zero", job)
	}
}

func TestProjectActivityJob_DescriptionFallback(t *testing.T) {
	t.Parallel()
	// Description falls back to Command, then Task.
	exit := 1
	rec := &jobstore.JobRecord{
		JobID: "j1", Type: jobstore.JobShell, OwnerSessionID: "root",
		Status: jobstore.StatusCompleted, Command: "make test",
		StartedAt: time.Unix(100, 0).UTC(), ExitCode: &exit,
	}
	job := ActivityJob(rec, "local:root")
	if job.Description != "make test" {
		t.Fatalf("description = %q, want command fallback", job.Description)
	}
	if job.ExitCode == nil || *job.ExitCode != 1 {
		t.Fatalf("exit code = %v", job.ExitCode)
	}
	// Task fallback when no description or command.
	rec2 := &jobstore.JobRecord{JobID: "j2", Task: "build", StartedAt: time.Unix(100, 0).UTC()}
	job2 := ActivityJob(rec2, "local:root")
	if job2.Description != "build" {
		t.Fatalf("description = %q, want task fallback", job2.Description)
	}
}

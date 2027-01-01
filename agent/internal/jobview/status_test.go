package jobview

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// TestDefaultJobPhase covers defaultJobPhase's lifecycle, explicit-phase and
// per-type default branches.
func TestDefaultJobPhase(t *testing.T) {
	t.Parallel()
	// Nil record.
	if got := defaultJobPhase(nil); got != "" {
		t.Fatalf("nil: %q", got)
	}
	// Terminal record.
	if got := defaultJobPhase(&jobstore.JobRecord{Status: jobstore.StatusCompleted, Type: jobstore.JobShell, Phase: "custom"}); got != "" {
		t.Fatalf("terminal: %q", got)
	}
	// Non-terminal with explicit phase.
	if got := defaultJobPhase(&jobstore.JobRecord{Status: jobstore.StatusRunning, Phase: "custom"}); got != "custom" {
		t.Fatalf("explicit phase: %q", got)
	}
	// Non-terminal shell, no phase.
	if got := defaultJobPhase(&jobstore.JobRecord{Status: jobstore.StatusRunning, Type: jobstore.JobShell}); got != "process_running" {
		t.Fatalf("shell no phase: %q", got)
	}
	// Non-terminal, non-shell.
	if got := defaultJobPhase(&jobstore.JobRecord{Status: jobstore.StatusRunning, Type: jobstore.JobType("other")}); got != "" {
		t.Fatalf("non-shell: %q", got)
	}
}

// TestPublicJobKind covers publicJobKind.
func TestPublicJobKind(t *testing.T) {
	t.Parallel()
	if got := publicJobKind(jobstore.JobShell); got != jobKindShell {
		t.Fatalf("shell: %q", got)
	}
}

// TestProjectJobStatus covers ProjectJobStatus for both terminal and
// non-terminal records, including timestamp precedence and omitted values.
func TestProjectJobStatus(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 15, 10, 30, 0, 0, time.UTC)
	started := now.Add(-5 * time.Minute)

	// Terminal record with EndedAt.
	endedAt := now.Add(-1 * time.Minute)
	result := ProjectJobStatus(now, &jobstore.JobRecord{
		JobID:     "job_1",
		Type:      jobstore.JobShell,
		Status:    jobstore.StatusCompleted,
		StartedAt: started,
		EndedAt:   &endedAt,
		Reason:    "exit_zero",
		ExitCode:  new(0),
	})
	if result.JobID != "job_1" || result.Status != "completed" {
		t.Fatalf("terminal result = %+v", result)
	}
	if result.DurationMS == nil || *result.DurationMS != int64(4*60*1000) {
		t.Fatalf("duration = %v, want 4 min", result.DurationMS)
	}
	if result.Phase != "" {
		t.Fatalf("terminal phase should be empty: %q", result.Phase)
	}
	if result.TranscriptRef != "job:job_1" {
		t.Fatalf("transcript ref = %q", result.TranscriptRef)
	}
	if result.RunningForMS != nil || result.QuietForMS != nil {
		t.Fatalf("terminal clocks should be nil: running=%v quiet=%v", result.RunningForMS, result.QuietForMS)
	}
	if result.EndedAt == nil || *result.EndedAt != endedAt.Format(time.RFC3339Nano) {
		t.Fatalf("ended at = %v", result.EndedAt)
	}
	if result.LastEventAt == nil || *result.LastEventAt != endedAt.Format(time.RFC3339Nano) {
		t.Fatalf("terminal last event at = %v", result.LastEventAt)
	}

	// Non-terminal record with LastActivity.
	lastActivity := now.Add(-30 * time.Second)
	result = ProjectJobStatus(now, &jobstore.JobRecord{
		JobID:        "job_2",
		Type:         jobstore.JobShell,
		Status:       jobstore.StatusRunning,
		StartedAt:    started,
		LastActivity: &lastActivity,
	})
	if result.RunningForMS == nil || *result.RunningForMS != int64(5*60*1000) {
		t.Fatalf("running for = %v, want 5 min", result.RunningForMS)
	}
	if result.QuietForMS == nil || *result.QuietForMS != int64(30*1000) {
		t.Fatalf("quiet for = %v, want 30s", result.QuietForMS)
	}
	if result.Phase != "process_running" {
		t.Fatalf("non-terminal shell phase = %q, want process_running", result.Phase)
	}
	if result.EndedAt != nil || result.DurationMS != nil {
		t.Fatalf("running record should omit ended_at and duration_ms: ended=%v duration=%v", result.EndedAt, result.DurationMS)
	}
	if result.LastEventAt == nil || *result.LastEventAt != lastActivity.Format(time.RFC3339Nano) {
		t.Fatalf("running last event at = %v", result.LastEventAt)
	}

	// Non-terminal without LastActivity uses EndedAt for "last".
	result = ProjectJobStatus(now, &jobstore.JobRecord{
		JobID:     "job_3",
		Type:      jobstore.JobShell,
		Status:    jobstore.StatusRunning,
		StartedAt: started,
		EndedAt:   &endedAt,
	})
	if result.QuietForMS == nil {
		t.Fatal("quiet for should not be nil")
	}
	if result.LastEventAt == nil || *result.LastEventAt != endedAt.Format(time.RFC3339Nano) {
		t.Fatalf("ended fallback last event at = %v", result.LastEventAt)
	}

	// Terminal without EndedAt measures duration to now.
	result = ProjectJobStatus(now, &jobstore.JobRecord{
		JobID:     "job_4",
		Type:      jobstore.JobShell,
		Status:    jobstore.StatusCompleted,
		StartedAt: started,
	})
	if result.DurationMS == nil || *result.DurationMS != int64(5*60*1000) {
		t.Fatalf("terminal duration to now = %v, want 5 min", result.DurationMS)
	}
	if result.EndedAt != nil {
		t.Fatalf("missing ended_at should stay nil: %v", result.EndedAt)
	}

	// A live explicit phase takes precedence over the per-type default.
	result = ProjectJobStatus(now, &jobstore.JobRecord{
		JobID:     "job_5",
		Type:      jobstore.JobShell,
		Status:    jobstore.StatusRunning,
		StartedAt: started,
		Phase:     "live_phase",
	})
	if result.Phase != "live_phase" {
		t.Fatalf("live phase = %q, want live_phase", result.Phase)
	}
}

func TestLastActivityProjectionPrefersLiveActivityThenEndedThenStarted(t *testing.T) {
	t.Parallel()
	started := time.Date(2026, 1, 15, 10, 30, 0, 123456789, time.UTC)
	ended := started.Add(time.Second)
	live := started.Add(2 * time.Second)
	now := started.Add(3 * time.Second)
	for _, tc := range []struct {
		name string
		rec  *jobstore.JobRecord
		want string
	}{
		{
			name: "live activity",
			rec:  &jobstore.JobRecord{StartedAt: started, EndedAt: &ended, LastActivity: &live},
			want: live.Format(time.RFC3339Nano),
		},
		{
			name: "ended fallback",
			rec:  &jobstore.JobRecord{StartedAt: started, EndedAt: &ended},
			want: ended.Format(time.RFC3339Nano),
		},
		{
			name: "started fallback",
			rec:  &jobstore.JobRecord{StartedAt: started},
			want: started.Format(time.RFC3339Nano),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ProjectJobStatus(now, tc.rec).LastEventAt
			if got == nil || *got != tc.want {
				t.Fatalf("ProjectJobStatus LastEventAt = %v, want %q", got, tc.want)
			}
		})
	}
}

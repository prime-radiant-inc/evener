package agent

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/schema"
)

// TestCovJobsDir covers jobsDir.
func TestCovJobsDir(t *testing.T) {
	t.Parallel()
	got := jobsDir("/state", "SESS")
	if got != "/state/sessions/SESS" {
		t.Fatalf("jobsDir with stateDir = %q", got)
	}
	got = jobsDir("", "SESS")
	wantFallback := schema.SessionWorkDir("", "SESS")
	if got != wantFallback {
		t.Fatalf("jobsDir without stateDir = %q, want %q", got, wantFallback)
	}
	got = jobsDir("  ", "SESS")
	if got != wantFallback {
		t.Fatalf("jobsDir with whitespace stateDir = %q, want %q", got, wantFallback)
	}
}

// TestCovOutputPathForJob covers outputPathForJob.
func TestCovOutputPathForJob(t *testing.T) {
	t.Parallel()
	jm := &jobManager{dir: "/test"}
	// Record with OutputPath — use that.
	rec := &jobstore.JobRecord{OutputPath: "/custom/path.log"}
	if got := jm.outputPathForJob(rec, "job1"); got != "/custom/path.log" {
		t.Fatalf("got %q", got)
	}
	// Record without OutputPath — construct from dir.
	rec.OutputPath = ""
	got := jm.outputPathForJob(rec, "job1")
	if !strings.HasSuffix(got, "job1.log") {
		t.Fatalf("got %q", got)
	}
	// Nil record.
	got = jm.outputPathForJob(nil, "job2")
	if !strings.HasSuffix(got, "job2.log") {
		t.Fatalf("nil rec got %q", got)
	}
}

// TestCovNoteJobActivity_NilAndEmpty covers noteJobActivity nil/empty guards.
func TestCovNoteJobActivity_NilAndEmpty(t *testing.T) {
	t.Parallel()
	var jm *jobManager
	jm.noteJobActivity("job1", "phase") // nil manager — no panic

	jm = &jobManager{runs: job.NewRegistry(), now: time.Now}
	jm.noteJobActivity("", "phase")            // empty jobID — no panic
	jm.noteJobActivity("  ", "phase")          // whitespace jobID — no panic
	jm.noteJobActivity("nonexistent", "phase") // no running job — no panic

	// With a running job but nil rec.
	nilRec := &job.Run{Rec: &jobstore.JobRecord{JobID: "job1"}}
	jm.runs.Put(nilRec)
	nilRec.Rec = nil
	jm.noteJobActivity("job1", "phase") // nil rec — no panic

	// With a running job and terminal rec — should be no-op.
	rec := &jobstore.JobRecord{JobID: "job2", Status: jobstore.StatusCompleted}
	jm.runs.Put(&job.Run{Rec: rec})
	jm.noteJobActivity("job2", "running")
	if rec.Phase != "" {
		t.Fatalf("phase should not be set on terminal rec, got %q", rec.Phase)
	}

	// With a running job and non-terminal rec — should set phase.
	rec2 := &jobstore.JobRecord{JobID: "job3", Status: jobstore.StatusRunning}
	jm.runs.Put(&job.Run{Rec: rec2})
	jm.noteJobActivity("job3", "working")
	if rec2.Phase != "working" {
		t.Fatalf("phase should be set to 'working', got %q", rec2.Phase)
	}
	if rec2.LastActivity == nil {
		t.Fatal("LastActivity should be set")
	}
}

// TestCovJobListFilterFromArgs covers jobListFilterFromArgs.
func TestCovJobListFilterFromArgs(t *testing.T) {
	t.Parallel()
	// Default filter.
	f, err := jobListFilterFromArgs(map[string]any{})
	if err != nil || f.Limit != defaultJobListLimit || f.Offset != 0 {
		t.Fatalf("default filter = %+v, err = %v", f, err)
	}

	// Custom limit and offset.
	f, err = jobListFilterFromArgs(map[string]any{"limit": 5, "offset": 10})
	if err != nil || f.Limit != 5 || f.Offset != 10 {
		t.Fatalf("custom filter = %+v, err = %v", f, err)
	}

	// Limit exceeding max.
	f, err = jobListFilterFromArgs(map[string]any{"limit": maxJobListLimit + 100})
	if err != nil || f.Limit != maxJobListLimit {
		t.Fatalf("clamped limit = %d, err = %v", f.Limit, err)
	}

	// Limit <= 0 error.
	_, err = jobListFilterFromArgs(map[string]any{"limit": 0})
	if err == nil || !strings.Contains(err.Error(), "limit must be greater than 0") {
		t.Fatalf("expected limit error, got %v", err)
	}
	_, err = jobListFilterFromArgs(map[string]any{"limit": -1})
	if err == nil {
		t.Fatal("expected error for negative limit")
	}

	// Negative offset error.
	_, err = jobListFilterFromArgs(map[string]any{"offset": -1})
	if err == nil || !strings.Contains(err.Error(), "offset must be non-negative") {
		t.Fatalf("expected offset error, got %v", err)
	}

	// Statuses and types.
	f, err = jobListFilterFromArgs(map[string]any{
		"status":              []any{"running", "completed"},
		"type":                []any{"shell"},
		"include_nested":      true,
		"include_descendants": true,
	})
	if err != nil || !reflect.DeepEqual(f.Statuses, []jobstore.Status{jobstore.StatusRunning, jobstore.StatusCompleted}) || !reflect.DeepEqual(f.Types, []jobstore.JobType{jobstore.JobShell}) || !f.IncludeNested || !f.IncludeDescendants {
		t.Fatalf("statuses/types filter = %+v, err = %v", f, err)
	}
}

// TestCovJobListItemActivity covers jobListItemActivity.
func TestCovJobListItemActivity(t *testing.T) {
	t.Parallel()
	// LatestActivitySortAt set — returned directly.
	sortAt := time.Date(2026, 8, 24, 12, 4, 0, 123, time.UTC)
	lastAt := time.Date(2026, 8, 24, 12, 3, 0, 456, time.UTC)
	endedAt := time.Date(2026, 8, 24, 12, 2, 0, 789, time.UTC)
	startedAt := time.Date(2026, 8, 24, 12, 1, 0, 321, time.UTC)
	lastRaw := lastAt.Format(time.RFC3339Nano)
	endedRaw := endedAt.Format(time.RFC3339Nano)
	startedRaw := startedAt.Format(time.RFC3339Nano)
	item := jobListEntry{LatestActivitySortAt: sortAt, LastActivity: &lastRaw, EndedAt: &endedRaw, StartedAt: startedRaw}
	if got := jobListItemActivity(item); !got.Equal(sortAt) {
		t.Fatalf("sort activity = %v, want %v", got, sortAt)
	}

	// Without the explicit sort field, LastActivity wins over both fallbacks.
	item.LatestActivitySortAt = time.Time{}
	if got := jobListItemActivity(item); !got.Equal(lastAt) {
		t.Fatalf("last activity = %v, want %v", got, lastAt)
	}

	// EndedAt wins when LastActivity is absent.
	item.LastActivity = nil
	if got := jobListItemActivity(item); !got.Equal(endedAt) {
		t.Fatalf("ended activity = %v, want %v", got, endedAt)
	}

	// StartedAt is the final timestamp fallback.
	item.EndedAt = nil
	if got := jobListItemActivity(item); !got.Equal(startedAt) {
		t.Fatalf("started activity = %v, want %v", got, startedAt)
	}

	// Nothing set — zero time.
	item = jobListEntry{}
	got := jobListItemActivity(item)
	if !got.IsZero() {
		t.Fatal("should return zero time")
	}

	// Invalid LastActivity falls through to the exact EndedAt value.
	bad := "not-a-time"
	item = jobListEntry{LastActivity: &bad, EndedAt: &endedRaw, StartedAt: startedRaw}
	got = jobListItemActivity(item)
	if !got.Equal(endedAt) {
		t.Fatalf("invalid LastActivity fallback = %v, want %v", got, endedAt)
	}

	// Empty LastActivity also falls through to the exact EndedAt value.
	empty := ""
	item = jobListEntry{LastActivity: &empty, EndedAt: &endedRaw, StartedAt: startedRaw}
	got = jobListItemActivity(item)
	if !got.Equal(endedAt) {
		t.Fatalf("empty LastActivity fallback = %v, want %v", got, endedAt)
	}
}

// TestCovFormatJobStop covers formatJobStop.
func TestCovFormatJobStop(t *testing.T) {
	t.Parallel()
	// Shell job.
	reason := "done"
	got := formatJobStop(jobStopResult{ID: "job1", Type: "shell", Status: "completed", Outcome: "completed_during_stop", Reason: &reason})
	if !strings.Contains(got, "shell") || !strings.Contains(got, "job1") {
		t.Fatalf("shell stop = %q", got)
	}
	// Status is its own field; the delimiters stop the outcome substring
	// "completed_during_stop" from satisfying it.
	if !strings.Contains(got, " · completed · ") {
		t.Fatalf("shell stop status = %q", got)
	}
	if !strings.Contains(got, "completed_during_stop") {
		t.Fatalf("shell stop outcome = %q", got)
	}
	if !strings.Contains(got, "done") {
		t.Fatalf("shell stop reason = %q", got)
	}

	// Shell job with JobID when ID empty.
	got = formatJobStop(jobStopResult{JobID: "job2", Type: "shell", Status: "stopped", Outcome: "killed"})
	if !strings.Contains(got, "job2") {
		t.Fatalf("jobid fallback = %q", got)
	}

	// Delegate with previous status.
	got = formatJobStop(jobStopResult{ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed", PreviousStatus: "running"})
	if !strings.Contains(got, "was running") {
		t.Fatalf("delegate with prev = %q", got)
	}

	// Delegate with requested by.
	got = formatJobStop(jobStopResult{ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed", RequestedBy: "user"})
	if !strings.Contains(got, "requested by: user") {
		t.Fatalf("delegate requested = %q", got)
	}

	// Delegate resumable yes.
	resumable := true
	got = formatJobStop(jobStopResult{ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed", Resumable: &resumable})
	if !strings.Contains(got, "resumable: yes") {
		t.Fatalf("delegate resumable yes = %q", got)
	}

	// Delegate resumable no.
	resumable = false
	got = formatJobStop(jobStopResult{ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed", Resumable: &resumable, NotResumableReason: "exhausted"})
	if !strings.Contains(got, "resumable: no (exhausted)") {
		t.Fatalf("delegate resumable no = %q", got)
	}

	// Delegate resumable no, no reason.
	got = formatJobStop(jobStopResult{ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed", Resumable: &resumable})
	if !strings.Contains(got, "resumable: no (not resumable)") {
		t.Fatalf("delegate resumable no default = %q", got)
	}

	// Delegate with scratch path.
	got = formatJobStop(jobStopResult{ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed", ScratchPath: "/tmp/scratch"})
	if !strings.Contains(got, "scratch: /tmp/scratch") {
		t.Fatalf("delegate scratch = %q", got)
	}

	// Delegate with worktree.
	got = formatJobStop(jobStopResult{
		ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed",
		Worktree: &delegateWorktreeReport{Path: "/wt", Branch: "br", HeadSHA: "abc", Ahead: 3, Dirty: true},
	})
	if !strings.Contains(got, "worktree:") || !strings.Contains(got, "path=/wt") || !strings.Contains(got, "branch=br") {
		t.Fatalf("delegate worktree = %q", got)
	}

	// Delegate with empty reason pointer.
	emptyReason := ""
	got = formatJobStop(jobStopResult{ID: "dlg1", Type: "delegate", Status: "stopped", Outcome: "killed", Reason: &emptyReason})
	if strings.Contains(got, "·  ·") {
		t.Fatalf("empty reason should not add empty part: %q", got)
	}
}

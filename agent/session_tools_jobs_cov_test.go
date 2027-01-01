package agent

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// TestMarshalBoundedJSON covers marshalBoundedJSON including the error and bounds-exceeded paths.
func TestMarshalBoundedJSON(t *testing.T) {
	t.Parallel()
	// Happy path.
	got, err := marshalBoundedJSON(map[string]any{"ok": true}, 0)
	if err != nil || got == "" {
		t.Fatalf("happy path: got=%q err=%v", got, err)
	}
	// Max chars exceeded.
	_, err = marshalBoundedJSON(map[string]any{"big": "value"}, 5)
	if err == nil {
		t.Fatal("should exceed max chars")
	}
	// Max chars not exceeded.
	got, err = marshalBoundedJSON("short", 100)
	if err != nil || got == "" {
		t.Fatalf("within bounds: got=%q err=%v", got, err)
	}
}

// TestShortTimestamp covers shortTimestamp.
func TestShortTimestamp(t *testing.T) {
	t.Parallel()
	// Empty string.
	if got := shortTimestamp(""); got != "" {
		t.Fatalf("empty: %q", got)
	}
	// Invalid timestamp.
	if got := shortTimestamp("not a timestamp"); got != "" {
		t.Fatalf("invalid: %q", got)
	}
	// Valid timestamp.
	if got := shortTimestamp("2026-01-15T10:30:00Z"); got != "2026-01-15 10:30" {
		t.Fatalf("valid: %q", got)
	}
}

// TestClassifyStopOutcome covers all branches of classifyStopOutcome.
func TestClassifyStopOutcome(t *testing.T) {
	t.Parallel()
	// Previous terminal.
	if got := classifyStopOutcome(jobstore.StatusCompleted, &jobstore.JobRecord{Status: jobstore.StatusCompleted}); got != "already_terminal" {
		t.Fatalf("already terminal: %q", got)
	}
	// Nil record.
	if got := classifyStopOutcome(jobstore.StatusRunning, nil); got != "stop_requested" {
		t.Fatalf("nil rec: %q", got)
	}
	// Non-terminal record.
	if got := classifyStopOutcome(jobstore.StatusRunning, &jobstore.JobRecord{Status: jobstore.StatusRunning}); got != "stop_requested" {
		t.Fatalf("non-terminal: %q", got)
	}
	// Cancelled by request.
	if got := classifyStopOutcome(jobstore.StatusRunning, &jobstore.JobRecord{Status: jobstore.StatusCancelled}); got != "cancelled_by_request" {
		t.Fatalf("cancelled: %q", got)
	}
	// Completed during stop.
	if got := classifyStopOutcome(jobstore.StatusRunning, &jobstore.JobRecord{Status: jobstore.StatusCompleted}); got != "completed_during_stop" {
		t.Fatalf("completed: %q", got)
	}
}

// TestFormatJobList covers formatJobList for various list shapes.
func TestFormatJobList(t *testing.T) {
	t.Parallel()
	// Empty list.
	got := formatJobList(jobListResult{Count: 0}, jobToolResultDefaultMaxChar)
	if !strings.Contains(got, "No jobs") {
		t.Fatalf("empty list: %q", got)
	}

	// List with items.
	cmd := "echo hello"
	reason := "exit_zero"
	exitCode := 0
	resumable := true
	got = formatJobList(jobListResult{
		Count: 2,
		Items: []jobListEntry{
			{
				ID:         "job_1",
				Type:       "shell",
				Status:     "completed",
				StartedAt:  "2026-01-15T10:30:00Z",
				Reason:     &reason,
				ExitCode:   &exitCode,
				Command:    &cmd,
				TotalBytes: 100,
			},
			{
				ID:         "job_2",
				Type:       "delegate",
				Status:     "idle",
				Depth:      1,
				Resumable:  &resumable,
				TotalBytes: 200,
			},
		},
		Total: 2,
	}, jobToolResultDefaultMaxChar)
	if !strings.Contains(got, "job_1") || !strings.Contains(got, "echo hello") {
		t.Fatalf("list with items missing data: %q", got)
	}
	if !strings.Contains(got, "depth=1") {
		t.Fatalf("list missing depth: %q", got)
	}
	if !strings.Contains(got, "resumable") {
		t.Fatalf("list missing resumable: %q", got)
	}
	if !strings.Contains(got, "2 job(s)") {
		t.Fatalf("list missing count: %q", got)
	}

	// With offset/pagination.
	got = formatJobList(jobListResult{
		Count: 2,
		Items: []jobListEntry{
			{ID: "job_3", Type: "shell", Status: "running", TotalBytes: 50},
		},
		Total:  5,
		Offset: 2,
	}, jobToolResultDefaultMaxChar)
	if !strings.Contains(got, "showing 3-3 of 5") {
		t.Fatalf("pagination missing: %q", got)
	}

	// Offset past end.
	got = formatJobList(jobListResult{
		Count:  0,
		Items:  []jobListEntry{},
		Total:  3,
		Offset: 10,
	}, jobToolResultDefaultMaxChar)
	if !strings.Contains(got, "showing none of 3") {
		t.Fatalf("past end missing: %q", got)
	}

	// With turn slots.
	got = formatJobList(jobListResult{
		Count: 1,
		Items: []jobListEntry{
			{ID: "job_1", Type: "shell", Status: "running", TotalBytes: 10},
		},
		TurnSlots: &turnSlotOccupancy{
			InUse:  2,
			Cap:    5,
			Jobs:   3,
			Drives: 1,
		},
	}, jobToolResultDefaultMaxChar)
	if !strings.Contains(got, "turn slots") {
		t.Fatalf("turn slots missing: %q", got)
	}

	// With delegation allowance.
	got = formatJobList(jobListResult{
		Count: 1,
		Items: []jobListEntry{
			{ID: "job_1", Type: "shell", Status: "running", TotalBytes: 10},
		},
		DelegationAllowance: 3,
	}, jobToolResultDefaultMaxChar)
	if !strings.Contains(got, "delegation_allowance: 3") {
		t.Fatalf("delegation allowance missing: %q", got)
	}
}

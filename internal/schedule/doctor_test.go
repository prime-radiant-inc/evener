package schedule

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDoctor_CorruptTOMLSurfacesStuckActiveRuns(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	now := slot.Add(DefaultGrace + time.Hour)

	writeJobFile(t, dir, "corrupt-running", `cron = [unclosed`, slot)
	writeJobFile(t, dir, "corrupt-pending", `cron = [unclosed`, slot)

	store := NewStore(filepath.Join(dir, "state.json"))
	runR := Run{
		RunID: "run_dr", Slot: slot, StartedAt: slot,
		Status: StatusRunning, Ref: "local:sess-dr", SessionID: "sess-dr", TurnID: "turn-dr",
	}
	runP := Run{
		RunID: "run_dp", Slot: slot, Status: StatusPending, Attempt: 1,
	}
	if err := store.Save(State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			"corrupt-running": {LastSlot: slot, ActiveRun: &runR},
			"corrupt-pending": {LastSlot: slot, ActiveRun: &runP},
		},
	}); err != nil {
		t.Fatal(err)
	}

	findings, err := Doctor(context.Background(), DoctorInput{
		SchedulesDir: dir,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}

	hasFinding := func(jobID, cond string) bool {
		for _, f := range findings {
			if f.JobID == jobID && f.Condition == cond {
				return true
			}
		}
		return false
	}

	for _, want := range []struct {
		jobID string
		cond  string
	}{
		{"corrupt-running", ConditionTOMLParseError},
		{"corrupt-running", ConditionRunPastMaxRun},
		{"corrupt-pending", ConditionTOMLParseError},
		{"corrupt-pending", ConditionPendingPastGrace},
	} {
		if !hasFinding(want.jobID, want.cond) {
			t.Errorf("missing finding (%s, %s) in %+v", want.jobID, want.cond, findings)
		}
	}
	if hasFinding("corrupt-running", ConditionOrphanStateEntry) || hasFinding("corrupt-pending", ConditionOrphanStateEntry) {
		t.Errorf("unexpected orphan_state_entry for corrupt TOML files: %+v", findings)
	}
}

func TestDoctor_NextFireUsesLatestCollapsedOccurrenceAndFlagsClaimedPastGrace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Daily at 08:00 UTC with 6h grace.
	// Job A (within_grace): LastSlot = Monday 08:00, now = Wednesday 08:05.
	// Tuesday 08:00 collapses; latest due slot is Wednesday 08:00 (5m old <= 6h grace) -> NO next_fire_past_grace!
	// Job B (past_grace): LastSlot = Monday 08:00, now = Wednesday 15:00.
	// Latest due slot is Wednesday 08:00 (7h old > 6h grace) -> next_fire_past_grace for Wednesday 08:00, summary next_fire = Thursday 08:00!
	// Job C (disabled): enabled = false, LastSlot = Monday 08:00 -> omits next_fire in summary and emits no overdue warning.
	// Job D (claimed_past_grace): ActiveRun StatusClaimed past grace -> emits ConditionPendingPastGrace.
	for _, spec := range []struct {
		id      string
		enabled bool
	}{
		{"within-grace", true},
		{"past-grace", true},
		{"disabled-job", false},
		{"claimed-stuck", true},
	} {
		tomlSrc := fmt.Sprintf("id = %q\nenabled = %t\ncron = \"0 8 * * *\"\ntimezone = \"UTC\"\nsession = \"fresh\"\nmodel = \"anthropic/claude-sonnet-4-5\"\ncwd = \"/srv/repo\"\ngrace = \"6h\"\nprompt = \"hi\"\n", spec.id, spec.enabled)
		if err := os.WriteFile(filepath.Join(dir, spec.id+".toml"), []byte(tomlSrc), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	mon := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	wedMorning := time.Date(2026, 12, 9, 8, 5, 0, 0, time.UTC)
	wedAfternoon := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)

	store := NewStore(filepath.Join(dir, "state.json"))
	claimedRun := Run{RunID: "run_claimed_old", Slot: mon, Status: StatusClaimed, Attempt: 1}
	if err := store.Save(State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			"within-grace":  {LastSlot: mon},
			"past-grace":    {LastSlot: mon},
			"disabled-job":  {LastSlot: mon},
			"claimed-stuck": {LastSlot: mon, ActiveRun: &claimedRun},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Check at Wednesday 08:05 UTC: within-grace must report next_fire = Wed 08:00 and NO overdue warning.
	fMorning, err := Doctor(context.Background(), DoctorInput{
		SchedulesDir: dir,
		Now:          func() time.Time { return wedMorning },
	})
	if err != nil {
		t.Fatalf("Doctor(morning): %v", err)
	}
	var sawWithinSummary, sawDisabledSummary, sawClaimedPastGrace bool
	for _, f := range fMorning {
		if f.JobID == "within-grace" && f.Condition == ConditionNextFirePastGrace {
			t.Fatalf("unexpected next_fire_past_grace for within-grace at Wed 08:05: %+v", f)
		}
		if f.JobID == "within-grace" && f.Condition == ConditionJobSummary {
			sawWithinSummary = true
			if got := f.Detail["next_fire"]; got != "2026-12-09T08:00:00Z" {
				t.Fatalf("within-grace next_fire = %q, want 2026-12-09T08:00:00Z", got)
			}
		}
		if f.JobID == "disabled-job" && f.Condition == ConditionJobSummary {
			sawDisabledSummary = true
			if got := f.Detail["next_fire"]; got != "" {
				t.Fatalf("disabled-job next_fire = %q, want empty", got)
			}
		}
		if f.JobID == "claimed-stuck" && f.Condition == ConditionPendingPastGrace {
			sawClaimedPastGrace = true
		}
	}
	if !sawWithinSummary || !sawDisabledSummary || !sawClaimedPastGrace {
		t.Fatalf("missing expected findings: within=%v disabled=%v claimedPastGrace=%v", sawWithinSummary, sawDisabledSummary, sawClaimedPastGrace)
	}

	// Check at Wednesday 15:00 UTC: past-grace must report overdue for Wed 08:00 and summary next_fire = Thu 08:00.
	fAfternoon, err := Doctor(context.Background(), DoctorInput{
		SchedulesDir: dir,
		Now:          func() time.Time { return wedAfternoon },
	})
	if err != nil {
		t.Fatalf("Doctor(afternoon): %v", err)
	}
	var sawPastOverdue, sawPastNext bool
	for _, f := range fAfternoon {
		if f.JobID == "past-grace" && f.Condition == ConditionNextFirePastGrace {
			sawPastOverdue = true
			if got := f.Detail["next_fire"]; got != "2026-12-09T08:00:00Z" {
				t.Fatalf("past-grace overdue next_fire = %q, want latest missed 2026-12-09T08:00:00Z", got)
			}
		}
		if f.JobID == "past-grace" && f.Condition == ConditionJobSummary {
			sawPastNext = true
			if got := f.Detail["next_fire"]; got != "2026-12-10T08:00:00Z" {
				t.Fatalf("past-grace summary next_fire = %q, want future 2026-12-10T08:00:00Z", got)
			}
		}
	}
	if !sawPastOverdue || !sawPastNext {
		t.Fatalf("missing past-grace findings: overdue=%v next=%v", sawPastOverdue, sawPastNext)
	}
}

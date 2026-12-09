package schedule

import (
	"context"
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

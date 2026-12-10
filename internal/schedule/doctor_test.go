package schedule

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeStateJobs(t *testing.T, dir string, jobs map[string]*JobState) {
	t.Helper()
	store := NewStore(filepath.Join(dir, "state.json"))
	st := emptyState()
	st.Jobs = jobs
	if err := store.Save(st); err != nil {
		t.Fatalf("write state: %v", err)
	}
}

func doctorFindings(t *testing.T, dir string, inspect SessionInspector) []Finding {
	t.Helper()
	findings, err := Doctor(context.Background(), DoctorInput{
		SchedulesDir: dir, Now: func() time.Time { return baseNow }, InspectSession: inspect,
	})
	if err != nil {
		t.Fatalf("doctor: %v", err)
	}
	return findings
}

func findByCondition(findings []Finding, condition, jobID string) *Finding {
	for i := range findings {
		if findings[i].Condition == condition && (jobID == "" || findings[i].JobID == jobID) {
			return &findings[i]
		}
	}
	return nil
}

func writeJob(t *testing.T, dir string, def Definition) {
	t.Helper()
	if err := writeDefinitionFile(filepath.Join(dir, def.ID+".toml"), def); err != nil {
		t.Fatalf("write job: %v", err)
	}
}

func TestDoctorReportsParseErrorsAndSummaries(t *testing.T) {
	dir := t.TempDir()
	def := testDef("job")
	def.Cron = "0 * * * *"
	writeJob(t, dir, def)
	if err := os.WriteFile(filepath.Join(dir, "broken.toml"), []byte("not = ["), 0o600); err != nil {
		t.Fatal(err)
	}
	writeStateJobs(t, dir, map[string]*JobState{"job": {LastSlot: baseNow.Add(-30 * time.Minute)}})
	findings := doctorFindings(t, dir, nil)
	if findByCondition(findings, ConditionTOMLParseError, "broken") == nil {
		t.Fatalf("missing toml_parse_error: %+v", findings)
	}
	summary := findByCondition(findings, ConditionJobSummary, "job")
	if summary == nil || summary.Detail["next_fire"] == "" {
		t.Fatalf("summary = %+v", summary)
	}
}

func TestDoctorReportsStateProblems(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if findByCondition(doctorFindings(t, dir, nil), ConditionStateCorrupt, "") == nil {
		t.Fatal("missing state_corrupt")
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(`{"version":9,"jobs":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mismatch := findByCondition(doctorFindings(t, dir, nil), ConditionStateVersionMismatch, "")
	if mismatch == nil || mismatch.Detail["version"] != "9" {
		t.Fatalf("version mismatch = %+v", mismatch)
	}
}

func TestDoctorReportsFailStreakAndRunProblems(t *testing.T) {
	dir := t.TempDir()
	def := testDef("job")
	def.Cron = "0 * * * *"
	writeJob(t, dir, def)
	writeStateJobs(t, dir, map[string]*JobState{"job": {
		LastSlot:   baseNow.Add(-30 * time.Minute),
		PausedBy:   PausedByFailStreak,
		FailStreak: 5,
		ActiveRun: &Run{
			RunID: "run", Slot: baseNow.Add(-2 * time.Hour), Status: StatusRunning,
			StartedAt: baseNow.Add(-2 * time.Hour), MaxRun: 45 * time.Minute, Grace: time.Hour,
		},
	}})
	findings := doctorFindings(t, dir, nil)
	if findByCondition(findings, ConditionPausedByFailStreak, "job") == nil {
		t.Fatal("missing paused_by_fail_streak")
	}
	if findByCondition(findings, ConditionRunPastMaxRun, "job") == nil {
		t.Fatal("missing run_past_max_run")
	}
}

func TestDoctorReportsPendingPastGrace(t *testing.T) {
	dir := t.TempDir()
	def := testDef("job")
	def.Cron = "0 * * * *"
	writeJob(t, dir, def)
	writeStateJobs(t, dir, map[string]*JobState{"job": {
		LastSlot: baseNow.Add(-30 * time.Minute),
		ActiveRun: &Run{
			RunID: "run", Slot: baseNow.Add(-2 * time.Hour), Status: StatusPending,
			Grace: time.Hour, MaxRun: 45 * time.Minute,
		},
	}})
	if findByCondition(doctorFindings(t, dir, nil), ConditionPendingPastGrace, "job") == nil {
		t.Fatal("missing pending_past_grace")
	}
}

func TestDoctorReportsNextFirePastGrace(t *testing.T) {
	dir := t.TempDir()
	def := testDef("job")
	def.Cron = "0 9 * * *"
	def.Grace = 30 * time.Minute
	writeJob(t, dir, def)
	writeStateJobs(t, dir, map[string]*JobState{"job": {LastSlot: baseNow.Add(-25 * time.Hour)}})
	if findByCondition(doctorFindings(t, dir, nil), ConditionNextFirePastGrace, "job") == nil {
		t.Fatal("missing next_fire_past_grace")
	}
}

func TestDoctorReportsOrphanStateEntry(t *testing.T) {
	dir := t.TempDir()
	writeStateJobs(t, dir, map[string]*JobState{"ghost": {Runs: []Run{{RunID: "r"}}}})
	if findByCondition(doctorFindings(t, dir, nil), ConditionOrphanStateEntry, "ghost") == nil {
		t.Fatal("missing orphan_state_entry")
	}
}

func TestDoctorReportsMissingTargets(t *testing.T) {
	dir := t.TempDir()
	explicit := testDef("explicit")
	explicit.Session = "local:target"
	writeJob(t, dir, explicit)
	sticky := testDef("sticky")
	writeJob(t, dir, sticky)
	writeStateJobs(t, dir, map[string]*JobState{"sticky": {TargetSession: "local:target"}})
	inspect := func(context.Context, string) (SessionInfo, error) { return SessionInfo{Exists: false}, nil }
	findings := doctorFindings(t, dir, inspect)
	if f := findByCondition(findings, ConditionExplicitSessionMissing, "explicit"); f == nil || f.Severity != SeverityFail {
		t.Fatalf("explicit finding = %+v", f)
	}
	if f := findByCondition(findings, ConditionStickySessionGone, "sticky"); f == nil || f.Severity != SeverityWarn {
		t.Fatalf("sticky finding = %+v", f)
	}
}

func TestDoctorReportsUnavailableSessionChecks(t *testing.T) {
	dir := t.TempDir()
	def := testDef("job")
	writeJob(t, dir, def)
	writeStateJobs(t, dir, map[string]*JobState{"job": {TargetSession: "local:target"}})
	if f := findByCondition(doctorFindings(t, dir, nil), ConditionSessionCheckUnavailable, "job"); f == nil || f.Severity != SeverityInfo {
		t.Fatalf("nil inspector finding = %+v", f)
	}
	fail := func(context.Context, string) (SessionInfo, error) { return SessionInfo{}, os.ErrPermission }
	if f := findByCondition(doctorFindings(t, dir, fail), ConditionSessionCheckUnavailable, "job"); f == nil || f.Severity != SeverityWarn {
		t.Fatalf("error inspector finding = %+v", f)
	}
}

func TestDoctorSkipsRemoteTargets(t *testing.T) {
	dir := t.TempDir()
	def := testDef("job")
	def.Session = "remote:target"
	writeJob(t, dir, def)
	inspect := func(context.Context, string) (SessionInfo, error) {
		t.Fatal("remote target should not be inspected")
		return SessionInfo{}, nil
	}
	if f := findByCondition(doctorFindings(t, dir, inspect), ConditionTargetNotCheckableOffline, "job"); f == nil {
		t.Fatal("missing target_not_checkable_offline")
	}
}

func TestDoctorReportsTargetDrift(t *testing.T) {
	dir := t.TempDir()
	def := testDef("job")
	writeJob(t, dir, def)
	writeStateJobs(t, dir, map[string]*JobState{"job": {TargetSession: "local:target"}})
	inspect := func(context.Context, string) (SessionInfo, error) {
		return SessionInfo{Exists: true, HasMeta: true, CWD: "/elsewhere", Model: "other"}, nil
	}
	f := findByCondition(doctorFindings(t, dir, inspect), ConditionTargetDrift, "job")
	if f == nil || f.Detail["cwd"] == "" || f.Detail["model"] == "" {
		t.Fatalf("drift = %+v", f)
	}
}

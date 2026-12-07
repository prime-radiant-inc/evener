package doctor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/schedule"
)

func scheduleFixtureNow() time.Time {
	return time.Date(2026, 12, 7, 18, 0, 0, 0, time.UTC)
}

func writeScheduleTOML(t *testing.T, dir, id, body string, mtime time.Time) string {
	t.Helper()
	path := filepath.Join(dir, id+".toml")
	writeFile(t, path, body)
	if !mtime.IsZero() {
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatalf("chtimes %s: %v", path, err)
		}
	}
	return path
}

func writeScheduleStateJSON(t *testing.T, dir string, raw string) string {
	t.Helper()
	path := filepath.Join(dir, "state.json")
	writeFile(t, path, raw)
	return path
}

func writeScheduleState(t *testing.T, dir string, st schedule.State) string {
	t.Helper()
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		t.Fatalf("marshal schedule state: %v", err)
	}
	return writeScheduleStateJSON(t, dir, string(data)+"\n")
}

func writeLocalSession(t *testing.T, stateRoot, bucketID, sid string, meta schema.SessionMeta, writeTranscript bool) {
	t.Helper()
	bucket := filepath.Join(stateRoot, "evener", "projects", bucketID)
	sessDir := filepath.Join(bucket, "sessions")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatalf("mkdir sessions: %v", err)
	}
	if writeTranscript {
		writeFile(t, filepath.Join(sessDir, sid+".transcript.jsonl"),
			`{"kind":"header","format_version":2,"session_id":"`+sid+`"}`+"\n")
	}
	meta.ID = sid
	if err := schema.SaveSessionMeta(bucket, meta); err != nil {
		t.Fatalf("save session meta: %v", err)
	}
}

func findingsMatching(findings []schedule.Finding, jobID, condition string) []schedule.Finding {
	var out []schedule.Finding
	for _, f := range findings {
		if (jobID == "" || f.JobID == jobID) && f.Condition == condition {
			out = append(out, f)
		}
	}
	return out
}

func requireSingleFinding(t *testing.T, findings []schedule.Finding, jobID, condition string) schedule.Finding {
	t.Helper()
	matched := findingsMatching(findings, jobID, condition)
	if len(matched) != 1 {
		t.Fatalf("findings matching job=%q condition=%q: got %d, want 1; all=%+v", jobID, condition, len(matched), findings)
	}
	return matched[0]
}

func requireNoFinding(t *testing.T, findings []schedule.Finding, jobID, condition string) {
	t.Helper()
	if matched := findingsMatching(findings, jobID, condition); len(matched) != 0 {
		t.Fatalf("unexpected findings matching job=%q condition=%q: %+v", jobID, condition, matched)
	}
}

// TestDoctor_ReportsEverySpecCondition constructs one real on-disk fixture
// directory per scheduled-jobs doctor condition and asserts the structured
// Finding (job id, condition, detail) without matching human-readable prose.
func TestDoctor_ReportsEverySpecCondition(t *testing.T) {
	t.Parallel()

	now := scheduleFixtureNow()
	clock := func() time.Time { return now }
	createdAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	t.Run("job_summary_sticky_fresh_and_explicit", func(t *testing.T) {
		t.Parallel()
		schedDir := t.TempDir()
		stateRoot := t.TempDir()
		stickySID := identifier.MustNewSessionID()
		explicitSID := identifier.MustNewSessionID()

		writeLocalSession(t, stateRoot, "project-alpha-0123456789", stickySID, schema.SessionMeta{
			ProfileID: "anthropic",
			Model:     "claude-sonnet-4.5",
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/alpha"},
			Config:    schema.ConfigSnapshot{Sandbox: "read-only"},
		}, true)
		writeLocalSession(t, stateRoot, "project-alpha-0123456789", explicitSID, schema.SessionMeta{
			ProfileID: "openai",
			Model:     "gpt-5.2",
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/beta"},
			Config:    schema.ConfigSnapshot{Sandbox: "workspace-write"},
		}, true)

		writeScheduleTOML(t, schedDir, "sticky-job", `
id = "sticky-job"
name = "Sticky Job"
enabled = true
cron = "0 20 * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/work/alpha"
prompt = "check status"
sandbox = "read-only"
grace = "6h"
max_run = "45m"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
		writeScheduleTOML(t, schedDir, "fresh-job", `
id = "fresh-job"
enabled = true
cron = "0 21 * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/work/alpha"
prompt = "fresh check"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
		writeScheduleTOML(t, schedDir, "explicit-job", `
id = "explicit-job"
enabled = true
cron = "0 22 * * *"
timezone = "UTC"
session = "local:`+explicitSID+`"
prompt = "explicit check"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)

		lastSlot := time.Date(2026, 12, 6, 20, 0, 0, 0, time.UTC)
		writeScheduleState(t, schedDir, schedule.State{
			Version: schedule.StateVersion,
			Jobs: map[string]*schedule.JobState{
				"sticky-job": {
					LastSlot:      lastSlot,
					TargetSession: "local:" + stickySID,
					Runs: []schedule.Run{{
						RunID:   "run_last01",
						Slot:    lastSlot,
						Status:  schedule.StatusSucceeded,
						EndedAt: lastSlot.Add(2 * time.Minute),
					}},
				},
				"fresh-job": {
					LastSlot: time.Date(2026, 12, 6, 21, 0, 0, 0, time.UTC),
				},
				"explicit-job": {
					LastSlot: time.Date(2026, 12, 6, 22, 0, 0, 0, time.UTC),
				},
			},
		})

		findings, err := Schedules(context.Background(), schedule.DoctorInput{
			SchedulesDir: schedDir,
			StateRoot:    stateRoot,
			Now:          clock,
		})
		if err != nil {
			t.Fatalf("Schedules: %v", err)
		}
		if len(findings) != 3 {
			t.Fatalf("got %d findings, want 3 healthy job summaries only: %+v", len(findings), findings)
		}

		sticky := requireSingleFinding(t, findings, "sticky-job", schedule.ConditionJobSummary)
		if sticky.Detail["target_mode"] != "sticky" {
			t.Errorf("sticky target_mode = %q, want sticky", sticky.Detail["target_mode"])
		}
		if sticky.Detail["target_session"] != "local:"+stickySID {
			t.Errorf("sticky target_session = %q, want %q", sticky.Detail["target_session"], "local:"+stickySID)
		}
		if sticky.Detail["next_fire"] != "2026-12-07T20:00:00Z" {
			t.Errorf("sticky next_fire = %q, want 2026-12-07T20:00:00Z", sticky.Detail["next_fire"])
		}
		if sticky.Detail["last_run_id"] != "run_last01" || sticky.Detail["last_run_status"] != schedule.StatusSucceeded {
			t.Errorf("sticky last_run detail = %+v", sticky.Detail)
		}

		fresh := requireSingleFinding(t, findings, "fresh-job", schedule.ConditionJobSummary)
		if fresh.Detail["target_mode"] != "fresh" {
			t.Errorf("fresh target_mode = %q, want fresh", fresh.Detail["target_mode"])
		}
		if fresh.Detail["next_fire"] != "2026-12-07T21:00:00Z" {
			t.Errorf("fresh next_fire = %q, want 2026-12-07T21:00:00Z", fresh.Detail["next_fire"])
		}

		explicit := requireSingleFinding(t, findings, "explicit-job", schedule.ConditionJobSummary)
		if explicit.Detail["target_mode"] != "explicit" || explicit.Detail["target_session"] != "local:"+explicitSID {
			t.Errorf("explicit target detail = %+v", explicit.Detail)
		}
	})

	t.Run("enabled_next_fire_older_than_grace", func(t *testing.T) {
		t.Parallel()
		schedDir := t.TempDir()
		writeScheduleTOML(t, schedDir, "stale-enabled", `
id = "stale-enabled"
enabled = true
cron = "0 8 * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/work/repo"
prompt = "daily"
grace = "6h"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
		writeScheduleTOML(t, schedDir, "stale-disabled", `
id = "stale-disabled"
enabled = false
cron = "0 8 * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/work/repo"
prompt = "daily disabled"
grace = "6h"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
		staleLast := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
		writeScheduleState(t, schedDir, schedule.State{
			Version: schedule.StateVersion,
			Jobs: map[string]*schedule.JobState{
				"stale-enabled":  {LastSlot: staleLast},
				"stale-disabled": {LastSlot: staleLast},
			},
		})

		findings, err := Schedules(context.Background(), schedule.DoctorInput{
			SchedulesDir: schedDir,
			StateRoot:    t.TempDir(),
			Now:          clock,
		})
		if err != nil {
			t.Fatalf("Schedules: %v", err)
		}
		f := requireSingleFinding(t, findings, "stale-enabled", schedule.ConditionNextFirePastGrace)
		if f.Detail["next_fire"] != "2026-12-07T08:00:00Z" {
			t.Errorf("next_fire = %q, want 2026-12-07T08:00:00Z", f.Detail["next_fire"])
		}
		if f.Detail["grace"] != "6h" {
			t.Errorf("grace = %q, want 6h", f.Detail["grace"])
		}
		requireNoFinding(t, findings, "stale-disabled", schedule.ConditionNextFirePastGrace)
	})

	t.Run("live_run_past_max_run_and_pending_past_grace", func(t *testing.T) {
		t.Parallel()
		schedDir := t.TempDir()
		writeScheduleTOML(t, schedDir, "stuck-running", `
id = "stuck-running"
enabled = true
cron = "0 20 * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/work/repo"
prompt = "long run"
max_run = "30m"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
		writeScheduleTOML(t, schedDir, "stuck-pending", `
id = "stuck-pending"
enabled = true
cron = "0 20 * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/work/repo"
prompt = "busy wait"
grace = "2h"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)

		writeScheduleState(t, schedDir, schedule.State{
			Version: schedule.StateVersion,
			Jobs: map[string]*schedule.JobState{
				"stuck-running": {
					LastSlot: now.Add(-time.Hour),
					ActiveRun: &schedule.Run{
						RunID:     "run_long01",
						Slot:      now.Add(-time.Hour),
						Status:    schedule.StatusRunning,
						StartedAt: now.Add(-45 * time.Minute),
					},
				},
				"stuck-pending": {
					LastSlot: now.Add(-3 * time.Hour),
					ActiveRun: &schedule.Run{
						RunID:  "run_pend01",
						Slot:   now.Add(-3 * time.Hour),
						Status: schedule.StatusPending,
					},
				},
			},
		})

		findings, err := Schedules(context.Background(), schedule.DoctorInput{
			SchedulesDir: schedDir,
			StateRoot:    t.TempDir(),
			Now:          clock,
		})
		if err != nil {
			t.Fatalf("Schedules: %v", err)
		}
		overRun := requireSingleFinding(t, findings, "stuck-running", schedule.ConditionRunPastMaxRun)
		if overRun.Detail["run_id"] != "run_long01" || overRun.Detail["max_run"] != "30m" {
			t.Errorf("run_past_max_run detail = %+v", overRun.Detail)
		}
		overPend := requireSingleFinding(t, findings, "stuck-pending", schedule.ConditionPendingPastGrace)
		if overPend.Detail["run_id"] != "run_pend01" || overPend.Detail["grace"] != "2h" {
			t.Errorf("pending_past_grace detail = %+v", overPend.Detail)
		}
	})

	t.Run("sticky_session_gone_and_explicit_session_missing", func(t *testing.T) {
		t.Parallel()
		schedDir := t.TempDir()
		stateRoot := t.TempDir()
		goneStickySID := identifier.MustNewSessionID()
		missingExplicitSID := identifier.MustNewSessionID()

		writeScheduleTOML(t, schedDir, "sticky-gone", `
id = "sticky-gone"
enabled = true
cron = "0 20 * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/work/repo"
prompt = "sticky"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
		writeScheduleTOML(t, schedDir, "explicit-missing", `
id = "explicit-missing"
enabled = true
cron = "0 20 * * *"
timezone = "UTC"
session = "local:`+missingExplicitSID+`"
prompt = "explicit"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
		writeScheduleState(t, schedDir, schedule.State{
			Version: schedule.StateVersion,
			Jobs: map[string]*schedule.JobState{
				"sticky-gone": {
					LastSlot:      now.Add(-time.Hour),
					TargetSession: "local:" + goneStickySID,
				},
				"explicit-missing": {
					LastSlot: now.Add(-time.Hour),
				},
			},
		})

		findings, err := Schedules(context.Background(), schedule.DoctorInput{
			SchedulesDir: schedDir,
			StateRoot:    stateRoot,
			Now:          clock,
		})
		if err != nil {
			t.Fatalf("Schedules: %v", err)
		}
		sg := requireSingleFinding(t, findings, "sticky-gone", schedule.ConditionStickySessionGone)
		if sg.Detail["target_session"] != "local:"+goneStickySID {
			t.Errorf("sticky_session_gone target_session = %q", sg.Detail["target_session"])
		}
		em := requireSingleFinding(t, findings, "explicit-missing", schedule.ConditionExplicitSessionMissing)
		if em.Detail["target_session"] != "local:"+missingExplicitSID {
			t.Errorf("explicit_session_missing target_session = %q", em.Detail["target_session"])
		}
	})

	t.Run("target_settings_differ_and_remote_not_checkable_offline", func(t *testing.T) {
		t.Parallel()
		schedDir := t.TempDir()
		stateRoot := t.TempDir()
		driftSID := identifier.MustNewSessionID()
		remoteExplicitSID := identifier.MustNewSessionID()
		remoteStickySID := identifier.MustNewSessionID()

		writeLocalSession(t, stateRoot, "project-drift-0123456789", driftSID, schema.SessionMeta{
			ProfileID: "openai",
			Model:     "gpt-5.2",
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/original"},
			Config:    schema.ConfigSnapshot{Sandbox: ""},
		}, true)

		writeScheduleTOML(t, schedDir, "drift-job", `
id = "drift-job"
enabled = true
cron = "0 20 * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/work/edited"
sandbox = "read-only"
prompt = "drift"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
		writeScheduleTOML(t, schedDir, "remote-explicit", `
id = "remote-explicit"
enabled = true
cron = "0 20 * * *"
timezone = "UTC"
session = "m4:`+remoteExplicitSID+`"
prompt = "remote explicit"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
		writeScheduleTOML(t, schedDir, "remote-sticky", `
id = "remote-sticky"
enabled = true
cron = "0 20 * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/work/remote"
prompt = "remote sticky"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
		writeScheduleState(t, schedDir, schedule.State{
			Version: schedule.StateVersion,
			Jobs: map[string]*schedule.JobState{
				"drift-job":       {LastSlot: now.Add(-time.Hour), TargetSession: "local:" + driftSID},
				"remote-explicit": {LastSlot: now.Add(-time.Hour)},
				"remote-sticky":   {LastSlot: now.Add(-time.Hour), TargetSession: "sfo:" + remoteStickySID},
			},
		})

		findings, err := Schedules(context.Background(), schedule.DoctorInput{
			SchedulesDir: schedDir,
			StateRoot:    stateRoot,
			Now:          clock,
		})
		if err != nil {
			t.Fatalf("Schedules: %v", err)
		}

		cwdDiff := requireSingleFinding(t, findings, "drift-job", schedule.ConditionTargetCWDDiffers)
		if cwdDiff.Detail["file"] != "/work/edited" || cwdDiff.Detail["session"] != "/work/original" {
			t.Errorf("cwd diff detail = %+v", cwdDiff.Detail)
		}
		modelDiff := requireSingleFinding(t, findings, "drift-job", schedule.ConditionTargetModelDiffers)
		if modelDiff.Detail["file"] != "anthropic/claude-sonnet-4.5" || modelDiff.Detail["session"] != "openai/gpt-5.2" {
			t.Errorf("model diff detail = %+v", modelDiff.Detail)
		}
		sandboxDiff := requireSingleFinding(t, findings, "drift-job", schedule.ConditionTargetSandboxDiffers)
		if sandboxDiff.Detail["file"] != "read-only" || sandboxDiff.Detail["session"] != "off" {
			t.Errorf("sandbox diff detail = %+v", sandboxDiff.Detail)
		}

		remExp := requireSingleFinding(t, findings, "remote-explicit", schedule.ConditionTargetNotCheckableOffline)
		if remExp.Detail["host"] != "m4" || remExp.Detail["target_session"] != "m4:"+remoteExplicitSID {
			t.Errorf("remote-explicit detail = %+v", remExp.Detail)
		}
		requireNoFinding(t, findings, "remote-explicit", schedule.ConditionExplicitSessionMissing)

		remSticky := requireSingleFinding(t, findings, "remote-sticky", schedule.ConditionTargetNotCheckableOffline)
		if remSticky.Detail["host"] != "sfo" || remSticky.Detail["target_session"] != "sfo:"+remoteStickySID {
			t.Errorf("remote-sticky detail = %+v", remSticky.Detail)
		}
		requireNoFinding(t, findings, "remote-sticky", schedule.ConditionStickySessionGone)
	})

	t.Run("paused_by_fail_streak_with_repair_error", func(t *testing.T) {
		t.Parallel()
		schedDir := t.TempDir()
		writeScheduleTOML(t, schedDir, "paused-job", `
id = "paused-job"
enabled = true
cron = "0 8 * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/work/repo"
prompt = "flaky"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
		writeScheduleState(t, schedDir, schedule.State{
			Version: schedule.StateVersion,
			Jobs: map[string]*schedule.JobState{
				"paused-job": {
					LastSlot:     time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC),
					FailStreak:   5,
					PausedBy:     schedule.PausedByFailStreak,
					RepairError:  "creator session missing",
					RepairsTotal: 1,
				},
			},
		})

		findings, err := Schedules(context.Background(), schedule.DoctorInput{
			SchedulesDir: schedDir,
			StateRoot:    t.TempDir(),
			Now:          clock,
		})
		if err != nil {
			t.Fatalf("Schedules: %v", err)
		}
		pf := requireSingleFinding(t, findings, "paused-job", schedule.ConditionPausedByFailStreak)
		if pf.Detail["fail_streak"] != "5" || pf.Detail["repair_error"] != "creator session missing" {
			t.Errorf("paused_by_fail_streak detail = %+v", pf.Detail)
		}
		// A job paused by fail_streak must not also emit overdue past grace.
		requireNoFinding(t, findings, "paused-job", schedule.ConditionNextFirePastGrace)
	})

	t.Run("state_version_mismatch_read_only", func(t *testing.T) {
		t.Parallel()
		schedDir := t.TempDir()
		writeScheduleStateJSON(t, schedDir, `{"version":2,"jobs":{}}`+"\n")

		findings, err := Schedules(context.Background(), schedule.DoctorInput{
			SchedulesDir: schedDir,
			StateRoot:    t.TempDir(),
			Now:          clock,
		})
		if err != nil {
			t.Fatalf("Schedules: %v", err)
		}
		vf := requireSingleFinding(t, findings, "", schedule.ConditionStateVersionMismatch)
		if vf.Detail["version"] != "2" || vf.Detail["expected_version"] != "1" || vf.Detail["read_only"] != "true" {
			t.Errorf("state_version_mismatch detail = %+v", vf.Detail)
		}
	})

	t.Run("toml_parse_error_and_duplicate_declaration_key", func(t *testing.T) {
		t.Parallel()
		schedDir := t.TempDir()
		brokenPath := writeScheduleTOML(t, schedDir, "broken", `cron = [unclosed`, createdAt)
		writeScheduleTOML(t, schedDir, "dup-a", `
id = "dup-a"
enabled = true
cron = "0 20 * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/work/repo"
prompt = "first"
declaration_key = "shared-key"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
		dupBPath := writeScheduleTOML(t, schedDir, "dup-b", `
id = "dup-b"
enabled = true
cron = "0 20 * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/work/repo"
prompt = "second"
declaration_key = "shared-key"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
		writeScheduleState(t, schedDir, schedule.State{
			Version: schedule.StateVersion,
			Jobs: map[string]*schedule.JobState{
				"dup-a": {LastSlot: now.Add(-time.Hour)},
				// broken has a state entry AND a file on disk: must report TOML error, not orphan.
				"broken": {LastSlot: now.Add(-time.Hour)},
			},
		})

		findings, err := Schedules(context.Background(), schedule.DoctorInput{
			SchedulesDir: schedDir,
			StateRoot:    t.TempDir(),
			Now:          clock,
		})
		if err != nil {
			t.Fatalf("Schedules: %v", err)
		}
		tf := requireSingleFinding(t, findings, "broken", schedule.ConditionTOMLParseError)
		if tf.Detail["path"] != brokenPath {
			t.Errorf("toml_parse_error path = %q, want %q", tf.Detail["path"], brokenPath)
		}
		requireNoFinding(t, findings, "broken", schedule.ConditionOrphanStateEntry)

		df := requireSingleFinding(t, findings, "dup-b", schedule.ConditionDuplicateDeclarationKey)
		if df.Detail["path"] != dupBPath || df.Detail["declaration_key"] != "shared-key" || df.Detail["claimed_by"] != "dup-a" {
			t.Errorf("duplicate_declaration_key detail = %+v", df.Detail)
		}
		requireNoFinding(t, findings, "dup-b", schedule.ConditionTOMLParseError)
		requireSingleFinding(t, findings, "dup-a", schedule.ConditionJobSummary)
	})

	t.Run("orphan_state_entry", func(t *testing.T) {
		t.Parallel()
		schedDir := t.TempDir()
		statePath := writeScheduleState(t, schedDir, schedule.State{
			Version: schedule.StateVersion,
			Jobs: map[string]*schedule.JobState{
				"ghost-job": {LastSlot: now.Add(-time.Hour)},
			},
		})

		findings, err := Schedules(context.Background(), schedule.DoctorInput{
			SchedulesDir: schedDir,
			StateRoot:    t.TempDir(),
			Now:          clock,
		})
		if err != nil {
			t.Fatalf("Schedules: %v", err)
		}
		of := requireSingleFinding(t, findings, "ghost-job", schedule.ConditionOrphanStateEntry)
		if of.Detail["path"] != statePath {
			t.Errorf("orphan_state_entry path = %q, want %q", of.Detail["path"], statePath)
		}
	})

	t.Run("corrupt_state_json", func(t *testing.T) {
		t.Parallel()
		schedDir := t.TempDir()
		writeScheduleTOML(t, schedDir, "job-with-corrupt-state", `
id = "job-with-corrupt-state"
enabled = true
cron = "0 8 * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/work/repo"
prompt = "daily"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
		statePath := writeScheduleStateJSON(t, schedDir, `{not-json`)

		findings, err := Schedules(context.Background(), schedule.DoctorInput{
			SchedulesDir: schedDir,
			StateRoot:    t.TempDir(),
			Now:          clock,
		})
		if err != nil {
			t.Fatalf("Schedules: %v", err)
		}
		cf := requireSingleFinding(t, findings, "", schedule.ConditionStateCorrupt)
		if cf.Detail["path"] != statePath {
			t.Errorf("state_corrupt path = %q, want %q", cf.Detail["path"], statePath)
		}
		// Unreadable/corrupt state must not fabricate a next_fire_past_grace finding.
		requireNoFinding(t, findings, "job-with-corrupt-state", schedule.ConditionNextFirePastGrace)
		requireSingleFinding(t, findings, "job-with-corrupt-state", schedule.ConditionJobSummary)
	})

	t.Run("unreadable_state_json", func(t *testing.T) {
		t.Parallel()
		schedDir := t.TempDir()
		// A directory at state.json guarantees os.ReadFile fails regardless of euid.
		statePath := filepath.Join(schedDir, "state.json")
		if err := os.MkdirAll(statePath, 0o755); err != nil {
			t.Fatalf("mkdir state.json: %v", err)
		}

		findings, err := Schedules(context.Background(), schedule.DoctorInput{
			SchedulesDir: schedDir,
			StateRoot:    t.TempDir(),
			Now:          clock,
		})
		if err != nil {
			t.Fatalf("Schedules: %v", err)
		}
		uf := requireSingleFinding(t, findings, "", schedule.ConditionStateUnreadable)
		if uf.Detail["path"] != statePath {
			t.Errorf("state_unreadable path = %q, want %q", uf.Detail["path"], statePath)
		}
	})

	t.Run("missing_state_root_reports_session_check_unavailable", func(t *testing.T) {
		t.Parallel()
		schedDir := t.TempDir()
		sid := identifier.MustNewSessionID()
		writeScheduleTOML(t, schedDir, "needs-state", `
id = "needs-state"
enabled = true
cron = "0 20 * * *"
timezone = "UTC"
session = "local:`+sid+`"
prompt = "needs state dir"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)

		findings, err := Schedules(context.Background(), schedule.DoctorInput{
			SchedulesDir: schedDir,
			StateRoot:    "",
			Now:          clock,
		})
		if err != nil {
			t.Fatalf("Schedules: %v", err)
		}
		uf := requireSingleFinding(t, findings, "needs-state", schedule.ConditionSessionCheckUnavailable)
		if uf.Detail["reason"] != "no_state_dir" || uf.Detail["target_session"] != "local:"+sid {
			t.Errorf("session_check_unavailable detail = %+v", uf.Detail)
		}
		requireNoFinding(t, findings, "needs-state", schedule.ConditionExplicitSessionMissing)
	})
}

type dirSnapshotEntry struct {
	rel   string
	isDir bool
	hash  string
}

func snapshotDirTree(t *testing.T, root string) []dirSnapshotEntry {
	t.Helper()
	var entries []dirSnapshotEntry
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		entry := dirSnapshotEntry{rel: rel, isDir: d.IsDir()}
		if !d.IsDir() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			entry.hash = hex.EncodeToString(sum[:])
		}
		entries = append(entries, entry)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	slices.SortFunc(entries, func(a, b dirSnapshotEntry) int {
		return strings.Compare(a.rel, b.rel)
	})
	return entries
}

// TestDoctor_ReadOnlyNeverWrites proves that inspecting schedules and session
// state leaves every byte and entry in both directories untouched.
func TestDoctor_ReadOnlyNeverWrites(t *testing.T) {
	t.Parallel()

	now := scheduleFixtureNow()
	createdAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	schedDir := t.TempDir()
	stateRoot := t.TempDir()
	sid := identifier.MustNewSessionID()

	writeLocalSession(t, stateRoot, "project-ro-0123456789", sid, schema.SessionMeta{
		ProfileID: "openai",
		Model:     "gpt-5.2",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/old"},
		Config:    schema.ConfigSnapshot{Sandbox: "off"},
	}, true)

	writeScheduleTOML(t, schedDir, "sticky-ro", `
id = "sticky-ro"
enabled = true
cron = "0 8 * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/work/new"
sandbox = "read-only"
prompt = "ro check"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
	writeScheduleTOML(t, schedDir, "corrupt-ro", `cron = [bad`, createdAt)
	writeScheduleState(t, schedDir, schedule.State{
		Version: schedule.StateVersion,
		Jobs: map[string]*schedule.JobState{
			"sticky-ro": {
				LastSlot:      time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC),
				TargetSession: "local:" + sid,
				FailStreak:    5,
				PausedBy:      schedule.PausedByFailStreak,
				RepairError:   "creator session is busy",
			},
			"orphan-ro": {LastSlot: now.Add(-time.Hour)},
		},
	})

	beforeSched := snapshotDirTree(t, schedDir)
	beforeState := snapshotDirTree(t, stateRoot)

	findings, err := Schedules(context.Background(), schedule.DoctorInput{
		SchedulesDir: schedDir,
		StateRoot:    stateRoot,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Schedules: %v", err)
	}
	if len(findings) == 0 {
		t.Fatal("expected findings for read-only fixture")
	}
	_ = RenderSchedules(findings)

	afterSched := snapshotDirTree(t, schedDir)
	afterState := snapshotDirTree(t, stateRoot)
	if !slices.Equal(beforeSched, afterSched) {
		t.Fatalf("schedules dir mutated:\nbefore=%+v\nafter=%+v", beforeSched, afterSched)
	}
	if !slices.Equal(beforeState, afterState) {
		t.Fatalf("state root mutated:\nbefore=%+v\nafter=%+v", beforeState, afterState)
	}
}

// TestSchedules_LayoutsAndRender covers non-XDG hub state layouts, metadata-only
// resumable sessions, context cancellation, and rendered machine tokens.
func TestSchedules_LayoutsAndRender(t *testing.T) {
	t.Parallel()

	now := scheduleFixtureNow()
	createdAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	t.Run("hub_state_root_projects_layout_and_meta_only_session", func(t *testing.T) {
		t.Parallel()
		hubRoot := t.TempDir()
		schedDir := filepath.Join(hubRoot, "schedules")
		sid := identifier.MustNewSessionID()

		// Direct <hub_state_root>/projects/<proj>/sessions/<sid>.meta.json without transcript.
		bucket := filepath.Join(hubRoot, "projects", "project-hub-0123456789")
		if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := schema.SaveSessionMeta(bucket, schema.SessionMeta{
			ID:        sid,
			ProfileID: "anthropic",
			Model:     "claude-sonnet-4.5",
			EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/hub"},
		}); err != nil {
			t.Fatal(err)
		}

		writeScheduleTOML(t, schedDir, "hub-job", `
id = "hub-job"
enabled = true
cron = "0 20 * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/work/hub"
prompt = "check"
created_at = "2026-12-01T00:00:00Z"
`, createdAt)
		writeScheduleState(t, schedDir, schedule.State{
			Version: schedule.StateVersion,
			Jobs: map[string]*schedule.JobState{
				"hub-job": {
					LastSlot:      now.Add(-time.Hour),
					TargetSession: "local:" + sid,
				},
			},
		})

		findings, err := Schedules(context.Background(), schedule.DoctorInput{
			SchedulesDir: schedDir,
			StateRoot:    hubRoot,
			Now:          func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("Schedules: %v", err)
		}
		if len(findings) != 1 || findings[0].Condition != schedule.ConditionJobSummary {
			t.Fatalf("expected only job_summary for matching hub layout session; got %+v", findings)
		}

		rendered := RenderSchedules(findings)
		if !strings.Contains(rendered, "hub-job") || !strings.Contains(rendered, "2026-12-07T20:00:00Z") {
			t.Errorf("rendered output missing job id or next_fire:\n%s", rendered)
		}
	})

	t.Run("cancelled_context", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := Schedules(ctx, schedule.DoctorInput{
			SchedulesDir: t.TempDir(),
			StateRoot:    t.TempDir(),
			Now:          func() time.Time { return now },
		})
		if err == nil {
			t.Fatal("expected context error, got nil")
		}
	})
}

func TestSchedules_SymlinkedCWDMatchesCanonicalSessionCWD(t *testing.T) {
	t.Parallel()

	now := scheduleFixtureNow()
	createdAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	root := t.TempDir()
	schedDir := filepath.Join(root, "schedules")
	realDir := filepath.Join(root, "real-work")
	linkDir := filepath.Join(root, "link-work")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	canonicalDir := identifier.ResolveClean(realDir)

	sid := identifier.MustNewSessionID()
	bucket := filepath.Join(root, "projects", "project-symlink-0123456789")
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(bucket, schema.SessionMeta{
		ID:        sid,
		ProfileID: "anthropic",
		Model:     "claude-sonnet-4.5",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: canonicalDir},
	}); err != nil {
		t.Fatal(err)
	}

	writeScheduleTOML(t, schedDir, "sym-job", fmt.Sprintf(`
id = "sym-job"
enabled = true
cron = "0 20 * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = %q
prompt = "check"
created_at = "2026-12-01T00:00:00Z"
`, linkDir), createdAt)
	writeScheduleState(t, schedDir, schedule.State{
		Version: schedule.StateVersion,
		Jobs: map[string]*schedule.JobState{
			"sym-job": {
				LastSlot:      now.Add(-time.Hour),
				TargetSession: "local:" + sid,
			},
		},
	})

	findings, err := Schedules(context.Background(), schedule.DoctorInput{
		SchedulesDir: schedDir,
		StateRoot:    root,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Schedules: %v", err)
	}
	for _, f := range findings {
		if f.Condition == schedule.ConditionTargetCWDDiffers {
			t.Fatalf("false-flagged target_cwd_differs on symlinked cwd: %+v", f)
		}
	}
}

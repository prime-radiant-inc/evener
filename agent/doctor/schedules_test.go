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

func scheduleFixtureCreatedAt() time.Time {
	return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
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

func writeScheduleStateJSON(t *testing.T, dir, raw string) string {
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

type scheduleJobSpec struct {
	id, session, model, cwd, sandbox, cron, grace, maxRun string
	disabled                                              bool
}

func writeScheduleJob(t *testing.T, dir string, j scheduleJobSpec) {
	t.Helper()
	cron := j.cron
	if cron == "" {
		cron = "0 20 * * *"
	}
	session := j.session
	model, cwd := j.model, j.cwd
	if session == "" || session == schedule.SessionSticky || session == schedule.SessionFresh {
		if model == "" {
			model = "anthropic/claude-sonnet-4.5"
		}
		if cwd == "" {
			cwd = "/tmp/repo"
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "id = %q\nenabled = %v\ncron = %q\ntimezone = \"UTC\"\nprompt = \"check\"\ncreated_at = \"2026-12-01T00:00:00Z\"\n",
		j.id, !j.disabled, cron)
	for _, field := range []struct{ key, value string }{
		{"session", session}, {"model", model}, {"cwd", cwd},
		{"sandbox", j.sandbox}, {"grace", j.grace}, {"max_run", j.maxRun},
	} {
		if field.value != "" {
			fmt.Fprintf(&b, "%s = %q\n", field.key, field.value)
		}
	}
	writeScheduleTOML(t, dir, j.id, b.String(), scheduleFixtureCreatedAt())
}

func doctorFindings(t *testing.T, in schedule.DoctorInput) []schedule.Finding {
	t.Helper()
	findings, err := Schedules(context.Background(), in)
	if err != nil {
		t.Fatalf("Schedules: %v", err)
	}
	return findings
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

// TestDoctor_ReportsEverySpecCondition exercises local target resolution and
// the session/target conditions end to end against real on-disk fixtures.
func TestDoctor_ReportsEverySpecCondition(t *testing.T) {
	t.Parallel()
	now := scheduleFixtureNow()
	clock := func() time.Time { return now }

	schedDir := t.TempDir()
	stateRoot := t.TempDir()
	stickySID := identifier.MustNewSessionID()
	explicitSID := identifier.MustNewSessionID()
	driftSID := identifier.MustNewSessionID()
	goneStickySID := identifier.MustNewSessionID()
	missingExplicitSID := identifier.MustNewSessionID()
	remoteExplicitSID := identifier.MustNewSessionID()
	remoteStickySID := identifier.MustNewSessionID()

	// Metadata-only sessions must resolve as resumable even without a transcript.
	writeLocalSession(t, stateRoot, "project-alpha-0123456789", stickySID, schema.SessionMeta{
		ProfileID: "anthropic",
		Model:     "claude-sonnet-4.5",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/alpha"},
		Config:    schema.ConfigSnapshot{Sandbox: "read-only"},
	}, false)
	writeLocalSession(t, stateRoot, "project-alpha-0123456789", explicitSID, schema.SessionMeta{
		ProfileID: "openai",
		Model:     "gpt-5.2",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/beta"},
	}, true)
	writeLocalSession(t, stateRoot, "project-drift-0123456789", driftSID, schema.SessionMeta{
		ProfileID: "openai",
		Model:     "gpt-5.2",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/original"},
		Config:    schema.ConfigSnapshot{Sandbox: ""},
	}, false)

	writeScheduleJob(t, schedDir, scheduleJobSpec{id: "sticky-job", session: "sticky", model: "anthropic/claude-sonnet-4.5", cwd: "/work/alpha", sandbox: "read-only"})
	writeScheduleJob(t, schedDir, scheduleJobSpec{id: "explicit-job", session: "local:" + explicitSID})
	writeScheduleJob(t, schedDir, scheduleJobSpec{id: "fresh-job", session: "fresh"})
	writeScheduleJob(t, schedDir, scheduleJobSpec{id: "drift-job", session: "sticky", model: "anthropic/claude-sonnet-4.5", cwd: "/work/edited", sandbox: "read-only"})
	writeScheduleJob(t, schedDir, scheduleJobSpec{id: "sticky-gone", session: "sticky"})
	writeScheduleJob(t, schedDir, scheduleJobSpec{id: "explicit-missing", session: "local:" + missingExplicitSID})
	writeScheduleJob(t, schedDir, scheduleJobSpec{id: "remote-explicit", session: "m4:" + remoteExplicitSID})
	writeScheduleJob(t, schedDir, scheduleJobSpec{id: "remote-sticky", session: "sticky"})

	lastSlot := now.Add(-time.Hour)
	jobs := map[string]*schedule.JobState{
		"sticky-job":       {LastSlot: lastSlot, TargetSession: "local:" + stickySID},
		"explicit-job":     {LastSlot: lastSlot},
		"fresh-job":        {LastSlot: lastSlot},
		"drift-job":        {LastSlot: lastSlot, TargetSession: "local:" + driftSID},
		"sticky-gone":      {LastSlot: lastSlot, TargetSession: "local:" + goneStickySID},
		"explicit-missing": {LastSlot: lastSlot},
		"remote-explicit":  {LastSlot: lastSlot},
		"remote-sticky":    {LastSlot: lastSlot, TargetSession: "sfo:" + remoteStickySID},
	}
	writeScheduleState(t, schedDir, schedule.State{Version: schedule.StateVersion, Jobs: jobs})

	findings := doctorFindings(t, schedule.DoctorInput{SchedulesDir: schedDir, StateRoot: stateRoot, Now: clock})

	sticky := requireSingleFinding(t, findings, "sticky-job", schedule.ConditionJobSummary)
	if sticky.Detail["target_mode"] != "sticky" || sticky.Detail["target_session"] != "local:"+stickySID {
		t.Errorf("sticky summary target = %+v", sticky.Detail)
	}
	explicit := requireSingleFinding(t, findings, "explicit-job", schedule.ConditionJobSummary)
	if explicit.Detail["target_mode"] != "explicit" || explicit.Detail["target_session"] != "local:"+explicitSID {
		t.Errorf("explicit summary target = %+v", explicit.Detail)
	}
	if fresh := requireSingleFinding(t, findings, "fresh-job", schedule.ConditionJobSummary); fresh.Detail["target_mode"] != "fresh" {
		t.Errorf("fresh summary target = %+v", fresh.Detail)
	}

	drift := requireSingleFinding(t, findings, "drift-job", schedule.ConditionTargetDrift)
	if got := drift.Detail["cwd"]; got != "file=/work/edited session=/work/original" {
		t.Errorf("drift cwd = %q", got)
	}
	if got := drift.Detail["model"]; got != "file=anthropic/claude-sonnet-4.5 session=openai/gpt-5.2" {
		t.Errorf("drift model = %q", got)
	}
	if got := drift.Detail["sandbox"]; got != "file=read-only session=off" {
		t.Errorf("drift sandbox = %q", got)
	}

	if sg := requireSingleFinding(t, findings, "sticky-gone", schedule.ConditionStickySessionGone); sg.Detail["target_session"] != "local:"+goneStickySID {
		t.Errorf("sticky_session_gone target = %q", sg.Detail["target_session"])
	}
	if em := requireSingleFinding(t, findings, "explicit-missing", schedule.ConditionExplicitSessionMissing); em.Detail["target_session"] != "local:"+missingExplicitSID {
		t.Errorf("explicit_session_missing target = %q", em.Detail["target_session"])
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
}

// TestDoctor_StateAndRunConditions covers the non-target conditions and state
// read failures. Target-local conditions are covered above.
func TestDoctor_StateAndRunConditions(t *testing.T) {
	t.Parallel()

	t.Run("overdue_run_pending_paused_parse_and_orphan", func(t *testing.T) {
		t.Parallel()
		now := scheduleFixtureNow()
		schedDir := t.TempDir()

		writeScheduleJob(t, schedDir, scheduleJobSpec{id: "stale-enabled", session: "fresh", cron: "0 8 * * *", grace: "6h"})
		writeScheduleJob(t, schedDir, scheduleJobSpec{id: "stuck-running", session: "fresh", maxRun: "30m"})
		writeScheduleJob(t, schedDir, scheduleJobSpec{id: "stuck-pending", session: "fresh", grace: "2h"})
		writeScheduleJob(t, schedDir, scheduleJobSpec{id: "paused-job", session: "fresh", cron: "0 8 * * *"})
		writeScheduleTOML(t, schedDir, "broken", `cron = [unclosed`, scheduleFixtureCreatedAt())

		writeScheduleState(t, schedDir, schedule.State{
			Version: schedule.StateVersion,
			Jobs: map[string]*schedule.JobState{
				"stale-enabled": {LastSlot: time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)},
				"stuck-running": {
					LastSlot:  now.Add(-time.Hour),
					ActiveRun: &schedule.Run{RunID: "run_long01", Slot: now.Add(-time.Hour), Status: schedule.StatusRunning, StartedAt: now.Add(-45 * time.Minute)},
				},
				"stuck-pending": {
					LastSlot:  now.Add(-3 * time.Hour),
					ActiveRun: &schedule.Run{RunID: "run_pend01", Slot: now.Add(-3 * time.Hour), Status: schedule.StatusPending},
				},
				"paused-job": {LastSlot: time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC), FailStreak: 5, PausedBy: schedule.PausedByFailStreak},
				"broken":     {LastSlot: now.Add(-time.Hour)},
				"ghost-job":  {LastSlot: now.Add(-time.Hour)},
			},
		})

		findings := doctorFindings(t, schedule.DoctorInput{SchedulesDir: schedDir, StateRoot: t.TempDir(), Now: func() time.Time { return now }})

		stale := requireSingleFinding(t, findings, "stale-enabled", schedule.ConditionNextFirePastGrace)
		if stale.Detail["next_fire"] != "2026-12-07T08:00:00Z" || stale.Detail["grace"] != "6h" {
			t.Errorf("next_fire_past_grace detail = %+v", stale.Detail)
		}
		run := requireSingleFinding(t, findings, "stuck-running", schedule.ConditionRunPastMaxRun)
		if run.Detail["run_id"] != "run_long01" || run.Detail["max_run"] != "30m" {
			t.Errorf("run_past_max_run detail = %+v", run.Detail)
		}
		pending := requireSingleFinding(t, findings, "stuck-pending", schedule.ConditionPendingPastGrace)
		if pending.Detail["run_id"] != "run_pend01" || pending.Detail["grace"] != "2h" {
			t.Errorf("pending_past_grace detail = %+v", pending.Detail)
		}
		paused := requireSingleFinding(t, findings, "paused-job", schedule.ConditionPausedByFailStreak)
		if paused.Detail["fail_streak"] != "5" || paused.Detail["paused_by"] != schedule.PausedByFailStreak {
			t.Errorf("paused_by_fail_streak detail = %+v", paused.Detail)
		}
		requireNoFinding(t, findings, "paused-job", schedule.ConditionNextFirePastGrace)

		requireSingleFinding(t, findings, "broken", schedule.ConditionTOMLParseError)
		requireNoFinding(t, findings, "broken", schedule.ConditionOrphanStateEntry)
		requireSingleFinding(t, findings, "ghost-job", schedule.ConditionOrphanStateEntry)
	})

	t.Run("state_read_errors", func(t *testing.T) {
		t.Parallel()
		now := scheduleFixtureNow()
		clock := func() time.Time { return now }

		mismatchDir := t.TempDir()
		writeScheduleStateJSON(t, mismatchDir, `{"version":2,"jobs":{}}`+"\n")
		vf := requireSingleFinding(t, doctorFindings(t, schedule.DoctorInput{SchedulesDir: mismatchDir, StateRoot: t.TempDir(), Now: clock}), "", schedule.ConditionStateVersionMismatch)
		if vf.Detail["version"] != "2" || vf.Detail["expected_version"] != "1" || vf.Detail["read_only"] != "true" {
			t.Errorf("state_version_mismatch detail = %+v", vf.Detail)
		}

		corruptDir := t.TempDir()
		corruptPath := writeScheduleStateJSON(t, corruptDir, `{not-json`)
		cf := requireSingleFinding(t, doctorFindings(t, schedule.DoctorInput{SchedulesDir: corruptDir, StateRoot: t.TempDir(), Now: clock}), "", schedule.ConditionStateCorrupt)
		if cf.Detail["path"] != corruptPath {
			t.Errorf("state_corrupt path = %q, want %q", cf.Detail["path"], corruptPath)
		}

		unreadableDir := t.TempDir()
		unreadablePath := filepath.Join(unreadableDir, "state.json")
		if err := os.MkdirAll(unreadablePath, 0o755); err != nil {
			t.Fatalf("mkdir state.json: %v", err)
		}
		uf := requireSingleFinding(t, doctorFindings(t, schedule.DoctorInput{SchedulesDir: unreadableDir, StateRoot: t.TempDir(), Now: clock}), "", schedule.ConditionStateUnreadable)
		if uf.Detail["path"] != unreadablePath {
			t.Errorf("state_unreadable path = %q, want %q", uf.Detail["path"], unreadablePath)
		}
	})

	t.Run("missing_state_root_reports_session_check_unavailable", func(t *testing.T) {
		t.Parallel()
		now := scheduleFixtureNow()
		schedDir := t.TempDir()
		sid := identifier.MustNewSessionID()
		writeScheduleJob(t, schedDir, scheduleJobSpec{id: "needs-state", session: "local:" + sid})

		findings := doctorFindings(t, schedule.DoctorInput{SchedulesDir: schedDir, StateRoot: "", Now: func() time.Time { return now }})
		uf := requireSingleFinding(t, findings, "needs-state", schedule.ConditionSessionCheckUnavailable)
		if uf.Detail["reason"] != "no_state_dir" || uf.Detail["target_session"] != "local:"+sid {
			t.Errorf("session_check_unavailable detail = %+v", uf.Detail)
		}
		requireNoFinding(t, findings, "needs-state", schedule.ConditionExplicitSessionMissing)
	})
}

// TestSchedules_DirectProjectsLayout covers a hub state root whose sessions
// live at <stateRoot>/projects/<bucket>, with metadata-only sessions.
func TestSchedules_DirectProjectsLayout(t *testing.T) {
	t.Parallel()
	now := scheduleFixtureNow()

	hubRoot := t.TempDir()
	schedDir := filepath.Join(hubRoot, "schedules")
	sid := identifier.MustNewSessionID()
	bucket := filepath.Join(hubRoot, "projects", "project-hub-0123456789")
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(bucket, schema.SessionMeta{
		ID:        sid,
		ProfileID: "anthropic",
		Model:     "anthropic/claude-sonnet-4.5",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/hub"},
	}); err != nil {
		t.Fatal(err)
	}

	writeScheduleJob(t, schedDir, scheduleJobSpec{id: "hub-job", session: "sticky", model: "anthropic/claude-sonnet-4.5", cwd: "/work/hub"})
	writeScheduleState(t, schedDir, schedule.State{
		Version: schedule.StateVersion,
		Jobs: map[string]*schedule.JobState{
			"hub-job": {LastSlot: now.Add(-time.Hour), TargetSession: "local:" + sid},
		},
	})

	findings := doctorFindings(t, schedule.DoctorInput{SchedulesDir: schedDir, StateRoot: hubRoot, Now: func() time.Time { return now }})
	requireSingleFinding(t, findings, "hub-job", schedule.ConditionJobSummary)
	requireNoFinding(t, findings, "hub-job", schedule.ConditionStickySessionGone)
	requireNoFinding(t, findings, "hub-job", schedule.ConditionTargetDrift)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Schedules(cancelled, schedule.DoctorInput{SchedulesDir: schedDir, StateRoot: hubRoot, Now: func() time.Time { return now }}); err == nil {
		t.Fatal("expected context error, got nil")
	}
}

func TestRenderSchedules(t *testing.T) {
	t.Parallel()

	if rendered := RenderSchedules(nil); !strings.Contains(rendered, "no scheduled jobs or findings") {
		t.Errorf("empty render = %q", rendered)
	}

	rendered := RenderSchedules([]schedule.Finding{
		{JobID: "alpha", Condition: schedule.ConditionJobSummary, Severity: schedule.SeverityInfo, Detail: map[string]string{
			"enabled": "true", "target_mode": "sticky", "target_session": "local:abc",
			"next_fire": "2026-12-07T20:00:00Z", "last_run_status": schedule.StatusSucceeded, "last_run_reason": "quota",
		}},
		{JobID: "alpha", Condition: schedule.ConditionTargetDrift, Severity: schedule.SeverityWarn, Detail: map[string]string{
			"cwd": "file=/a session=/b",
		}},
	})
	for _, want := range []string{
		"1 jobs, 1 WARN, 0 FAIL",
		"[jobs]",
		"job alpha",
		"target=sticky (local:abc)",
		"next_fire=2026-12-07T20:00:00Z",
		"last_run=succeeded (quota)",
		"[findings]",
		"WARN  target_drift  job=alpha",
		"cwd=file=/a session=/b",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered output missing %q:\n%s", want, rendered)
		}
	}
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

	schedDir := t.TempDir()
	stateRoot := t.TempDir()
	sid := identifier.MustNewSessionID()
	writeLocalSession(t, stateRoot, "project-ro-0123456789", sid, schema.SessionMeta{
		ProfileID: "openai",
		Model:     "gpt-5.2",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/old"},
		Config:    schema.ConfigSnapshot{Sandbox: "off"},
	}, true)

	writeScheduleJob(t, schedDir, scheduleJobSpec{id: "sticky-ro", session: "sticky", cron: "0 8 * * *", model: "anthropic/claude-sonnet-4.5", cwd: "/work/new", sandbox: "read-only"})
	writeScheduleTOML(t, schedDir, "corrupt-ro", `cron = [bad`, scheduleFixtureCreatedAt())
	writeScheduleState(t, schedDir, schedule.State{
		Version: schedule.StateVersion,
		Jobs: map[string]*schedule.JobState{
			"sticky-ro": {
				LastSlot:      time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC),
				TargetSession: "local:" + sid,
				FailStreak:    5,
				PausedBy:      schedule.PausedByFailStreak,
			},
			"orphan-ro": {LastSlot: now.Add(-time.Hour)},
		},
	})

	beforeSched := snapshotDirTree(t, schedDir)
	beforeState := snapshotDirTree(t, stateRoot)

	findings := doctorFindings(t, schedule.DoctorInput{SchedulesDir: schedDir, StateRoot: stateRoot, Now: func() time.Time { return now }})
	if len(findings) == 0 {
		t.Fatal("expected findings for read-only fixture")
	}
	_ = RenderSchedules(findings)

	if after := snapshotDirTree(t, schedDir); !slices.Equal(beforeSched, after) {
		t.Fatalf("schedules dir mutated:\nbefore=%+v\nafter=%+v", beforeSched, after)
	}
	if after := snapshotDirTree(t, stateRoot); !slices.Equal(beforeState, after) {
		t.Fatalf("state root mutated:\nbefore=%+v\nafter=%+v", beforeState, after)
	}
}

func TestSchedules_SymlinkedCWDMatchesCanonicalSessionCWD(t *testing.T) {
	t.Parallel()
	now := scheduleFixtureNow()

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
		Model:     "anthropic/claude-sonnet-4.5",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: canonicalDir},
	}); err != nil {
		t.Fatal(err)
	}

	writeScheduleJob(t, schedDir, scheduleJobSpec{id: "sym-job", session: "sticky", model: "anthropic/claude-sonnet-4.5", cwd: linkDir})
	writeScheduleState(t, schedDir, schedule.State{
		Version: schedule.StateVersion,
		Jobs: map[string]*schedule.JobState{
			"sym-job": {LastSlot: now.Add(-time.Hour), TargetSession: "local:" + sid},
		},
	})

	findings := doctorFindings(t, schedule.DoctorInput{SchedulesDir: schedDir, StateRoot: root, Now: func() time.Time { return now }})
	requireNoFinding(t, findings, "sym-job", schedule.ConditionTargetDrift)
}

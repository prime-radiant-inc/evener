package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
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

func writeScheduleJob(t *testing.T, dir, id, session string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, id+".toml"), fmt.Sprintf(
		"id = %q\nenabled = true\ncron = \"0 20 * * *\"\ntimezone = \"UTC\"\nprompt = \"check\"\nmodel = \"anthropic/claude-sonnet-4.5\"\ncwd = \"/tmp/repo\"\nsession = %q\n",
		id, session))
}

func writeScheduleState(t *testing.T, dir string, jobs map[string]*schedule.JobState) {
	t.Helper()
	data, err := json.MarshalIndent(schedule.State{Version: schedule.StateVersion, Jobs: jobs}, "", "  ")
	if err != nil {
		t.Fatalf("marshal schedule state: %v", err)
	}
	writeFile(t, filepath.Join(dir, "state.json"), string(data)+"\n")
}

// writeLocalSession writes a session under the XDG state-home layout
// <stateRoot>/evener/projects/<bucketID>/sessions/. A metadata-only session
// (withTranscript false) is resumable even though it has no transcript.
func writeLocalSession(t *testing.T, stateRoot, bucketID, sid string, withTranscript bool) {
	t.Helper()
	bucket := filepath.Join(stateRoot, "evener", "projects", bucketID)
	if withTranscript {
		writeFile(t, filepath.Join(bucket, "sessions", sid+".transcript.jsonl"),
			`{"kind":"header","format_version":2,"session_id":"`+sid+`"}`+"\n")
	}
	if err := schema.SaveSessionMeta(bucket, schema.SessionMeta{ID: sid}); err != nil {
		t.Fatalf("save session meta: %v", err)
	}
}

func doctorFindings(t *testing.T, in SchedulesInput) []schedule.Finding {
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

func TestSchedules_LocalSessionTargets(t *testing.T) {
	t.Parallel()

	schedDir := t.TempDir()
	stateRoot := t.TempDir()
	stickySID := identifier.MustNewSessionID()
	explicitSID := identifier.MustNewSessionID()
	goneSID := identifier.MustNewSessionID()
	missingSID := identifier.MustNewSessionID()

	writeLocalSession(t, stateRoot, "project-alpha-0123456789", stickySID, false) // metadata-only
	writeLocalSession(t, stateRoot, "project-alpha-0123456789", explicitSID, true)

	writeScheduleJob(t, schedDir, "sticky-job", schedule.SessionSticky)
	writeScheduleJob(t, schedDir, "explicit-job", "local:"+explicitSID)
	writeScheduleJob(t, schedDir, "sticky-gone", schedule.SessionSticky)
	writeScheduleJob(t, schedDir, "explicit-missing", "local:"+missingSID)
	writeScheduleState(t, schedDir, map[string]*schedule.JobState{
		"sticky-job":       {LastSlot: scheduleFixtureNow(), TargetSession: "local:" + stickySID},
		"sticky-gone":      {LastSlot: scheduleFixtureNow(), TargetSession: "local:" + goneSID},
		"explicit-missing": {LastSlot: scheduleFixtureNow()},
	})

	findings := doctorFindings(t, SchedulesInput{SchedulesDir: schedDir, StateRoot: stateRoot})

	requireNoFinding(t, findings, "sticky-job", schedule.ConditionStickySessionGone)
	requireNoFinding(t, findings, "explicit-job", schedule.ConditionExplicitSessionMissing)
	sg := requireSingleFinding(t, findings, "sticky-gone", schedule.ConditionStickySessionGone)
	if sg.Detail["target_session"] != "local:"+goneSID {
		t.Errorf("sticky_session_gone target = %q", sg.Detail["target_session"])
	}
	em := requireSingleFinding(t, findings, "explicit-missing", schedule.ConditionExplicitSessionMissing)
	if em.Detail["target_session"] != "local:"+missingSID {
		t.Errorf("explicit_session_missing target = %q", em.Detail["target_session"])
	}
	for _, id := range []string{"sticky-job", "explicit-job", "sticky-gone", "explicit-missing"} {
		requireSingleFinding(t, findings, id, schedule.ConditionJobSummary)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Schedules(cancelled, SchedulesInput{SchedulesDir: schedDir, StateRoot: stateRoot}); err == nil {
		t.Fatal("expected context error, got nil")
	}
}

func TestSchedules_RemoteTargetsOffline(t *testing.T) {
	t.Parallel()

	schedDir := t.TempDir()
	explicitSID := identifier.MustNewSessionID()
	stickySID := identifier.MustNewSessionID()
	writeScheduleJob(t, schedDir, "remote-explicit", "m4:"+explicitSID)
	writeScheduleJob(t, schedDir, "remote-sticky", schedule.SessionSticky)
	writeScheduleState(t, schedDir, map[string]*schedule.JobState{
		"remote-explicit": {LastSlot: scheduleFixtureNow()},
		"remote-sticky":   {LastSlot: scheduleFixtureNow(), TargetSession: "sfo:" + stickySID},
	})

	findings := doctorFindings(t, SchedulesInput{SchedulesDir: schedDir, StateRoot: t.TempDir()})

	exp := requireSingleFinding(t, findings, "remote-explicit", schedule.ConditionTargetNotCheckableOffline)
	if exp.Detail["host"] != "m4" || exp.Detail["target_session"] != "m4:"+explicitSID {
		t.Errorf("remote-explicit detail = %+v", exp.Detail)
	}
	requireNoFinding(t, findings, "remote-explicit", schedule.ConditionExplicitSessionMissing)
	stk := requireSingleFinding(t, findings, "remote-sticky", schedule.ConditionTargetNotCheckableOffline)
	if stk.Detail["host"] != "sfo" || stk.Detail["target_session"] != "sfo:"+stickySID {
		t.Errorf("remote-sticky detail = %+v", stk.Detail)
	}
	requireNoFinding(t, findings, "remote-sticky", schedule.ConditionStickySessionGone)
}

func TestRenderSchedules(t *testing.T) {
	t.Parallel()

	if rendered := RenderSchedules(nil); rendered != "no scheduled jobs or findings\n" {
		t.Errorf("empty render = %q", rendered)
	}

	rendered := RenderSchedules([]schedule.Finding{
		{JobID: "alpha", Condition: schedule.ConditionJobSummary, Severity: schedule.SeverityInfo, Detail: map[string]string{
			"enabled": "true", "target_mode": "sticky", "target_session": "local:abc",
			"next_fire": "2026-12-07T20:00:00Z", "last_run_status": schedule.StatusSucceeded, "last_run_reason": "quota",
		}},
		{JobID: "alpha", Condition: schedule.ConditionStickySessionGone, Severity: schedule.SeverityWarn, Detail: map[string]string{
			"target_session": "local:gone",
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
		"WARN  sticky_session_gone  job=alpha",
		"target_session=local:gone",
	} {
		if !strings.Contains(rendered, want) {
			t.Errorf("rendered output missing %q:\n%s", want, rendered)
		}
	}
}

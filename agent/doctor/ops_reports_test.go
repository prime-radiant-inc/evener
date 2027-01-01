package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/schedule"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/apilog"
)

// manualHarness registers a launchable manual profile named id.
func manualHarness(t *testing.T, root, id string) {
	t.Helper()
	writeFile(t, filepath.Join(root, "acp-harnesses.toml"), "[[harness]]\nid='"+id+"'\ncommand='/bin/sh'\n")
}

func recordFailure(t *testing.T, root string, d acpdiag.Diagnostic) {
	t.Helper()
	if err := acpdiag.Record(root, d); err != nil {
		t.Fatal(err)
	}
}

func harnessByID(t *testing.T, r HarnessReport, id string) HarnessProfileReport {
	t.Helper()
	for _, p := range r.Profiles {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("report has no profile %q", id)
	return HarnessProfileReport{}
}

func TestHarnessesReportsRecordedFailure(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	manualHarness(t, root, "mine")
	recordFailure(t, root, acpdiag.Diagnostic{ID: "mine", Class: acpdiag.ClassHarnessError, Step: "initialize"})

	report, err := Harnesses(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if report.Root != root {
		t.Errorf("Root = %q, want %q", report.Root, root)
	}
	p := harnessByID(t, report, "mine")
	if !p.Registered || !p.Launchable {
		t.Errorf("mine registered=%v launchable=%v, want both true", p.Registered, p.Launchable)
	}
	if p.LastFailure == nil || p.LastFailure.Class != acpdiag.ClassHarnessError || p.LastFailure.Step != "initialize" {
		t.Errorf("LastFailure = %+v, want the recorded diagnostic", p.LastFailure)
	}
	if p.RecordError != "" {
		t.Errorf("RecordError = %q, want empty", p.RecordError)
	}
}

func TestHarnessesFilter(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	manualHarness(t, root, "mine")

	report, err := Harnesses(root, "mine")
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Profiles) != 1 || report.Profiles[0].ID != "mine" {
		t.Fatalf("profiles = %+v, want only mine", report.Profiles)
	}
	if _, err := Harnesses(root, "nonesuch"); err == nil {
		t.Error("an unknown filter id returned no error")
	}
}

func TestHarnessesShellDiffers(t *testing.T) {
	root := t.TempDir()
	path := t.TempDir()
	t.Setenv("PATH", path)
	manualHarness(t, root, "mine")

	// No record: nothing to differ from.
	report, err := Harnesses(root, "mine")
	if err != nil {
		t.Fatal(err)
	}
	if harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers true with no recorded failure")
	}

	same := acpdiag.Diagnostic{ID: "mine", Class: acpdiag.ClassHarnessError, PATH: path,
		Resolution: acpdiag.Resolution{Command: "/bin/sh"}}
	recordFailure(t, root, same)
	report, _ = Harnesses(root, "mine")
	if harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers true although connector, command, agent path and PATH match")
	}

	other := same
	other.PATH = "/somewhere/else"
	recordFailure(t, root, other)
	report, _ = Harnesses(root, "mine")
	if !harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers false although PATH differs")
	}

	other = same
	other.Resolution.AgentPath = "/usr/bin/other"
	recordFailure(t, root, other)
	report, _ = Harnesses(root, "mine")
	if !harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers false although the agent path differs")
	}

	other = same
	other.Resolution.Command = "/usr/bin/other"
	recordFailure(t, root, other)
	report, _ = Harnesses(root, "mine")
	if !harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers false although the command differs")
	}
}

// The recorded PATH is the one the harness received, which drops relative and
// empty entries; the shell's raw PATH must be compared after the same
// normalization.
func TestHarnessesShellDiffersComparesNormalizedPath(t *testing.T) {
	root := t.TempDir()
	path := t.TempDir()
	t.Setenv("PATH", path+string(os.PathListSeparator))
	manualHarness(t, root, "mine")
	recordFailure(t, root, acpdiag.Diagnostic{ID: "mine", Class: acpdiag.ClassHarnessError, PATH: path,
		Resolution: acpdiag.Resolution{Command: "/bin/sh"}})
	report, err := Harnesses(root, "mine")
	if err != nil {
		t.Fatal(err)
	}
	if harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers true although only a trailing empty PATH entry differs")
	}
}

func TestHarnessesShellDiffersWhenConnectorDiffers(t *testing.T) {
	root := t.TempDir()
	path := t.TempDir()
	t.Setenv("PATH", path)
	manualHarness(t, root, "mine")
	recordFailure(t, root, acpdiag.Diagnostic{ID: "mine", Class: acpdiag.ClassHarnessError, PATH: path,
		Resolution: acpdiag.Resolution{Command: "/bin/sh", Connector: "/old/connector"}})
	report, err := Harnesses(root, "mine")
	if err != nil {
		t.Fatal(err)
	}
	if !harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers false although the connector differs")
	}
}

func TestHarnessesShellDiffersReadsLegacyManualAgentPathAsCommand(t *testing.T) {
	root, path := t.TempDir(), t.TempDir()
	t.Setenv("PATH", path)
	manualHarness(t, root, "mine")
	legacy := acpdiag.Diagnostic{ID: "mine", Class: acpdiag.ClassHarnessError, PATH: path,
		Resolution: acpdiag.Resolution{Source: "manual", AgentPath: "/bin/sh"}}

	recordFailure(t, root, legacy)
	report, err := Harnesses(root, "mine")
	if err != nil {
		t.Fatal(err)
	}
	if harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers true although the legacy manual command matches")
	}

	changedCommand := legacy
	changedCommand.Resolution.AgentPath = "/usr/bin/other"
	recordFailure(t, root, changedCommand)
	report, _ = Harnesses(root, "mine")
	if !harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers false although the legacy manual command differs")
	}

	changedConnector := legacy
	changedConnector.Resolution.Connector = "/old/connector"
	recordFailure(t, root, changedConnector)
	report, _ = Harnesses(root, "mine")
	if !harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers false although the connector differs from a legacy manual record")
	}

	changedPath := legacy
	changedPath.PATH = "/somewhere/else"
	recordFailure(t, root, changedPath)
	report, _ = Harnesses(root, "mine")
	if !harnessByID(t, report, "mine").ShellDiffers {
		t.Error("ShellDiffers false although PATH differs from a legacy manual record")
	}

	t.Run("historical agent path stays unknown", func(t *testing.T) {
		nativeRoot := t.TempDir()
		writeFile(t, filepath.Join(nativeRoot, "acp-harnesses.toml"), "[[harness]]\nid='opencode'\ncommand='/bin/sh'\n")
		recordFailure(t, nativeRoot, acpdiag.Diagnostic{ID: "opencode", Class: acpdiag.ClassHarnessError, PATH: path,
			Resolution: acpdiag.Resolution{Source: "manual", AgentPath: "/bin/sh"}})
		nativeReport, err := Harnesses(nativeRoot, "opencode")
		if err != nil {
			t.Fatal(err)
		}
		native := harnessByID(t, nativeReport, "opencode")
		if native.Resolution.AgentPath == "" {
			t.Fatal("native override did not identify an agent path")
		}
		if native.ShellDiffers {
			t.Error("ShellDiffers true against an unknown historical agent path")
		}
	})
}

func TestHarnessesUnreadableRecordKeepsOtherProfiles(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	manualHarness(t, root, "mine")
	dir := filepath.Join(root, "harness-diagnostics")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "mine.json"), `{"id":"mine","cla`)

	report, err := Harnesses(root, "")
	if err != nil {
		t.Fatal(err)
	}
	p := harnessByID(t, report, "mine")
	if p.RecordError == "" || p.LastFailure != nil {
		t.Errorf("RecordError=%q LastFailure=%v, want an error and no failure", p.RecordError, p.LastFailure)
	}
	if len(report.Profiles) < 2 {
		t.Errorf("profiles = %d, want the other profiles still reported", len(report.Profiles))
	}
}

func TestHarnessReportSummaryDropsDetail(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	manualHarness(t, root, "mine")
	recordFailure(t, root, acpdiag.Diagnostic{
		ID: "mine", Class: acpdiag.ClassHarnessError, PATH: "path-marker", Account: "account-marker",
		DeclaredEnv: []acpdiag.EnvName{{Name: "env-marker", Set: true}},
		Peer:        &acpdiag.PeerError{Message: "peer-marker"}, Stderr: "stderr-marker",
	})
	report, err := Harnesses(root, "mine")
	if err != nil {
		t.Fatal(err)
	}

	summary := report.Summary()
	got := harnessByID(t, summary, "mine").LastFailure
	if got == nil || got.Class != acpdiag.ClassHarnessError {
		t.Fatalf("summary LastFailure = %+v, want the class kept", got)
	}
	if got.PATH != "" || got.Account != "" || got.DeclaredEnv != nil || got.Peer != nil || got.Stderr != "" {
		t.Errorf("summary kept Detail fields: %+v", got)
	}
	if harnessByID(t, report, "mine").LastFailure.Stderr == "" {
		t.Error("Summary mutated the original report")
	}
}

func TestRenderHarnessesShowsResolutionFacts(t *testing.T) {
	report := HarnessReport{Root: "/root-marker", Profiles: []HarnessProfileReport{{
		ID: "mine", Registered: true,
		Resolution: acpdiag.Resolution{
			Connector: "/connector-marker", AgentPath: "/agent-marker", Command: "/command-marker",
			Missing:       &acpprofile.MissingFact{Program: "program-marker", Install: "install-marker"},
			Shadowed:      []acpprofile.Candidate{{Program: "agent", Path: "/shadowed-marker", State: acpprofile.CandidateShadowed}},
			RegistryError: "registry-error-marker",
		},
	}}}
	text := RenderHarnesses(report)
	for _, marker := range []string{"/connector-marker", "/agent-marker", "/command-marker", "program-marker", "install-marker", "/shadowed-marker", "registry-error-marker"} {
		if !strings.Contains(text, marker) {
			t.Errorf("render omits %q:\n%s", marker, text)
		}
	}
}

// With no recorded failure the output names the records root a second time, so
// an empty history is distinguishable from a root that was never read.
func TestRenderHarnessesNamesRecordsRootWhenNoFailureIsRecorded(t *testing.T) {
	empty := HarnessReport{Root: "/root-marker", Profiles: []HarnessProfileReport{{ID: "mine", Registered: true, Launchable: true}}}
	if got := strings.Count(RenderHarnesses(empty), "/root-marker"); got < 2 {
		t.Errorf("root named %d times with no records, want at least 2", got)
	}
	failed := empty
	failed.Profiles = []HarnessProfileReport{{ID: "mine", Registered: true, Launchable: true,
		LastFailure: &acpdiag.Diagnostic{ID: "mine", Class: acpdiag.ClassHarnessError}}}
	if got := strings.Count(RenderHarnesses(failed), "/root-marker"); got != 1 {
		t.Errorf("root named %d times with a record, want 1", got)
	}
}

func TestHarnessesPiFullModeVersionFloor(t *testing.T) {
	root := t.TempDir()
	bin := t.TempDir()
	t.Setenv("PATH", bin)

	writeExec := func(name, body string) {
		t.Helper()
		p := filepath.Join(bin, name)
		if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeExec("pi-acp", "#!/bin/sh\nexit 0\n")
	writeExec("node", "#!/bin/sh\nexit 0\n")
	writeExec("pi", "#!/bin/sh\necho 'pi 0.9.4'\n")
	writeFile(t, filepath.Join(root, "acp-harnesses.toml"), "[[harness]]\nid='pi'\n\n[mcp.pi]\nmode='full'\n")

	report, err := Harnesses(root, "pi")
	if err != nil {
		t.Fatal(err)
	}
	p := harnessByID(t, report, "pi")
	if p.MCPMode != acpprofile.MCPModeFull {
		t.Fatalf("MCPMode = %q, want %q", p.MCPMode, acpprofile.MCPModeFull)
	}
	if p.Launchable || report.AllLaunchable() {
		t.Fatalf("expected pi 0.9.4 in full mode to be unlaunchable: %+v", p)
	}
	if p.FullModeError == "" {
		t.Fatalf("expected non-empty FullModeError for pi 0.9.4 in full mode")
	}

	writeExec("pi", "#!/bin/sh\necho 'pi 1.10.0'\n")
	report, err = Harnesses(root, "pi")
	if err != nil {
		t.Fatal(err)
	}
	p = harnessByID(t, report, "pi")
	if !p.Launchable || !report.AllLaunchable() || p.FullModeError != "" {
		t.Fatalf("expected pi 1.10.0 in full mode to be launchable with no error, got %+v", p)
	}

	// Manual explicit-command pi profile with PI_ACP_PI_BIN honors PI_ACP_PI_BIN
	// just like piFullAdapter.prepareLaunch (even when PATH has a newer pi).
	oldOverride := filepath.Join(t.TempDir(), "pi-override")
	if err := os.WriteFile(oldOverride, []byte("#!/bin/sh\necho 'pi 0.9.2'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_ACP_PI_BIN", oldOverride)
	writeFile(t, filepath.Join(root, "acp-harnesses.toml"),
		"[[harness]]\nid='pi'\ncommand='"+filepath.Join(bin, "pi-acp")+"'\nenv=['PI_ACP_PI_BIN']\n\n[mcp.pi]\nmode='full'\n")
	report, err = Harnesses(root, "pi")
	if err != nil {
		t.Fatal(err)
	}
	p = harnessByID(t, report, "pi")
	if p.Launchable || report.AllLaunchable() || p.FullModeError == "" {
		t.Fatalf("expected manual pi with PI_ACP_PI_BIN=0.9.2 to be unlaunchable, got %+v", p)
	}
}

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

func TestLifecycleReturnsValidatedMachines(t *testing.T) {
	machines := Lifecycle()
	if len(machines) != len(appwire.LifecycleMachines()) {
		t.Fatalf("Lifecycle() returned %d machines, registry has %d", len(machines), len(appwire.LifecycleMachines()))
	}
	for _, machine := range machines {
		if err := machine.Validate(); err != nil {
			t.Errorf("%q.Validate(): %v", machine.Kind, err)
		}
	}
}

func TestRenderLifecycleNamesEveryMachineAndState(t *testing.T) {
	machines := Lifecycle()
	text := RenderLifecycle(machines)
	for _, machine := range machines {
		if !strings.Contains(text, string(machine.Kind)) {
			t.Errorf("render omits machine %q", machine.Kind)
		}
		for _, state := range machine.States {
			if !strings.Contains(text, state.Name) {
				t.Errorf("render omits state %q of %q", state.Name, machine.Kind)
			}
		}
		if len(machine.Transitions) > 0 && !strings.Contains(text, "transitions:") {
			t.Errorf("render omits transitions for %q", machine.Kind)
		}
	}
}

// Each test below cancels from inside one reader stage (the context reports
// Canceled after Allow polls, so the cancel lands mid-scan with no sleeps) and
// asserts the stage stopped with the cancellation error instead of finishing.

func cancelMidRead(allow int32) *agenttest.CountdownContext {
	return &agenttest.CountdownContext{Context: context.Background(), Allow: allow}
}

func manyUserTurns(n int) []schema.Turn {
	turns := make([]schema.Turn, n)
	for i := range turns {
		turns[i] = schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("x")}})
	}
	return turns
}

func TestReadersCancelMidRead(t *testing.T) {
	transcriptFixture := func(t *testing.T) (base, sid string) {
		t.Helper()
		base = t.TempDir()
		sid = newSessionsTestSID(t)
		writeAuditSession(t, stateHomeBucket(base, hash1), sid, manyUserTurns(200), nil)
		return base, sid
	}
	healthJobsFixture := func(t *testing.T) (base, sid string) {
		t.Helper()
		base = t.TempDir()
		sid = newSessionsTestSID(t)
		var jobs []jobstore.Event
		for i := range 100 {
			jobs = append(jobs, fiveRunTimeoutJobsFor(fmt.Sprintf("%s_%d", sid, i))...)
		}
		writeAuditSession(t, stateHomeBucket(base, hash1), sid, manyUserTurns(1), jobs)
		return base, sid
	}
	apiLogFixture := func(t *testing.T) (base, sid string) {
		t.Helper()
		base = t.TempDir()
		sid = newSessionsTestSID(t)
		var records []apilog.APILogRecord
		for i := range 200 {
			records = append(records, doctorAttempt(fmt.Sprintf("ag_%d", i), 1, apilog.AttemptSuccess, 10, 100, 20, 30, 5, 0))
		}
		writeRichSession(t, stateHomeBucket(base, hash1), sid, nil, records, schema.SessionMeta{})
		return base, sid
	}
	sessionsJobsFixture := func(t *testing.T) (base, sid string) {
		t.Helper()
		base = t.TempDir()
		sid = newSessionsTestSID(t)
		var jobs []jobstore.Event
		for i := range 100 {
			jobs = append(jobs, fiveRunTimeoutJobsFor(fmt.Sprintf("%s_%d", sid, i))...)
		}
		writeSessionsFixtureSession(t, stateHomeBucket(base, hash1), sid,
			transcript.Header{CreatedAt: time.Now(), Model: "m"}, nil, schema.SessionMeta{Model: "m"}, jobs, time.Now())
		return base, sid
	}
	sessionsDelegateFixture := func(t *testing.T) (base, sid string) {
		t.Helper()
		base = t.TempDir()
		bucket := stateHomeBucket(base, hash1)
		sid = newSessionsTestSID(t)
		writeSessionsFixtureSession(t, bucket, sid,
			transcript.Header{CreatedAt: time.Now(), Model: "m"}, nil, schema.SessionMeta{Model: "m"}, nil, time.Now())
		writeDelegateEventsPerLine(t, filepath.Join(bucket, "sessions", sid, "delegates.jsonl"), manyDelegateEvents(sid, 200))
		return base, sid
	}
	treeJobsFixture := func(t *testing.T) (base, rootSID string) {
		t.Helper()
		base, rootSID = treeFixture(t)
		bucket := stateHomeBucket(base, hash1)
		writeJobsEvents(t, filepath.Join(bucket, "sessions", rootSID, "jobs.jsonl"), manyJobsEvents(rootSID, 100))
		return base, rootSID
	}
	jobsJournalFixture := func(t *testing.T) (base, sid string) {
		t.Helper()
		base = t.TempDir()
		bucket := stateHomeBucket(base, hash1)
		sid = sidA
		writeSession(t, bucket, sid)
		writeJobsEvents(t, filepath.Join(bucket, "sessions", sid, "jobs.jsonl"), manyJobsEvents(sid, 100))
		return base, sid
	}
	jobsDelegateFixture := func(t *testing.T) (base, sid string) {
		t.Helper()
		base = t.TempDir()
		bucket := stateHomeBucket(base, hash1)
		sid = sidA
		writeSession(t, bucket, sid)
		writeDelegateEventsPerLine(t, filepath.Join(bucket, "sessions", sid, "delegates.jsonl"), manyDelegateEvents(sid, 200))
		return base, sid
	}
	sessionsTranscriptFixture := func(t *testing.T) (base, sid string) {
		t.Helper()
		base = t.TempDir()
		bucket := stateHomeBucket(base, hash1)
		sid = newSessionsTestSID(t)
		writeSessionsFixtureSession(t, bucket, sid,
			transcript.Header{CreatedAt: time.Now(), Model: "m"}, manyUserTurns(200), schema.SessionMeta{Model: "m"}, nil, time.Now())
		return base, sid
	}

	for _, tc := range []struct {
		name    string
		fixture func(t *testing.T) (base, sid string)
		read    func(t *testing.T, ctx context.Context, base, sid string) error
	}{
		{
			name:    "TranscriptHealth stops on a cancelled transcript read",
			fixture: transcriptFixture,
			read: func(t *testing.T, ctx context.Context, base, sid string) error {
				_, err := TranscriptHealth(ctx, base, sid)
				return err
			},
		},
		{
			name:    "TranscriptHealth stops on a cancelled jobs read",
			fixture: healthJobsFixture,
			read: func(t *testing.T, ctx context.Context, base, sid string) error {
				_, err := TranscriptHealth(ctx, base, sid)
				return err
			},
		},
		{
			name:    "APILog stops on a cancelled api-log decode",
			fixture: apiLogFixture,
			read: func(t *testing.T, ctx context.Context, base, sid string) error {
				_, err := APILog(ctx, base, sid, APILogOpts{SummaryOnly: true})
				return err
			},
		},
		{
			name:    "APIHealth stops on a cancelled api-log decode",
			fixture: apiLogFixture,
			read: func(t *testing.T, ctx context.Context, base, sid string) error {
				_, err := APIHealth(ctx, base, sid)
				return err
			},
		},
		{
			name:    "ListSessions stops on a cancelled jobs read",
			fixture: sessionsJobsFixture,
			read: func(t *testing.T, ctx context.Context, base, sid string) error {
				_, err := ListSessions(ctx, base, SessionsOpts{})
				return err
			},
		},
		{
			// One batch line per event: the countdown context fires once its allowed
			// observations run out, and a line-per-event journal gives the scan a
			// cancellation checkpoint per line — however few underlying reads the
			// scan pays — instead of one per buffer fill.
			name:    "ListSessions stops on a cancelled delegate journal read",
			fixture: sessionsDelegateFixture,
			read: func(t *testing.T, ctx context.Context, base, sid string) error {
				_, err := ListSessions(ctx, base, SessionsOpts{})
				return err
			},
		},
		{
			// RunAudit's per-session health read honors cancellation mid-transcript.
			name:    "RunAudit stops on a cancelled health read",
			fixture: transcriptFixture,
			read: func(t *testing.T, ctx context.Context, base, sid string) error {
				res, err := RunAudit(ctx, base, mustParseFixtureRunbook(t), AuditOpts{Sessions: []string{sid}})
				if errors.Is(err, context.Canceled) && (res.SessionsChecked != 0 || len(res.Unreadable) != 0) {
					t.Errorf("cancelled audit returned partial result: %+v", res)
				}
				return err
			},
		},
		{
			// The tree sweep reads each node's jobs journal and delegate cache with the
			// caller's ctx, so a cancelled walk stops instead of running to its depth and
			// fan-out limits.
			name:    "Tree stops on a cancelled node scan",
			fixture: treeJobsFixture,
			read: func(t *testing.T, ctx context.Context, base, sid string) error {
				_, err := Tree(ctx, base, sid, TreeOpts{})
				return err
			},
		},
		{
			// The jobs report reads both journals — jobs.jsonl and the session's
			// delegates.jsonl — with the caller's ctx.
			name:    "Jobs stops on a cancelled jobs read",
			fixture: jobsJournalFixture,
			read: func(t *testing.T, ctx context.Context, base, sid string) error {
				_, err := Jobs(ctx, base, sid, JobOpts{})
				return err
			},
		},
		{
			// An empty jobs journal costs two polls, so the countdown below can only
			// run out inside the delegate read.
			name:    "Jobs stops on a cancelled delegate journal read",
			fixture: jobsDelegateFixture,
			read: func(t *testing.T, ctx context.Context, base, sid string) error {
				_, err := Jobs(ctx, base, sid, JobOpts{})
				return err
			},
		},
		{
			// The watches report reads jobs.jsonl — where watch_send_* events live — with
			// the caller's ctx.
			name:    "Watches stops on a cancelled jobs read",
			fixture: jobsJournalFixture,
			read: func(t *testing.T, ctx context.Context, base, sid string) error {
				_, err := Watches(ctx, base, sid, WatchOpts{})
				return err
			},
		},
		{
			// Count reads the transcript with the caller's ctx.
			name:    "Count stops on a cancelled transcript read",
			fixture: transcriptFixture,
			read: func(t *testing.T, ctx context.Context, base, sid string) error {
				_, err := Count(ctx, base, sid, "read_file")
				return err
			},
		},
		{
			// Transcript reads the transcript with the caller's ctx.
			name:    "Transcript stops on a cancelled transcript read",
			fixture: transcriptFixture,
			read: func(t *testing.T, ctx context.Context, base, sid string) error {
				_, err := Transcript(ctx, base, sid, TranscriptOpts{})
				return err
			},
		},
		{
			// Cancellation arriving while a session's transcript is being decoded stops
			// the census with the cancellation error, even when that session is the last
			// one (no later between-session check exists to catch it).
			name:    "ListSessions stops on a cancelled session read",
			fixture: sessionsTranscriptFixture,
			read: func(t *testing.T, ctx context.Context, base, sid string) error {
				res, err := ListSessions(ctx, base, SessionsOpts{})
				if errors.Is(err, context.Canceled) && (len(res.Sessions) != 0 || len(res.Unreadable) != 0) {
					t.Errorf("cancelled census returned partial data: %+v", res)
				}
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, sid := tc.fixture(t)
			if err := tc.read(t, cancelMidRead(20), base, sid); !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
		})
	}
}

// A ctx already cancelled before the walk begins stops it without reading
// anything.
func TestTreeAlreadyCancelledContext(t *testing.T) {
	base, rootSID := treeFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	node, err := Tree(ctx, base, rootSID, TreeOpts{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if node.SessionID != "" || len(node.Children) != 0 {
		t.Errorf("cancelled tree returned partial node: %+v", node)
	}
}

// The tree's per-node delegate read honours the caller's ctx. The session's
// journal holds only a delegate owned by another session, so the read happens
// but yields no children for the root — nothing after it checks ctx, which
// isolates this seam from the walk's own per-node and per-child checks.
func TestTreeCancelDuringDelegateRead(t *testing.T) {
	base, sid := childlessTreeFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	restore := delegateJournalRead
	delegateJournalRead = func(string) { cancel() }
	t.Cleanup(func() { delegateJournalRead = restore })

	node, err := Tree(ctx, base, sid, TreeOpts{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if node.SessionID != "" || len(node.Children) != 0 {
		t.Errorf("cancelled tree returned partial node: %+v", node)
	}
}

// A depth-limited walk still reads the child's own delegates journal to decide
// whether to record the depth-limit note, and that read honours the caller's
// ctx. The child lives in another bucket and holds its own journal, so its
// read is a cache miss that reaches the scan's checkpoints; the hook cancels
// on exactly that read, leaving nothing after it able to notice the cancel.
func TestTreeCancelDuringDepthLimitNote(t *testing.T) {
	base, rootSID := treeFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	childDelegates := filepath.Join(stateHomeBucket(base, hash2), "sessions", childSID, "delegates.jsonl")
	writeDelegateEvents(t, childDelegates, manyDelegateEvents(childSID, 100))
	restore := delegateJournalRead
	delegateJournalRead = func(path string) {
		if path == childDelegates {
			cancel()
		}
	}
	t.Cleanup(func() { delegateJournalRead = restore })

	node, err := Tree(ctx, base, rootSID, TreeOpts{Depth: 1})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if node.SessionID != "" || len(node.Children) != 0 {
		t.Errorf("cancelled tree returned partial node: %+v", node)
	}
}

// childlessTreeFixture writes a session whose delegates journal really exists
// (so a delegate read is paid) but records no delegate the session owns, so
// the tree walk has no children to expand after the read.
func childlessTreeFixture(t *testing.T) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid = sidA
	writeSession(t, bucket, sid)
	writeDelegateEvents(t, filepath.Join(bucket, "sessions", sid, "delegates.jsonl"), []delegatestore.Event{
		{Kind: delegatestore.EventDelegateCreated, DelegateID: "delOther", Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
			ChildSessionID: sidB, TranscriptRef: "proj:" + hash1 + ":" + sidB,
			OwnerSessionID: sidB, VisibleSessionID: sidB, Task: "another session's delegate",
			AgentType: "explorer", ToolNameCeiling: []string{"communicate"}, Resumable: true,
		}}},
	})
	return base, sid
}

// manyDelegateEvents builds n one-delegate-per-event records for a session, so
// a journal scan has a cancellation checkpoint per batch line however few
// underlying reads it pays.
func manyDelegateEvents(sid string, n int) []delegatestore.Event {
	events := make([]delegatestore.Event, 0, n)
	for i := range n {
		child := fmt.Sprintf("%s%d", sid[:len(sid)-4], i)
		events = append(events, delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: fmt.Sprintf("del%d", i),
			Created: &delegatestore.DelegateCreated{Descriptor: delegatestore.Descriptor{
				ChildSessionID: child, TranscriptRef: "proj:" + hash1 + ":" + child,
				OwnerSessionID: sid, VisibleSessionID: sid,
				Task: "t", AgentType: "explorer", ToolNameCeiling: []string{"communicate"}, Resumable: true,
			}}})
	}
	return events
}

// writeDelegateEventsPerLine appends each event as its own batch line, so a
// scan that passes the 64 KiB read buffer still pays a cancellation
// checkpoint per event. writeDelegateEvents' single AppendBatch would put
// them all on one line, and the countdown could only fire once per buffer
// fill.
func writeDelegateEventsPerLine(t testing.TB, delegatesPath string, events []delegatestore.Event) {
	t.Helper()
	store, err := delegatestore.Open(delegatesPath)
	if err != nil {
		t.Fatal(err)
	}
	state, err := delegatestore.Fold(nil)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	for _, event := range events {
		_, state, err = store.AppendBatch(state, []delegatestore.Event{event})
		if err != nil {
			_ = store.Close()
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

// manyJobsEvents builds n finished jobs for one session, one event per line in
// the journal, so a jobs scan pays a cancellation checkpoint per job.
func manyJobsEvents(sid string, n int) []jobstore.Event {
	events := make([]jobstore.Event, 0, n*2)
	exitOK := 0
	for i := range n {
		id := fmt.Sprintf("job_%s_%d", sid, i)
		events = append(events,
			jobstore.Event{Kind: jobstore.EventJobStarted, JobID: id, Type: jobstore.JobShell, Command: "x",
				OwnerSessionID: sid, VisibleToSession: sid, StartedAt: &jobStartedAt},
			jobstore.Event{Kind: jobstore.EventJobFinished, JobID: id, Status: jobstore.StatusCompleted,
				ExitCode: &exitOK, EndedAt: &jobEndedAt},
		)
	}
	return events
}

func plainTurn(kind schema.TurnKind, text string) schema.Turn {
	return schema.NewTurn(kind, llm.User(text))
}

// reservedTurn is a client-authored turn as the daemon persists it: the
// mutation that authored it, plus the turn id the daemon reserved for it.
func reservedTurn(kind schema.TurnKind, text, stableTurnID string) schema.Turn {
	turn := plainTurn(kind, text)
	turn.ClientMutationID = "cm-" + stableTurnID
	turn.StableTurnID = stableTurnID
	return turn
}

// A session that reserved a turn id before the reservation namespace existed
// persisted a StableTurnID like "turn_11" — inside the namespace the
// transcript's own entry-index numbering owns — so a reseed publishes that id
// for two different turns. The sweep names those sessions and leaves alone the
// ones whose reserved ids are namespaced ("turn_mN") or absent.
func TestScanTurnIDs_NamesOnlyTheSessionsCarryingEntryIndexReservedIDs(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeRichSession(t, bucket, sidA, []schema.Turn{
		plainTurn(schema.TurnUserInput, "first ask"),
		plainTurn(schema.TurnAssistant, "answer"),
		reservedTurn(schema.TurnUserInput, "second ask", "turn_11"),
	}, nil, schema.SessionMeta{})
	writeRichSession(t, bucket, sidB, []schema.Turn{
		reservedTurn(schema.TurnUserInput, "first ask", "turn_m2"),
		plainTurn(schema.TurnAssistant, "answer"),
		plainTurn(schema.TurnUserInput, "second ask"),
	}, nil, schema.SessionMeta{})

	scan, err := ScanTurnIDs(context.Background(), base, TurnIDOpts{})
	if err != nil {
		t.Fatalf("ScanTurnIDs: %v", err)
	}
	if scan.SessionsScanned != 2 {
		t.Errorf("SessionsScanned = %d, want 2", scan.SessionsScanned)
	}
	if len(scan.Unreadable) != 0 {
		t.Errorf("Unreadable = %#v, want none", scan.Unreadable)
	}
	if len(scan.Sessions) != 1 {
		t.Fatalf("Sessions = %#v, want exactly the session carrying turn_11 (%s)", scan.Sessions, sidA)
	}
	found := scan.Sessions[0]
	if found.SessionID != sidA {
		t.Errorf("SessionID = %q, want %q", found.SessionID, sidA)
	}
	if want := "proj:" + hash1 + ":" + sidA; found.TranscriptRef != want {
		t.Errorf("TranscriptRef = %q, want %q", found.TranscriptRef, want)
	}
	if want := filepath.Join(bucket, "sessions", sidA+".transcript.jsonl"); found.TranscriptPath != want {
		t.Errorf("TranscriptPath = %q, want %q", found.TranscriptPath, want)
	}
	want := []ReservedTurn{{TurnID: "turn_11", EntryIndex: 3, Kind: string(schema.TurnUserInput)}}
	if !reflect.DeepEqual(found.ReservedTurns, want) {
		t.Errorf("ReservedTurns = %#v, want %#v", found.ReservedTurns, want)
	}
}

// The sweep answers for the whole state root, not one bucket, and it answers in
// a stable order so two runs produce the same list to hand to a human.
func TestScanTurnIDs_SweepsEveryBucketInAStableOrder(t *testing.T) {
	base := t.TempDir()
	one := stateHomeBucket(base, hash1)
	two := stateHomeBucket(base, hash2)
	writeRichSession(t, one, sidA, []schema.Turn{
		reservedTurn(schema.TurnUserInput, "ask", "turn_4"),
	}, nil, schema.SessionMeta{})
	writeRichSession(t, two, sidC, []schema.Turn{
		reservedTurn(schema.TurnUserInput, "ask", "turn_1"),
	}, nil, schema.SessionMeta{})

	scan, err := ScanTurnIDs(context.Background(), base, TurnIDOpts{})
	if err != nil {
		t.Fatalf("ScanTurnIDs: %v", err)
	}
	got := []string{}
	for _, s := range scan.Sessions {
		got = append(got, s.TranscriptRef)
	}
	want := []string{"proj:" + hash1 + ":" + sidA, "proj:" + hash2 + ":" + sidC}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("swept refs = %v, want %v", got, want)
	}
	if scan.SessionsScanned != 2 {
		t.Errorf("SessionsScanned = %d, want 2", scan.SessionsScanned)
	}
}

// A reserved id lands on whatever turn the mutation authored — a queued input,
// a steer, or the diagnostic turn a failed mutation records — and the reader
// that reseeds a session honors the persisted id whatever kind of turn carries
// it. So the sweep is kind-agnostic and reports the kind as evidence.
func TestScanTurnIDs_FindsReservedIDsOnEveryKindOfAuthoredTurn(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeRichSession(t, bucket, sidA, []schema.Turn{
		plainTurn(schema.TurnUserInput, "first ask"),
		reservedTurn(schema.TurnSteering, "look here", "turn_7"),
		reservedTurn(schema.TurnFailure, "provider refused", "turn_9"),
	}, nil, schema.SessionMeta{})

	scan, err := ScanTurnIDs(context.Background(), base, TurnIDOpts{})
	if err != nil {
		t.Fatalf("ScanTurnIDs: %v", err)
	}
	if len(scan.Sessions) != 1 {
		t.Fatalf("Sessions = %#v, want the one session", scan.Sessions)
	}
	want := []ReservedTurn{
		{TurnID: "turn_7", EntryIndex: 2, Kind: string(schema.TurnSteering)},
		{TurnID: "turn_9", EntryIndex: 3, Kind: string(schema.TurnFailure)},
	}
	if !reflect.DeepEqual(scan.Sessions[0].ReservedTurns, want) {
		t.Errorf("ReservedTurns = %#v, want %#v", scan.Sessions[0].ReservedTurns, want)
	}
}

// An empty state root is a clean answer, not an error: nothing to scan, nothing
// affected.
func TestScanTurnIDs_EmptyStateDir(t *testing.T) {
	scan, err := ScanTurnIDs(context.Background(), t.TempDir(), TurnIDOpts{})
	if err != nil {
		t.Fatalf("ScanTurnIDs: %v", err)
	}
	if scan.SessionsScanned != 0 || len(scan.Sessions) != 0 || len(scan.Unreadable) != 0 {
		t.Errorf("scan of an empty state root = %#v, want an empty sweep", scan)
	}
}

// A session with meta but no transcript persisted no turn ids at all, so it is
// not a session the sweep can or should answer for.
func TestScanTurnIDs_SkipsSessionsWithNoTranscript(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeFile(t, filepath.Join(bucket, "sessions", sidA+".meta.json"), `{"id":"`+sidA+`"}`)

	scan, err := ScanTurnIDs(context.Background(), base, TurnIDOpts{})
	if err != nil {
		t.Fatalf("ScanTurnIDs: %v", err)
	}
	if scan.SessionsScanned != 0 || len(scan.Sessions) != 0 || len(scan.Unreadable) != 0 {
		t.Errorf("scan = %#v, want a session with no transcript to be no session at all", scan)
	}
}

// A transcript this build cannot decode leaves the session's status UNKNOWN.
// Reporting it as clean would be the dangerous lie — the sweep exists to decide
// which sessions get deleted — so it lands in its own list, named, with the
// decode error, and the rest of the sweep still finishes.
func TestScanTurnIDs_ReportsUnreadableTranscriptsInsteadOfCallingThemClean(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeRichSession(t, bucket, sidA, []schema.Turn{
		reservedTurn(schema.TurnUserInput, "ask", "turn_3"),
	}, nil, schema.SessionMeta{})
	writeFile(t, filepath.Join(bucket, "sessions", sidB+".transcript.jsonl"),
		`{"kind":"header","format_version":2,"session_id":"`+sidB+`"}`+"\n"+
			`{"kind":"entry","seq":1,"turn":{"kind":"USER_INPUT","invented_field":true}}`+"\n")

	scan, err := ScanTurnIDs(context.Background(), base, TurnIDOpts{})
	if err != nil {
		t.Fatalf("ScanTurnIDs: %v", err)
	}
	if scan.SessionsScanned != 2 {
		t.Errorf("SessionsScanned = %d, want 2", scan.SessionsScanned)
	}
	if len(scan.Sessions) != 1 || scan.Sessions[0].SessionID != sidA {
		t.Errorf("Sessions = %#v, want just %s — an unreadable transcript is not a clean one", scan.Sessions, sidA)
	}
	if len(scan.Unreadable) != 1 {
		t.Fatalf("Unreadable = %#v, want the undecodable session %s", scan.Unreadable, sidB)
	}
	unreadable := scan.Unreadable[0]
	if unreadable.SessionID != sidB {
		t.Errorf("unreadable SessionID = %q, want %q", unreadable.SessionID, sidB)
	}
	if !strings.Contains(unreadable.Error, "invented_field") {
		t.Errorf("unreadable Error = %q, want the decode failure that made it unreadable", unreadable.Error)
	}
}

func TestRenderTurnIDScan_ShowsAffectedAndUnreadableSessions(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeRichSession(t, bucket, sidA, []schema.Turn{
		plainTurn(schema.TurnUserInput, "first ask"),
		plainTurn(schema.TurnAssistant, "answer"),
		reservedTurn(schema.TurnUserInput, "second ask", "turn_11"),
	}, nil, schema.SessionMeta{})
	writeFile(t, filepath.Join(bucket, "sessions", sidB+".transcript.jsonl"),
		`{"kind":"header","format_version":2,"session_id":"`+sidB+`"}`+"\n"+
			`{"kind":"entry","seq":1,"turn":{"kind":"USER_INPUT","invented_field":true}}`+"\n")
	writeRichSession(t, stateHomeBucket(base, hash2), sidC, []schema.Turn{
		plainTurn(schema.TurnAssistant, "nothing reserved"),
	}, nil, schema.SessionMeta{})
	scan, err := ScanTurnIDs(context.Background(), base, TurnIDOpts{})
	if err != nil {
		t.Fatalf("ScanTurnIDs: %v", err)
	}
	if scan.SessionsScanned != 3 || len(scan.Sessions) != 1 || len(scan.Unreadable) != 1 {
		t.Fatalf("scan = %+v, want 3 scanned, 1 affected, 1 unreadable", scan)
	}
	got := RenderTurnIDScan(scan)
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if wantHeader := "scanned 3 sessions under " + scan.StateBase; lines[0] != wantHeader {
		t.Errorf("rendered sweep header = %q, want %q:\n%s", lines[0], wantHeader, got)
	}
	for _, want := range []string{
		"1 session",
		"proj:" + hash1 + ":" + sidA,
		"turn_11",
		"entry 3",
		"USER_INPUT",
		"proj:" + hash1 + ":" + sidB,
		scan.Unreadable[0].Error,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("rendered sweep missing %q:\n%s", want, got)
		}
	}
	localBase := t.TempDir()
	writeFile(t, filepath.Join(localBase, "sessions", sidB+".transcript.jsonl"),
		`{"kind":"header","format_version":2,"session_id":"`+sidB+`"}`+"\n"+
			`{"kind":"entry","seq":1,"turn":{"kind":"USER_INPUT","invented_field":true}}`+"\n")
	localScan, err := ScanTurnIDs(context.Background(), localBase, TurnIDOpts{})
	if err != nil {
		t.Fatalf("ScanTurnIDs(local): %v", err)
	}
	localOut := RenderTurnIDScan(localScan)
	for _, want := range []string{"local:" + sidB, localScan.Unreadable[0].Error} {
		if !strings.Contains(localOut, want) {
			t.Errorf("rendered local sweep missing %q:\n%s", want, localOut)
		}
	}
}

func TestRenderTurnIDScan_CleanSweepShowsScannedCountAndStatus(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	for _, bucket := range []struct {
		hash string
		sid  string
	}{
		{hash: hash1, sid: sidA},
		{hash: hash2, sid: sidB},
		{hash: "Project-three-0123456789", sid: sidC},
		{hash: "Project-four-0123456789", sid: sidA},
	} {
		writeRichSession(t, stateHomeBucket(base, bucket.hash), bucket.sid, []schema.Turn{
			plainTurn(schema.TurnAssistant, "nothing reserved"),
		}, nil, schema.SessionMeta{})
	}
	scan, err := ScanTurnIDs(context.Background(), base, TurnIDOpts{})
	if err != nil {
		t.Fatalf("ScanTurnIDs: %v", err)
	}
	if scan.SessionsScanned != 4 || len(scan.Sessions) != 0 || len(scan.Unreadable) != 0 {
		t.Fatalf("scan = %+v, want a clean 4-session sweep", scan)
	}
	got := RenderTurnIDScan(scan)
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if wantHeader := "scanned 4 sessions under " + scan.StateBase; lines[0] != wantHeader {
		t.Errorf("rendered sweep header = %q, want %q:\n%s", lines[0], wantHeader, got)
	}
	if len(lines) < 2 {
		t.Errorf("clean sweep must state a status beyond the header; got:\n%s", got)
	} else if !strings.Contains(lines[1], "no session") {
		t.Errorf("rendered clean sweep must say no session is affected:\n%s", got)
	}
}

// TestScanTurnIDs_LegacyBucketNamesSessionAndReportsRealRoot verifies that a
// legacy-named bucket (a directory name identifier.ValidateProjectID
// rejects — "0123456789abcdef" has no readable-portion/suffix split) holds a
// session with a reserved entry-index turn id. Sweeping from the bucket dir
// (the daemon's per-session state-dir spelling) must report the real swept
// root — the state home that resolveBuckets up-walked to, not the bucket dir
// the caller handed in — and the human render must name the affected session,
// since refFor emits no ref for a legacy-named bucket and the session id is
// the only identity the render can carry.
func TestScanTurnIDs_LegacyBucketNamesSessionAndReportsRealRoot(t *testing.T) {
	stateHome := t.TempDir()
	// "0123456789abcdef": no readable-portion/suffix split, so
	// identifier.ValidateProjectID rejects it — a legacy-named bucket.
	legacyBucket := stateHomeBucket(stateHome, "0123456789abcdef")
	writeRichSession(t, legacyBucket, sidA, []schema.Turn{
		reservedTurn(schema.TurnUserInput, "ask", "turn_11"),
	}, nil, schema.SessionMeta{})

	// Pass the bucket dir as the base — the daemon's per-session state dir
	// spelling — so resolveBuckets up-walks to the state home and sweeps
	// every sibling bucket under it.
	scan, err := ScanTurnIDs(context.Background(), legacyBucket, TurnIDOpts{})
	if err != nil {
		t.Fatalf("ScanTurnIDs: %v", err)
	}
	if len(scan.Sessions) != 1 || scan.Sessions[0].SessionID != sidA {
		t.Fatalf("Sessions = %#v, want the one affected session %s", scan.Sessions, sidA)
	}

	// StateBase must be the real swept root (the state home), not the
	// project-bucket dir the caller handed in. The sweep enumerated
	// buckets under stateHome, so that is the root the header should name.
	if scan.StateBase != stateHome {
		t.Errorf("StateBase = %q, want the swept root %q", scan.StateBase, stateHome)
	}

	// The render must name the affected session as an identity, not just
	// bury the session id inside the transcript path. refFor emits
	// no ref for a legacy-named bucket, so the render's "name every affected
	// session" contract falls to the session id. Strip the path and check
	// the id survives.
	got := RenderTurnIDScan(scan)
	renderedWithoutPath := strings.ReplaceAll(got, scan.Sessions[0].TranscriptPath, "")
	if !strings.Contains(renderedWithoutPath, sidA) {
		t.Errorf("render does not name the affected session %s outside the transcript path:\n%s", sidA, got)
	}
}

// TestRenderTurnIDScan_NamesAffectedSessionWhenRefEmpty verifies that when
// TranscriptRef is empty (a legacy-named bucket refFor cannot consume) the
// render still names the session on its affected-session line, even after
// stripping the path where the id would otherwise appear.
func TestRenderTurnIDScan_NamesAffectedSessionWhenRefEmpty(t *testing.T) {
	scan := TurnIDScan{
		StateBase:       "/state",
		SessionsScanned: 1,
		Sessions: []TurnIDSession{{
			SessionID:      sidA,
			TranscriptRef:  "", // legacy-named bucket: refFor emits no ref
			TranscriptPath: "/state/sessions/" + sidA + ".transcript.jsonl",
			ReservedTurns:  []ReservedTurn{{TurnID: "turn_11", EntryIndex: 3, Kind: "USER_INPUT"}},
		}},
	}
	got := RenderTurnIDScan(scan)
	renderedWithoutPath := strings.ReplaceAll(got, scan.Sessions[0].TranscriptPath, "")
	if !strings.Contains(renderedWithoutPath, sidA) {
		t.Errorf("render does not name the affected session %s when the ref is empty:\n%s", sidA, got)
	}
}

// TestRenderTurnIDScan_NamesUnreadableSessionWhenRefEmpty verifies that the
// unreadable line gets the same treatment as the affected line: when
// TranscriptRef is empty the render must name the session the sweep could
// not answer for.
func TestRenderTurnIDScan_NamesUnreadableSessionWhenRefEmpty(t *testing.T) {
	scan := TurnIDScan{
		StateBase:       "/state",
		SessionsScanned: 1,
		Unreadable: []UnreadableTranscript{{
			SessionID:     sidB,
			TranscriptRef: "", // legacy-named bucket: refFor emits no ref
			Error:         "decode transcript entry: unknown field",
		}},
	}
	got := RenderTurnIDScan(scan)
	if !strings.Contains(got, sidB) {
		t.Errorf("render does not name the unreadable session %s when the ref is empty:\n%s", sidB, got)
	}
	// The unreadable line must not leave empty parens "()" when the ref is
	// absent — UnreadableTranscript carries no path, so empty parens hold
	// nothing and read as an artifact, not a location.
	if strings.Contains(got, "()") {
		t.Errorf("render emits empty parens for an empty ref:\n%s", got)
	}
}

func TestScanTurnIDs_HonorsContextCancellation(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeRichSession(t, bucket, sidA, []schema.Turn{
		reservedTurn(schema.TurnUserInput, "ask", "turn_4"),
	}, nil, schema.SessionMeta{})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := ScanTurnIDs(ctx, base, TurnIDOpts{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestScanTurnIDs_BucketFilter(t *testing.T) {
	base := t.TempDir()
	one := stateHomeBucket(base, hash1)
	two := stateHomeBucket(base, hash2)
	writeRichSession(t, one, sidA, []schema.Turn{
		reservedTurn(schema.TurnUserInput, "ask", "turn_4"),
	}, nil, schema.SessionMeta{})
	writeRichSession(t, two, sidC, []schema.Turn{
		reservedTurn(schema.TurnUserInput, "ask", "turn_1"),
	}, nil, schema.SessionMeta{})

	scan, err := ScanTurnIDs(context.Background(), base, TurnIDOpts{Bucket: hash1})
	if err != nil {
		t.Fatalf("ScanTurnIDs: %v", err)
	}
	if scan.SessionsScanned != 1 {
		t.Errorf("SessionsScanned = %d, want 1", scan.SessionsScanned)
	}
	if len(scan.Sessions) != 1 || scan.Sessions[0].SessionID != sidA {
		t.Fatalf("Sessions = %#v, want only sidA in hash1", scan.Sessions)
	}

	// Non-existent bucket must be an explicit error.
	_, err = ScanTurnIDs(context.Background(), base, TurnIDOpts{Bucket: "missing-bucket"})
	if err == nil {
		t.Fatal("expected error for non-existent bucket, got nil")
	}
}

func TestScanTurnIDs_SinceFilter(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeRichSession(t, bucket, sidA, []schema.Turn{
		reservedTurn(schema.TurnUserInput, "ask", "turn_4"),
	}, nil, schema.SessionMeta{})
	writeRichSession(t, bucket, sidB, []schema.Turn{
		reservedTurn(schema.TurnUserInput, "ask", "turn_5"),
	}, nil, schema.SessionMeta{})

	// Set sidA's transcript mtime to 10 days ago.
	oldTime := time.Now().Add(-10 * 24 * time.Hour)
	transcriptA := filepath.Join(bucket, "sessions", sidA+".transcript.jsonl")
	if err := os.Chtimes(transcriptA, oldTime, oldTime); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	scan, err := ScanTurnIDs(context.Background(), base, TurnIDOpts{Since: 24 * time.Hour})
	if err != nil {
		t.Fatalf("ScanTurnIDs: %v", err)
	}
	if scan.SessionsScanned != 1 {
		t.Errorf("SessionsScanned = %d, want 1", scan.SessionsScanned)
	}
	if len(scan.Sessions) != 1 || scan.Sessions[0].SessionID != sidB {
		t.Fatalf("Sessions = %#v, want only sidB (recent)", scan.Sessions)
	}
}

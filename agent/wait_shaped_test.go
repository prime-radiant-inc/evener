package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// idleShellCommand is a long-running command that does nothing and is not
// sleep-only by the wait classifier's rules, for tests that need a job that
// stays running until the test stops it.
const idleShellCommand = "exec tail -f /dev/null"

// idleShellJSON is shell tool arguments running idleShellCommand; fields is
// extra JSON members such as `,"mode":"background"`.
func idleShellJSON(fields string) json.RawMessage {
	return json.RawMessage(`{"command":` + mustJSONString(idleShellCommand) + fields + `}`)
}

func callTool(s *Session, name string, args map[string]any) tool.ExecResult {
	raw, _ := json.Marshal(args)
	return s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{ID: "c", Name: name, Arguments: raw})
}

func isWaitRefused(res tool.ExecResult) bool {
	return res.IsError && errors.Is(res.Err, errWaitRefused)
}

func TestRepeatedJobStatusOnUnchangedRunningJobIsRefused(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	jobID := startBackgroundShellJob(t, s, "ls; sleep 30")
	t.Cleanup(func() { _, _ = s.jobManager.stop(jobID) })

	first := callTool(s, "job_status", map[string]any{"job_id": jobID})
	if first.IsError {
		t.Fatalf("first job_status on a target was refused: %s", first.Output)
	}
	second := callTool(s, "job_status", map[string]any{"job_id": jobID})
	if !isWaitRefused(second) {
		t.Fatalf("repeat job_status on an unchanged running job executed: %+v", second)
	}
	if len(second.ToolState) != 0 {
		t.Fatalf("refusal carried a status projection: %s", second.ToolState)
	}

	s.jobManager.mu.Lock()
	run := s.jobManager.runs.Get(jobID)
	run.Rec.Phase = "stalled"
	s.jobManager.mu.Unlock()
	third := callTool(s, "job_status", map[string]any{"job_id": jobID})
	if third.IsError {
		t.Fatalf("job_status after the phase changed was refused: %s", third.Output)
	}
	if again := callTool(s, "job_status", map[string]any{"job_id": jobID}); !isWaitRefused(again) {
		t.Fatalf("repeat after the new phase executed: %+v", again)
	}
}

func TestJobStatusTerminalReadResetsPollState(t *testing.T) {
	t.Parallel()
	runningMS := int64(1000)
	for _, tc := range []struct {
		name     string
		target   string
		running  any
		terminal any
	}{
		{
			name:     "shell job",
			target:   "job-terminal",
			running:  jobStatusResult{Status: "running", Phase: "working", RunningForMS: &runningMS},
			terminal: jobStatusResult{Status: "completed"},
		},
		{
			name:     "delegate",
			target:   "dlg_terminal",
			running:  delegateStatusResult{Status: "running", Phase: "tool_running", activityReports: 1, RunningForMS: &runningMS},
			terminal: delegateStatusResult{Status: "idle", Phase: "idle", activityReports: 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t)
			running := tool.StateResult{Output: "status", State: tc.running}
			if _, err := s.refuseRepeatedJobStatus(tc.target, running, nil); err != nil {
				t.Fatalf("first running read was refused: %v", err)
			}
			if _, err := s.refuseRepeatedJobStatus(tc.target, running, nil); !errors.Is(err, errWaitRefused) {
				t.Fatalf("repeated running read error = %v, want a wait refusal", err)
			}
			terminal := tool.StateResult{Output: "status", State: tc.terminal}
			if _, err := s.refuseRepeatedJobStatus(tc.target, terminal, nil); err != nil {
				t.Fatalf("terminal read was refused: %v", err)
			}
			if _, err := s.refuseRepeatedJobStatus(tc.target, running, nil); err != nil {
				t.Fatalf("running read after terminal read was refused: %v", err)
			}
		})
	}
}

func TestJobStatusPollStateRejectsUnknownState(t *testing.T) {
	t.Parallel()
	running := int64(1000)
	zero := int64(0)
	for _, tc := range []struct {
		name  string
		state any
		want  string
	}{
		{name: "nil", state: nil, want: ""},
		{name: "unknown", state: "running/working", want: ""},
		{name: "job pointer", state: &jobStatusResult{Status: "running", Phase: "working", RunningForMS: &running}, want: ""},
		{name: "delegate pointer", state: &delegateStatusResult{Status: "running", Phase: "tool_running", activityReports: 1, RunningForMS: &running}, want: ""},
		{name: "job running", state: jobStatusResult{Status: "running", Phase: "working", RunningForMS: &running}, want: "running/working"},
		{name: "job stopped", state: jobStatusResult{Status: "completed", Phase: "working"}, want: ""},
		{name: "job zero running clock", state: jobStatusResult{Status: "running", Phase: "working", RunningForMS: &zero}, want: "running/working"},
		{name: "delegate running", state: delegateStatusResult{Status: "running", Phase: "tool_running", activityReports: 1, RunningForMS: &running}, want: "running/tool_running/false/1"},
		{name: "delegate stopped", state: delegateStatusResult{Status: "idle", Phase: "idle", NeedsAttention: true, activityReports: 1}, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := jobStatusPollState(tc.state); got != tc.want {
				t.Fatalf("jobStatusPollState(%#v) = %q, want %q", tc.state, got, tc.want)
			}
		})
	}
}

func TestJobStatusAfterNotificationIsAllowed(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	jobID := startBackgroundShellJob(t, s, "ls; sleep 30")
	t.Cleanup(func() { _, _ = s.jobManager.stop(jobID) })

	callTool(s, "job_status", map[string]any{"job_id": jobID})
	if res := callTool(s, "job_status", map[string]any{"job_id": jobID}); !isWaitRefused(res) {
		t.Fatalf("setup: repeat was not refused: %+v", res)
	}
	s.enqueueJobNotification(delivery.JobNotification{Kind: delivery.JobNotificationKindWatch, JobID: jobID, WatchID: "w1"})
	if res := callTool(s, "job_status", map[string]any{"job_id": jobID}); res.IsError {
		t.Fatalf("job_status after a notification about the job was refused: %s", res.Output)
	}
}

func TestFirstJobStatusOnQuietDelegateIsAllowed(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	id := "dlg_quiet_wait"
	seedStableToolRunningDelegate(t, s, id, "", time.Unix(10, 0).UTC())

	if res := callTool(s, "job_status", map[string]any{"job_id": id}); res.IsError {
		t.Fatalf("first job_status on a quiet delegate was refused: %s", res.Output)
	}
}

func TestSleepOnlyShellCommandIsRefused(t *testing.T) {
	t.Parallel()
	refused := []string{
		"sleep 30",
		"sleep 1.5",
		"sleep 5m",
		"sleep 30; echo done",
		"sleep 30 && echo done",
		"echo waiting; sleep 30",
		"sleep 10 && sleep 10",
		"while true; do sleep 60; done",
		"for i in 1 2 3; do sleep 10; done",
		"  sleep   30  ",
		"exec sleep 30",
		"/bin/sleep 30",
		"command sleep 30",
		"sleep infinity",
		"exec sleep 30 && echo done",
	}
	for _, cmd := range refused {
		t.Run("refused/"+cmd, func(t *testing.T) {
			t.Parallel()
			s := newTestSession(t)
			res := callTool(s, "shell", map[string]any{"command": cmd})
			if !isWaitRefused(res) {
				t.Fatalf("%q was not refused: %+v", cmd, res)
			}
			jobs, _, err := s.jobManager.listing().ListPage(jobview.Filter{IncludeNested: true})
			if err != nil || len(jobs) != 0 {
				t.Fatalf("refused command started a job: jobs=%d err=%v", len(jobs), err)
			}
		})
	}
	allowed := []string{
		"sleep 0.01 && ls",
		"sleep 0.01; ls",
		"until true; do sleep 0.01; done",
		"for i in 1 2; do sleep 0.01; printf x > out.txt; done",
		"printf ok",
		"sleep 0.01 | cat",
		"echo 'first;sleep 30;echo last'",
		`printf "%s\n" "a; sleep 30"`,
		"sleep $(printf 0.01)",
	}
	for _, cmd := range allowed {
		t.Run("allowed/"+cmd, func(t *testing.T) {
			t.Parallel()
			s := newTestSession(t)
			res := callTool(s, "shell", map[string]any{"command": cmd})
			if isWaitRefused(res) {
				t.Fatalf("%q was refused: %+v", cmd, res)
			}
		})
	}
}

func TestSleepOnlyShellRefusalAllowsOneShotHandoff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		oneShot bool
	}{
		{name: "persistent"},
		{name: "one-shot", oneShot: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t, withConfig(SessionConfig{TurnEndsProcess: tc.oneShot}))
			res := callTool(s, "shell", map[string]any{"command": "sleep 30"})
			if !isWaitRefused(res) {
				t.Fatalf("sleep-only shell was not refused: %+v", res)
			}
			if tc.oneShot {
				handoff := callTool(s, "communicate", map[string]any{
					"content": "Check back in ten minutes.",
					"next":    tool.CommunicateNextSendAndEndTurn,
				})
				if handoff.IsError {
					t.Fatalf("one-shot timer handoff was refused: %+v", handoff)
				}
			}
		})
	}
}

func TestRepeatedJobStatusOnUnchangedRunningDelegateIsRefused(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	id := "dlg_repeat_wait"
	seedStableToolRunningDelegate(t, s, id, "", time.Unix(10, 0).UTC())

	if res := callTool(s, "job_status", map[string]any{"job_id": id}); res.IsError {
		t.Fatalf("first job_status on a delegate was refused: %s", res.Output)
	}
	if res := callTool(s, "job_status", map[string]any{"job_id": id}); !isWaitRefused(res) {
		t.Fatalf("repeat job_status on an unchanged running delegate executed: %+v", res)
	}
}

// A delegate that Evener reports as quiet may still be working, and the
// prompt tells the agent to check it before stopping it. That check follows an
// attention report, so it must run even when the agent polled earlier.
func TestJobStatusOnDelegateAfterAttentionReportIsAllowed(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	s := newSession(t, withDir(stateDir), withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}))
	id := "dlg_quiet_recheck"
	seedStableToolRunningDelegate(t, s, id, "", time.Unix(10, 0).UTC())

	callTool(s, "job_status", map[string]any{"job_id": id})
	if res := callTool(s, "job_status", map[string]any{"job_id": id}); !isWaitRefused(res) {
		t.Fatalf("setup: repeat was not refused: %+v", res)
	}
	if _, err := s.appendDelegateNotificationDurably("delegate:dlg_quiet_recheck/delivery/1", `<delegate-notification delegate_id="dlg_quiet_recheck">quiet</delegate-notification>`); err != nil {
		t.Fatalf("append attention: %v", err)
	}
	if res := callTool(s, "job_status", map[string]any{"job_id": id}); res.IsError {
		t.Fatalf("job_status after a delegate attention report was refused: %s", res.Output)
	}
}

func TestWaitRefusalAllowsQuietYieldWithBackgroundWork(t *testing.T) {
	t.Parallel()
	child := minimalTestSessionConfig(t)
	child.spawn.parentSessionID = "01PARENT"
	for name, s := range map[string]*Session{
		"root": newTestSession(t), "delegate": newSession(t, withConfig(child)),
	} {
		t.Run(name, func(t *testing.T) {
			if r := callTool(s, "shell", map[string]any{"command": "sleep 30"}); !isWaitRefused(r) {
				t.Fatalf("sleep not refused: %+v", r)
			}
			jobID := startBackgroundShellJob(t, s, idleShellCommand)
			t.Cleanup(func() { _, _ = s.jobManager.stop(jobID) })
			res := callTool(s, "communicate", map[string]any{"content": "Waiting on background shell job.", "next": tool.CommunicateNextLogQuietlyAndEndTurn})
			var state struct {
				Accepted bool `json:"communicate_accepted"`
				EndTurn  bool `json:"communicate_end_turn"`
				Quiet    bool `json:"communicate_quiet"`
			}
			if err := json.Unmarshal(res.ToolState, &state); err != nil || res.IsError || !state.Accepted || !state.EndTurn || !state.Quiet {
				t.Fatalf("quiet yield: IsError=%v, state=%+v, decode=%v", res.IsError, state, err)
			}
		})
	}
}

func TestOneShotBackgroundShellProgressWatchAllowsQuietYield(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{TurnEndsProcess: true}))
	jobID := startBackgroundShellJob(t, s, idleShellCommand)
	t.Cleanup(func() { _, _ = s.jobManager.stop(jobID) })

	if ids, sole, err := s.undisposedBackgroundDrainJobs(); err != nil || !sole || len(ids) != 1 || ids[0] != jobID {
		t.Fatalf("unwatched one-shot background job drain state = (%v, %v, %v), want sole job %s", ids, sole, err, jobID)
	}

	watch := callTool(s, "job_watch", map[string]any{
		"operation":            "create",
		"source":               jobID,
		"progress_interval_ms": 120000,
	})
	if watch.IsError {
		t.Fatalf("progress watch on background shell was refused: %s", watch.Output)
	}
	if ids, sole, err := s.undisposedBackgroundDrainJobs(); err != nil || sole || len(ids) != 0 {
		t.Fatalf("progress-watched one-shot background job drain state = (%v, %v, %v), want disposed", ids, sole, err)
	}

	res := callTool(s, "communicate", map[string]any{
		"content": "Waiting on the background shell job.",
		"next":    tool.CommunicateNextLogQuietlyAndEndTurn,
	})
	var state struct {
		Accepted bool `json:"communicate_accepted"`
		EndTurn  bool `json:"communicate_end_turn"`
		Quiet    bool `json:"communicate_quiet"`
	}
	if err := json.Unmarshal(res.ToolState, &state); err != nil || res.IsError || !state.Accepted || !state.EndTurn || !state.Quiet {
		t.Fatalf("quiet yield with progress watch: IsError=%v, state=%+v, decode=%v", res.IsError, state, err)
	}
}

func TestJobStatusAfterSelfTimerWakeIsAllowed(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	jobID := startBackgroundShellJob(t, s, idleShellCommand)
	t.Cleanup(func() { _, _ = s.jobManager.stop(jobID) })

	callTool(s, "job_status", map[string]any{"job_id": jobID})
	if res := callTool(s, "job_status", map[string]any{"job_id": jobID}); !isWaitRefused(res) {
		t.Fatalf("setup: repeat was not refused: %+v", res)
	}
	// A self timer carries no job id: it is not about any one job.
	s.enqueueJobNotification(delivery.JobNotification{Kind: delivery.JobNotificationKindWatch, WatchID: "timer1", Fires: 1})
	if res := callTool(s, "job_status", map[string]any{"job_id": jobID}); res.IsError {
		t.Fatalf("scheduled recheck after a self-timer wake was refused: %s", res.Output)
	}
}

func TestJobStatusOnDelegateFollowsNewActivityReportOnly(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	id := "dlg_activity_reports"
	start := time.Unix(10, 0).UTC()
	seedStableToolRunningDelegate(t, s, id, "", start)
	lease := delegateLease{delegateID: id, generation: 1}

	callTool(s, "job_status", map[string]any{"job_id": id})
	if res := callTool(s, "job_status", map[string]any{"job_id": id}); !isWaitRefused(res) {
		t.Fatalf("repeat with no new activity report executed: %+v", res)
	}
	if err := s.delegateController.ReportActivityPhase(lease, start.Add(time.Minute), "tool_running"); err != nil {
		t.Fatal(err)
	}
	if res := callTool(s, "job_status", map[string]any{"job_id": id}); res.IsError {
		t.Fatalf("job_status after a new activity report was refused: %s", res.Output)
	}
	if res := callTool(s, "job_status", map[string]any{"job_id": id}); !isWaitRefused(res) {
		t.Fatalf("repeat after consuming the activity report executed: %+v", res)
	}
}

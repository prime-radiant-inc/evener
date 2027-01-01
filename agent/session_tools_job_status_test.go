package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/llm"
)

func jobStatusState(t *testing.T, s *Session, jobID string) map[string]any {
	t.Helper()
	status, err := jobStatusTool(s, map[string]any{"job_id": jobID}, 1<<20)
	if err != nil {
		t.Fatalf("job_status: %v", err)
	}
	var state map[string]any
	if err := json.Unmarshal(handlerJSON(t, status), &state); err != nil {
		t.Fatalf("decode job_status: %v", err)
	}
	return state
}

func TestJobStatusConsistentKeysShell(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	rec, err := s.jobManager.createShell(createShellOpts{Command: "sleep 30", Description: "test shell"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, rec.JobID) })

	state := jobStatusState(t, s, rec.JobID)

	if state["id"] != rec.JobID {
		t.Errorf("shell job_status id = %v, want %q", state["id"], rec.JobID)
	}
	if state["job_id"] != rec.JobID {
		t.Errorf("shell job_status job_id = %v, want %q", state["job_id"], rec.JobID)
	}
	if state["type"] != "shell" {
		t.Errorf("shell job_status type = %v, want shell", state["type"])
	}
	if state["kind"] != "shell" {
		t.Errorf("shell job_status kind = %v, want shell", state["kind"])
	}
}

func TestJobStatusConsistentKeysDelegate(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	id := "dlg_status_keys"
	started := time.Unix(100, 0).UTC()
	seedStableToolDelegate(t, s, id, "", started, started.Add(time.Second))

	state := jobStatusState(t, s, id)

	if state["id"] != id {
		t.Errorf("delegate job_status id = %v, want %q", state["id"], id)
	}
	if jobID, exists := state["job_id"]; exists && jobID != nil {
		t.Errorf("delegate job_status must not expose job_id, got %v", jobID)
	}
	if state["type"] != "delegate" {
		t.Errorf("delegate job_status type = %v, want delegate", state["type"])
	}
	if kind, exists := state["kind"]; exists && kind != nil {
		t.Errorf("delegate job_status must not expose kind, got %v", kind)
	}
	if state["phase"] != "idle" {
		t.Errorf("delegate job_status phase = %v, want idle", state["phase"])
	}
}

func TestJobStatusDelegatePromptDeduplication(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.stateDir = t.TempDir()
	promptText := "Detailed multi-paragraph prompt for delegate research and execution"
	res := s.reg.ExecuteCall(t.Context(), s.env, llm.ToolCallData{
		ID:        "call_del",
		Name:      "delegate",
		Arguments: json.RawMessage(`{"prompt":` + mustJSONString(promptText) + `}`),
	})
	if res.IsError {
		t.Fatalf("delegate create error: %s", res.Output)
	}
	var receipt delegateCreateResult
	if err := json.Unmarshal([]byte(res.Output), &receipt); err != nil {
		t.Fatalf("unmarshal receipt: %v", err)
	}
	id := receipt.DelegateID

	state := jobStatusState(t, s, id)

	if state["task"] != promptText {
		t.Errorf("task = %v, want %q", state["task"], promptText)
	}
	if desc, exists := state["description"]; exists && desc != "" {
		t.Errorf("description should be omitted when identical to task, got %v", desc)
	}

	// Now verify that when description is distinct from task, it IS kept.
	id2 := "dlg_prompt_distinct"
	descriptor2 := stableToolDescriptor(s, id2, "")
	descriptor2.Task = promptText
	descriptor2.Description = "Short distinct summary"

	c := s.delegateController
	c.mu.Lock()
	started := time.Unix(100, 0).UTC()
	_, err := c.appendLocked(
		delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: id2, Created: &delegatestore.DelegateCreated{Descriptor: descriptor2}},
		delegateControllerRunStartedEvent(id2, 1, delegatestore.TriggerInitial, started),
	)
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	state2 := jobStatusState(t, s, id2)
	if state2["description"] != "Short distinct summary" {
		t.Errorf("distinct description = %v, want 'Short distinct summary'", state2["description"])
	}
}

func TestCovProjectJobRecord(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	rec := &jobstore.JobRecord{
		JobID:  "job_proj",
		Type:   jobstore.JobShell,
		Status: jobstore.StatusRunning,
	}
	entry := projectJobRecordForViewer(s, s, rec)
	if entry.JobID != "job_proj" {
		t.Fatalf("entry.JobID = %q, want job_proj", entry.JobID)
	}
	if entry.Type != string(jobstore.JobShell) {
		t.Fatalf("entry.Type = %q, want %q", entry.Type, jobstore.JobShell)
	}
}

func TestProjectDelegateStatus_EnvironmentFields(t *testing.T) {
	t.Parallel()
	netDisabled := false
	snapshot := delegateSnapshot{
		id:        "dlg_test_env",
		lifecycle: "running",
		descriptor: delegatestore.Descriptor{
			Task:            "test task",
			AgentType:       "subagent",
			WorkingDir:      "/home/user/project",
			Isolation:       "worktree",
			ToolNameCeiling: []string{"read_file", "write_file"},
			Sandbox: &delegatestore.SandboxSnapshot{
				Mode:    "workspace-write",
				Network: &netDisabled,
			},
		},
	}

	now := time.Date(2026, 9, 2, 19, 10, 7, 0, time.UTC)
	result := projectDelegateStatus(now, snapshot)

	if result.Cwd != "/home/user/project" {
		t.Errorf("Cwd = %q, want %q", result.Cwd, "/home/user/project")
	}
	if result.Isolation != "worktree" {
		t.Errorf("Isolation = %q, want %q", result.Isolation, "worktree")
	}
	if result.SandboxMode != "workspace-write" {
		t.Errorf("SandboxMode = %q, want %q", result.SandboxMode, "workspace-write")
	}
	if result.SandboxNetwork == nil {
		t.Fatal("SandboxNetwork is nil, want false")
	}
	if *result.SandboxNetwork != false {
		t.Errorf("SandboxNetwork = %v, want false", *result.SandboxNetwork)
	}
}

func TestProjectDelegateStatus_NilSandboxNetworkDefaultsToTrue(t *testing.T) {
	t.Parallel()
	snapshot := delegateSnapshot{
		id:        "dlg_test_net",
		lifecycle: "running",
		descriptor: delegatestore.Descriptor{
			Task:      "test task",
			AgentType: "subagent",
			Sandbox: &delegatestore.SandboxSnapshot{
				Mode: "read-only",
				// Network is nil — should default to true (enabled)
			},
		},
	}

	result := projectDelegateStatus(time.Now(), snapshot)

	if result.SandboxNetwork == nil {
		t.Fatal("SandboxNetwork is nil, want true (effective default for nil network)")
	}
	if *result.SandboxNetwork != true {
		t.Errorf("SandboxNetwork = %v, want true (nil network means enabled)", *result.SandboxNetwork)
	}
}

func TestProjectDelegateStatus_NoSandboxOmitsFields(t *testing.T) {
	t.Parallel()
	snapshot := delegateSnapshot{
		id:        "dlg_test_nosandbox",
		lifecycle: "running",
		descriptor: delegatestore.Descriptor{
			Task:      "test task",
			AgentType: "subagent",
			// Sandbox is nil
		},
	}

	result := projectDelegateStatus(time.Now(), snapshot)

	if result.SandboxMode != "" {
		t.Errorf("SandboxMode = %q, want empty (no sandbox)", result.SandboxMode)
	}
	if result.SandboxNetwork != nil {
		t.Errorf("SandboxNetwork = %v, want nil (no sandbox)", *result.SandboxNetwork)
	}
}

func TestJobStatusReportsRunTimeoutAttribution(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	executor, ok := s.env.(execenv.StreamingExecutor)
	if !ok {
		t.Fatal("test environment does not support streaming")
	}
	result := runShell(context.Background(), s.jobManager, executor, shelltool.Request{
		Command:        "sleep 5",
		BlockTimeoutMS: 5000,
		MaxRuntimeMS:   1000,
	})
	if result.JobID == "" || result.Status != string(jobstore.StatusStopped) || result.Reason != "run_timeout" {
		t.Fatalf("shell result = %#v, want stopped/run_timeout", result)
	}
	waitForShellDone(t, s.jobManager, result.JobID)
	status := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID: "status", Name: "job_status", Arguments: json.RawMessage(fmt.Sprintf(`{"job_id":%q}`, result.JobID)),
	})
	if status.IsError {
		t.Fatalf("job_status: %s", status.Output)
	}
	var decoded struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(toolResultJSON(status), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Status != string(jobstore.StatusStopped) || decoded.Reason != "run_timeout" {
		t.Fatalf("job_status = %#v, want stopped/run_timeout", decoded)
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

// TestCovJobStatusTool_EmptyTarget covers jobStatusTool with empty target.
func TestCovJobStatusTool_EmptyTarget(t *testing.T) {
	t.Parallel()
	s := &Session{}
	_, err := jobStatusTool(s, map[string]any{}, 0)
	if err == nil || !strings.Contains(err.Error(), "job_id is required") {
		t.Fatalf("empty target: %v", err)
	}
}

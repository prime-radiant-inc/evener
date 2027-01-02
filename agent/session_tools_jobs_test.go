package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/delegatetree"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func toolResultJSON(result tooldefs.ExecResult) []byte {
	if len(result.ToolState) > 0 {
		return result.ToolState
	}
	return []byte(result.Output)
}

func handlerJSON(t *testing.T, value any) []byte {
	t.Helper()
	switch result := value.(type) {
	case tooldefs.StateResult:
		encoded, err := json.Marshal(result.State)
		if err != nil {
			t.Fatalf("marshal handler state: %v", err)
		}
		return encoded
	case string:
		return []byte(result)
	default:
		t.Fatalf("unexpected handler result type %T", value)
		return nil
	}
}

func newWalkJobManager(t *testing.T, sessionID string) *jobManager {
	t.Helper()
	manager, err := newJobManager(t.TempDir(), sessionID, func(delivery.JobNotification) {})
	if err != nil {
		t.Fatalf("new jobManager %q: %v", sessionID, err)
	}
	return manager
}

func newManualRunningJob(t *testing.T, s *Session) *jobstore.JobRecord {
	t.Helper()
	record, err := s.jobManager.createShell(createShellOpts{Command: "manual running job"})
	if err != nil {
		t.Fatalf("create shell job: %v", err)
	}
	t.Cleanup(func() {
		_ = s.jobManager.finalize(record.JobID, jobstore.StatusCancelled, "test_cleanup", nil)
		waitForShellDone(t, s.jobManager, record.JobID)
	})
	return record
}

func appendManualJobOutput(manager *jobManager, jobID, output string) {
	manager.mu.Lock()
	run := manager.runs.Get(jobID)
	manager.mu.Unlock()
	if run != nil {
		_, _ = run.Output.Append([]byte(output))
	}
}

type jobListToolOutput struct {
	Jobs []jobListToolEntry `json:"items"`
}

type jobListToolEntry struct {
	ID               string  `json:"id"`
	JobID            string  `json:"job_id"`
	Kind             string  `json:"kind"`
	Type             string  `json:"type"`
	Status           string  `json:"status"`
	Phase            string  `json:"phase"`
	Description      string  `json:"description"`
	ParentJobID      *string `json:"parent_job_id"`
	ExhaustionBudget string  `json:"exhaustion_budget"`
	ExhaustionLimit  int     `json:"exhaustion_limit"`
	Resumable        *bool   `json:"resumable"`
	StartedAt        string  `json:"started_at"`
	EndedAt          *string `json:"ended_at"`
	LastActivity     *string `json:"last_activity"`
	RunningForMS     int64   `json:"running_for_ms"`
	DurationMS       int64   `json:"duration_ms"`
	QuietForMS       int64   `json:"quiet_for_ms"`
	LastEventAt      string  `json:"last_event_at"`
	TranscriptRef    *string `json:"transcript_ref"`
}

func findJobListToolOutput(records []jobListToolEntry, id string) *jobListToolEntry {
	for i := range records {
		if records[i].ID == id || records[i].JobID == id {
			return &records[i]
		}
	}
	return nil
}

func TestJobListDescriptionFallbackToTask(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	const jobID = "job_task_only"
	started := time.Unix(2000, 0).UTC()
	if err := s.jobManager.appendEvent(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
		Task: "my_task", OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &started,
	}); err != nil {
		t.Fatal(err)
	}
	value, err := jobListTool(s, nil, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	var decoded jobListToolOutput
	if err := json.Unmarshal(handlerJSON(t, value), &decoded); err != nil {
		t.Fatal(err)
	}
	row := findJobListToolOutput(decoded.Jobs, jobID)
	if row == nil || row.Description != "my_task" {
		t.Fatalf("task-only shell row = %#v", row)
	}
}

func TestJobStatusDescriptionFallbackToTask(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	const jobID = "job_status_task_only"
	started := time.Unix(3000, 0).UTC()
	ended := time.Unix(3001, 0).UTC()
	if err := s.jobManager.appendJobEvents([]jobstore.Event{
		{Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell, Task: "status_task", OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &started},
		{Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID, Status: jobstore.StatusCompleted, EndedAt: &ended, TerminalGen: "GEN_DONE"},
	}); err != nil {
		t.Fatal(err)
	}
	value, err := jobStatusTool(s, map[string]any{"job_id": jobID}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Description string `json:"description"`
	}
	if err := json.Unmarshal(handlerJSON(t, value), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Description != "status_task" {
		t.Fatalf("description = %q, want status_task", decoded.Description)
	}
}

func TestS3Cov_JobToolResultMaxChars(t *testing.T) {
	t.Parallel()
	if got := jobToolResultMaxChars(nil, "job_status"); got != jobToolResultDefaultMaxChar {
		t.Fatalf("nil reg => %d", got)
	}
	reg := tooldefs.NewRegistry()
	// Unregistered tool → default.
	if got := jobToolResultMaxChars(reg, "nope"); got != jobToolResultDefaultMaxChar {
		t.Fatalf("unregistered => %d", got)
	}
}

// Watch events treat null as absent. Job status and type lists reject it.
func TestStringListArgs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		args        map[string]any
		wantStrErr  bool
		wantStatErr bool
		wantTypeErr bool
		wantLen     int
	}{
		{name: "absent", args: map[string]any{}},
		{name: "null", args: map[string]any{"k": nil}, wantStatErr: true, wantTypeErr: true},
		{name: "empty array", args: map[string]any{"k": []any{}}},
		{name: "not an array", args: map[string]any{"k": "running"}, wantStrErr: true, wantStatErr: true, wantTypeErr: true},
		{name: "native string slice is not decoded JSON", args: map[string]any{"k": []string{"running"}}, wantStrErr: true, wantStatErr: true, wantTypeErr: true},
		{name: "non-string element", args: map[string]any{"k": []any{1.0}}, wantStrErr: true, wantStatErr: true, wantTypeErr: true},
		{name: "known status", args: map[string]any{"k": []any{"running"}}, wantTypeErr: true, wantLen: 1},
		{name: "known type", args: map[string]any{"k": []any{"shell"}}, wantStatErr: true, wantLen: 1},
		{name: "unknown value", args: map[string]any{"k": []any{"bogus"}}, wantStatErr: true, wantTypeErr: true, wantLen: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := map[string]any{"operation": "create", "source": "parent"}
			if events, ok := tt.args["k"]; ok {
				args["events"] = events
			}
			request, err := watch.Parse(args)
			if (err != nil) != tt.wantStrErr {
				t.Fatalf("watch.Parse err = %v, wantErr %v", err, tt.wantStrErr)
			}
			if err == nil && len(request.Events) != tt.wantLen {
				t.Fatalf("watch events len = %d, want %d", len(request.Events), tt.wantLen)
			}
			statuses, err := jobStatusArrayArg(tt.args, "k")
			if (err != nil) != tt.wantStatErr {
				t.Fatalf("jobStatusArrayArg err = %v, wantErr %v", err, tt.wantStatErr)
			}
			if err == nil && len(statuses) != tt.wantLen {
				t.Fatalf("jobStatusArrayArg len = %d, want %d", len(statuses), tt.wantLen)
			}
			types, err := jobTypeArrayArg(tt.args, "k")
			if (err != nil) != tt.wantTypeErr {
				t.Fatalf("jobTypeArrayArg err = %v, wantErr %v", err, tt.wantTypeErr)
			}
			if err == nil && len(types) != tt.wantLen {
				t.Fatalf("jobTypeArrayArg len = %d, want %d", len(types), tt.wantLen)
			}
		})
	}
}

func TestJobStatusArrayArgKeepsOrder(t *testing.T) {
	t.Parallel()

	statuses, err := jobStatusArrayArg(map[string]any{"k": []any{"completed", "running"}}, "k")
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 2 || statuses[0] != jobstore.StatusCompleted || statuses[1] != jobstore.StatusRunning {
		t.Fatalf("statuses = %v", statuses)
	}
}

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

// jobToolCalls runs each job tool front door against s with an otherwise valid
// request for a job that does not exist.
func jobToolCalls(s *Session) map[string]func() (any, error) {
	return map[string]func() (any, error){
		"job_status": func() (any, error) { return jobStatusTool(s, map[string]any{"job_id": "job_x"}, 4096) },
		"job_list":   func() (any, error) { return jobListTool(s, map[string]any{}, 4096) },
		"job_stop": func() (any, error) {
			return jobStopTool(context.Background(), s, map[string]any{"job_id": "job_x"}, 4096)
		},
		"job_watch": func() (any, error) {
			return jobWatchTool(s, map[string]any{"operation": "clear", "watch_id": "watch_x"}, 4096)
		},
	}
}

// With no session, or a session without a job manager, every job tool refuses
// instead of dereferencing nil.
func TestJobToolsRefuseWithoutAJobManager(t *testing.T) {
	t.Parallel()
	for name, sess := range map[string]*Session{"nil_session": nil, "no_job_manager": {}} {
		for toolName, call := range jobToolCalls(sess) {
			t.Run(name+"/"+toolName, func(t *testing.T) {
				t.Parallel()
				if _, err := call(); err == nil {
					t.Fatalf("%s accepted a request without a job manager", toolName)
				}
			})
		}
	}
}

// When the job store is gone every job tool reports the store's error rather
// than an empty or not-found answer.
func TestJobToolsReportAClosedJobStore(t *testing.T) {
	t.Parallel()
	for _, toolName := range []string{"job_status", "job_list", "job_stop", "job_watch"} {
		t.Run(toolName, func(t *testing.T) {
			t.Parallel()
			s := newSession(t)
			if err := s.jobManager.closeStoreOnly(); err != nil {
				t.Fatal(err)
			}
			if _, err := jobToolCalls(s)[toolName](); !errors.Is(err, jobstore.ErrStoreClosed) {
				t.Fatalf("%s on a closed store = %v, want ErrStoreClosed", toolName, err)
			}
		})
	}
}

// Registering the job tools stops at the first registration that fails and
// reports that failure.
func TestRegisterJobToolsReturnsTheFirstRegistrationFault(t *testing.T) {
	t.Parallel()
	want := errors.New("register fault")
	total := 0
	if err := registerJobToolsWith(tooldefs.NewRegistry(), func(tooldefs.RegisteredTool) error { total++; return nil }, newSession(t)); err != nil {
		t.Fatalf("registering with a healthy registry: %v", err)
	}
	if total == 0 {
		t.Fatal("no job tools were registered")
	}
	for failAt := 1; failAt <= total; failAt++ {
		calls := 0
		err := registerJobToolsWith(tooldefs.NewRegistry(), func(tooldefs.RegisteredTool) error {
			calls++
			if calls == failAt {
				return want
			}
			return nil
		}, newSession(t))
		if !errors.Is(err, want) || calls != failAt {
			t.Fatalf("registration %d failing: err=%v after %d registrations, want the fault after %d", failAt, err, calls, failAt)
		}
	}
}

// A stop whose job is still finishing when the caller stops waiting reports the
// request as pending, with the job still running, rather than as cancelled.
func TestJobStopWhoseWaitEndsBeforeTheJobFinishesIsPending(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	journalJob(t, s.jobManager, "job_slow", s.ID(), "", agenttest.ClockStart())
	signals := runLiveJob(s.jobManager, "job_slow", "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	out, err := jobStopTool(ctx, s, map[string]any{"job_id": "job_slow", "max_wait_ms": 1000}, 4096)
	if err != nil {
		t.Fatalf("job_stop: %v", err)
	}
	stop, ok := out.(tooldefs.StateResult).State.(jobStopResult)
	if !ok {
		t.Fatalf("job_stop state = %#v, want a jobStopResult", out)
	}
	if stop.Reason == nil || *stop.Reason != "stop_pending" || stop.Outcome != "stop_requested" || stop.Status != string(jobstore.StatusRunning) || *signals != 1 {
		t.Fatalf("job_stop = %+v after %d signals, want a pending stop of a still-running job signalled once", stop, *signals)
	}
}

// A registered job tool limit too small to hold a JSON result is raised to the
// smallest usable one, keeping its truncation strategy; unregistered or unset
// limits use the default.
func TestJobToolResultLimitsRaiseTooSmallRegisteredLimits(t *testing.T) {
	t.Parallel()
	reg := tooldefs.NewRegistry()
	register := func(name string, maxChars int) {
		t.Helper()
		if err := reg.Register(tooldefs.RegisteredTool{
			Definition: llm.ToolDefinition{Name: name, Description: "test tool", Parameters: map[string]any{"type": "object"}},
			Exec:       func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "", nil },
			Limit:      schema.ToolOutputLimit{MaxChars: maxChars, Strategy: schema.TruncHead},
		}); err != nil {
			t.Fatal(err)
		}
	}
	register("job_status", 1)
	register("job_list", jobToolResultMinJSONChars)
	register("job_stop", jobToolResultMinJSONChars+5000)

	if got := jobToolResultMaxChars(reg, "job_status"); got != jobToolResultMinJSONChars {
		t.Fatalf("too-small limit = %d, want %d", got, jobToolResultMinJSONChars)
	}
	if got := jobToolResultMaxChars(reg, "job_stop"); got != jobToolResultMinJSONChars+5000 {
		t.Fatalf("roomy limit = %d, want it kept", got)
	}
	if got := jobToolResultMaxChars(reg, "unregistered"); got != jobToolResultDefaultMaxChar {
		t.Fatalf("unregistered limit = %d, want the default", got)
	}

	enforceJobToolJSONLimits(reg)
	for name, want := range map[string]int{"job_status": jobToolResultMinJSONChars, "job_list": jobToolResultMinJSONChars, "job_stop": jobToolResultMinJSONChars + 5000} {
		got := reg.Get(name)
		if got.Limit.MaxChars != want || got.Limit.Strategy != schema.TruncHead {
			t.Fatalf("%s limit after enforcement = %+v, want %d with the head strategy kept", name, got.Limit, want)
		}
	}
	enforceJobToolJSONLimits(nil)
}

// A status that cannot fit the tool's output limit is refused rather than cut
// into invalid JSON.
func TestJobStatusRefusesAResultLargerThanItsLimit(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	journalJob(t, s.jobManager, "job_status_size", s.ID(), "", agenttest.ClockStart())

	if _, err := jobStatusTool(s, map[string]any{"job_id": "job_status_size"}, 1); err == nil {
		t.Fatal("job_status returned a result larger than its limit")
	}
	if _, err := jobStatusTool(s, map[string]any{"job_id": "job_status_size"}, 1<<16); err != nil {
		t.Fatalf("job_status within its limit: %v", err)
	}
}

// A delegate the session cannot see is not controllable: status and stop refuse.
func TestJobToolsRefuseDelegatesTheSessionCannotSee(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if _, err := jobStatusTool(s, map[string]any{"job_id": "dlg_unseen"}, 4096); err == nil {
		t.Fatal("job_status described a delegate the session cannot see")
	}
	if _, err := jobStopTool(context.Background(), s, map[string]any{"job_id": "dlg_unseen"}, 4096); !errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("job_stop of an unseen delegate = %v, want errDelegateNotControllable", err)
	}
}

// A watch request that is malformed, or names a source that is not there,
// arms nothing, while the same request without the flaw arms a watch.
func TestJobWatchRefusesInvalidRequestsWithoutArmingAnything(t *testing.T) {
	t.Parallel()
	valid := func(overrides map[string]any) map[string]any {
		args := map[string]any{"operation": "create", "source": "self", "events": []any{"assistant.tool"}}
		maps.Copy(args, overrides)
		return args
	}
	armed := func(s *Session) int {
		t.Helper()
		watches, err := s.jobManager.store.LoadWatches()
		if err != nil {
			t.Fatal(err)
		}
		return len(watches)
	}

	baseline := newSession(t)
	if _, err := jobWatchTool(baseline, valid(nil), 4096); err != nil || armed(baseline) != 1 {
		t.Fatalf("a valid watch request armed %d watches, err=%v; want one", armed(baseline), err)
	}

	for name, args := range map[string]map[string]any{
		"unknown_operation":  valid(map[string]any{"operation": "wat"}),
		"missing_operation":  valid(map[string]any{"operation": ""}),
		"events_not_a_list":  valid(map[string]any{"events": "bad"}),
		"filter_not_a_map":   valid(map[string]any{"event_filter": "bad"}),
		"unknown_job_source": valid(map[string]any{"source": "job_missing"}),
		"wildcard_source":    valid(map[string]any{"source": "*"}),
		"unwatchable_source": valid(map[string]any{"source": "garbage"}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t)
			if _, err := jobWatchTool(s, args, 4096); err == nil {
				t.Fatalf("job_watch accepted %v", args)
			}
			if n := armed(s); n != 0 {
				t.Fatalf("refused request armed %d watches", n)
			}
		})
	}
}

// job_list refuses a status or type filter it does not know instead of
// listing everything.
func TestJobListRefusesUnknownStatusOrTypeFilters(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	for name, args := range map[string]map[string]any{
		"status": {"status": []any{"bogus"}},
		"type":   {"type": []any{"bogus"}},
	} {
		if _, err := jobListTool(s, args, 4096); err == nil {
			t.Fatalf("%s: job_list accepted %v", name, args)
		}
	}
}

// A session that cannot create delegates reports the failed start rather than
// panicking, and no delegate exists afterwards.
func TestDelegateCreateWithoutAControllerReportsAFailedStart(t *testing.T) {
	t.Parallel()
	for name, owner := range map[string]*Session{"nil_session": nil, "no_controller": {}} {
		result := delegateRuntime{owner: owner}.create(context.Background(), delegateArgs{Task: "x"})
		if result.Err == nil || result.DelegateID != "" {
			t.Fatalf("%s: create = %+v, want a failed start without a delegate id", name, result)
		}
	}
}

// Removing the presentation bound must fail on the final registry output, even
// when the structured side channel still carries the complete page.
func TestJobListLabelPageBudget(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	ids := seedJobListLabels(t, s, 120)
	for _, tc := range []struct {
		name       string
		args       map[string]any
		start, end int
	}{
		{"default", nil, 0, 50},
		{"maximum", map[string]any{"limit": 100}, 0, 100},
		{"offset", map[string]any{"offset": 50}, 50, 100},
		{"last", map[string]any{"offset": 100}, 100, 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for repeat := range 2 {
				call, state := executeJobListLabels(t, s, tc.args)
				// The registry appends repeat-call guidance after its limiter.
				// Check the first final reply's budget and both replies' rows.
				budget := 20_000
				if repeat > 0 {
					budget += utf8.RuneCountInString(call.Output) - utf8.RuneCountInString(call.RecoverableOutput)
				}
				assertJobListLabelPage(t, call, state, ids[tc.start:tc.end], tc.start, 120, budget)
			}
		})
	}
}

func TestJobListLabelConfiguredBudget(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	ids := seedJobListLabels(t, s, 120)
	for _, budget := range []int{14_000, 1} {
		t.Run(strconv.Itoa(budget), func(t *testing.T) {
			s.reg.OverrideLimits(map[string]schema.ToolOutputLimit{"job_list": {MaxChars: budget}})
			if got := s.reg.Get("job_list").Limit.MaxChars; got != budget {
				t.Fatalf("effective limit = %d, want %d", got, budget)
			}
			call, state := executeJobListLabels(t, s, map[string]any{"limit": 100})
			if budget == 1 {
				if !call.Truncated || call.RecoverableOutput == "" || call.RecoverableOutput == call.Output {
					t.Fatal("impossible limit lost truncation recovery")
				}
				if got := jobListLabelIDs(call.RecoverableOutput); !slices.Equal(got, ids[:100]) {
					t.Fatalf("recoverable identities = %v", got)
				}
				if strings.ContainsAny(call.RecoverableOutput, "界🙂") {
					t.Fatal("impossible budget retained labels instead of fixed content only")
				}
			} else {
				assertJobListLabelPage(t, call, state, ids[:100], 0, 120, budget)
			}
			s.reg.OverrideLimits(map[string]schema.ToolOutputLimit{"job_list": {MaxChars: -1}})
			if got := s.reg.Get("job_list").Limit.MaxChars; got != budget {
				t.Fatalf("negative override changed limit to %d", got)
			}
		})
	}
	t.Run("line limit", func(t *testing.T) {
		s.reg.OverrideLimits(map[string]schema.ToolOutputLimit{"job_list": {MaxChars: 20_000, MaxLines: 3}})
		if got := s.reg.Get("job_list").Limit; got.MaxLines != 3 || got.MaxChars != 20_000 {
			t.Fatalf("effective limits = %+v", got)
		}
		call, state := executeJobListLabels(t, s, nil)
		if !call.Truncated || state.Count != 50 || !slices.Equal(jobListLabelIDs(call.RecoverableOutput), ids[:50]) {
			t.Fatal("line override changed page selection or lost recovery")
		}
	})
}

func TestJobListLabelsPreserveDurableBriefs(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	id := "dlg_preserved"
	d := stableToolDescriptor(s, id, "")
	d.Name = strings.Repeat("界", 201)
	d.Task = strings.Repeat("🙂\n\t", 1<<19)
	d.Description = d.Task
	seedJobListLabelDelegate(t, s, id, d, 1)
	path := filepath.Join(jobsDir(s.stateDir, s.ID()), "delegates.jsonl")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The existing detail renderer rejects JSON larger than its configured cap.
	s.reg.OverrideLimits(map[string]schema.ToolOutputLimit{"job_status": {MaxChars: 32 << 20}})
	for range 2 {
		call, state := executeJobListLabels(t, s, nil)
		if call.Truncated || utf8.RuneCountInString(call.Output) > 1000 {
			t.Errorf("single-row preview unbounded: %d runes, truncated %t", utf8.RuneCountInString(call.Output), call.Truncated)
		}
		if len(state.Items) != 1 || state.Items[0].Description != d.Description || state.Items[0].Task != d.Task || state.Items[0].Name != d.Name {
			t.Fatal("list mutated authoritative fields")
		}
		args, err := json.Marshal(map[string]any{"job_id": id})
		if err != nil {
			t.Fatal(err)
		}
		status := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{ID: "detail", Name: "job_status", Arguments: args})
		var detail delegateStatusResult
		if status.IsError {
			t.Fatalf("detail read: %v", status.Err)
		}
		if err := json.Unmarshal(status.ToolState, &detail); err != nil {
			t.Fatal(err)
		}
		if detail.Task != d.Task || detail.Description != d.Description || detail.Name != d.Name || detail.TranscriptRef != d.TranscriptRef {
			t.Fatal("detail read lost durable input")
		}
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("read mutated journal bytes")
	}
	aggregate := delegateAggregateSnapshot(t, s.delegateController, id)
	if !reflect.DeepEqual(aggregate.Descriptor, d) {
		t.Fatal("read mutated descriptor")
	}
}

func TestJobListLabelScope(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	for i, id := range []string{"dlg_parent", "dlg_child"} {
		parent := ""
		if i == 1 {
			parent = "dlg_parent"
		}
		d := stableToolDescriptor(s, id, parent)
		d.Description = strings.Repeat("界", 300)
		seedJobListLabelDelegate(t, s, id, d, i)
	}
	seedStableToolShell(t, s.jobManager, "job_shell", time.Unix(100, 0).UTC(), "completed")
	for _, tc := range []struct {
		args   map[string]any
		ids    []string
		depths []int
	}{
		{map[string]any{"type": []string{"delegate"}}, []string{"dlg_parent"}, []int{0}},
		{map[string]any{"include_descendants": true, "type": []string{"delegate"}, "status": []string{"idle"}}, []string{"dlg_parent", "dlg_child"}, []int{0, 1}},
		{map[string]any{"include_nested": true, "type": []string{"delegate"}}, []string{"dlg_parent", "dlg_child"}, []int{0, 1}},
		{map[string]any{"status": []string{"completed"}}, []string{"job_shell"}, []int{0}},
	} {
		call, state := executeJobListLabels(t, s, tc.args)
		assertJobListLabelPage(t, call, state, tc.ids, 0, len(tc.ids), 20_000)
		for i, row := range state.Items {
			if row.Depth != tc.depths[i] {
				t.Fatalf("depth = %d, want %d", row.Depth, tc.depths[i])
			}
		}
	}
}

func TestJobListLabelPreviewBoundaries(t *testing.T) {
	t.Parallel()
	fallback := strings.Repeat("λ", 201)
	for _, tc := range []struct {
		name, description         string
		command                   *string
		wantName, wantDescription string
	}{
		{strings.Repeat("界", 199), strings.Repeat("🙂", 199), nil, strings.Repeat("界", 199), strings.Repeat("🙂", 199)},
		{strings.Repeat("界", 200), strings.Repeat("🙂", 200), nil, strings.Repeat("界", 200), strings.Repeat("🙂", 200)},
		{strings.Repeat("界", 201), strings.Repeat("🙂", 201), nil, strings.Repeat("界", 199) + "…", strings.Repeat("🙂", 199) + "…"},
		{"\tα\nβ  ", "\rγ\tδ\n", nil, "α β", "γ δ"},
		{"", "", &fallback, "", strings.Repeat("λ", 199) + "…"},
		{"", "δ", &fallback, "", "δ"},
		{"", strings.Repeat(" ", 200) + "hidden", &fallback, "", "…"},
		{"", "", nil, "", ""},
	} {
		out := jobListResult{Items: []jobListEntry{{ID: "job_boundary", Type: "shell", Status: "completed", Name: tc.name, Description: tc.description, Command: tc.command}}, Count: 1, Total: 1}
		text := formatJobList(out, jobToolResultDefaultMaxChar)
		lines := strings.Split(text, "\n")
		if !utf8.ValidString(text) || len(lines) != 4 {
			t.Errorf("preview broke row structure: %d lines", len(lines))
			continue
		}
		parts := strings.Split(lines[1], "  ")
		want := strings.Join(slices.DeleteFunc([]string{tc.wantName, tc.wantDescription}, func(s string) bool { return s == "" }), " — ")
		if want == "" {
			if len(parts) != 4 {
				t.Errorf("empty labels left %d columns", len(parts))
			}
		} else if len(parts) != 5 || parts[3] != want {
			t.Errorf("bounded preview mismatch for source lengths %d/%d", utf8.RuneCountInString(tc.name), utf8.RuneCountInString(tc.description))
		}
	}
}

func TestJobListLabelNonpositiveBudget(t *testing.T) {
	t.Parallel()
	out := jobListResult{Count: 100, Total: 100}
	name, description := strings.Repeat("界", 200), strings.Repeat("🙂", 200)
	var ids []string
	for i := range 100 {
		id := fmt.Sprintf("dlg_unlimited_%03d", i)
		ids = append(ids, id)
		out.Items = append(out.Items, jobListEntry{ID: id, Type: "delegate", Status: "idle", Name: name, Description: description})
	}
	for _, budget := range []int{0, -1} {
		text := formatJobList(out, budget)
		if utf8.RuneCountInString(text) <= 20_000 || !slices.Equal(jobListLabelIDs(text), ids) {
			t.Fatalf("nonpositive budget %d lost the full bounded page", budget)
		}
		if strings.Count(text, name) != 100 || strings.Count(text, description) != 100 {
			t.Fatalf("nonpositive budget %d shortened previews", budget)
		}
	}
}

func TestJobListLabelFixedContentBudget(t *testing.T) {
	t.Parallel()
	reason := strings.Repeat("R", 600)
	exit := 17
	out := jobListResult{
		Items: []jobListEntry{{ID: "job_fixed", Type: "shell", Status: "command_exited_nonzero", Depth: 2,
			Name: strings.Repeat("界", 201), Description: strings.Repeat("🙂", 201), Reason: &reason, ExitCode: &exit, TotalBytes: 123}},
		Count: 1, Total: 1, TurnSlots: &turnSlotOccupancy{InUse: 2, Cap: 3, Jobs: 1, Drives: 1}, DelegationAllowance: 4,
		Watches:       []watch.Summary{{ID: "watch_active", Source: "job_fixed", Condition: strings.Repeat("C", 100)}},
		RecentWatches: []watch.RecentSummary{{ID: "watch_recent", Source: "self", EndReason: strings.Repeat("E", 100), Deliveries: 5}},
	}
	for _, budget := range []int{1200, 500} {
		text := formatJobList(out, budget)
		if !strings.Contains(text, reason) || !strings.Contains(text, out.Watches[0].Condition) || !strings.Contains(text, out.RecentWatches[0].EndReason) {
			t.Fatal("fixed evidence shortened to fit labels")
		}
		if !slices.Equal(jobListLabelIDs(text), []string{"job_fixed"}) {
			t.Fatal("fixed identity lost")
		}
		if budget == 1200 {
			if utf8.RuneCountInString(text) > budget || !strings.ContainsAny(text, "界🙂") {
				t.Fatal("fitting budget did not retain bounded previews")
			}
		} else if utf8.RuneCountInString(text) <= budget || strings.ContainsAny(text, "界🙂") {
			t.Fatal("impossible budget did not leave fixed evidence for registry recovery")
		}
	}
}

func TestJobListLabelEffectiveLimit(t *testing.T) {
	t.Parallel()
	if jobListOutputMaxChars(nil) != 20_000 || jobListOutputMaxChars(tooldefs.NewRegistry()) != 20_000 {
		t.Fatal("missing tool lost default limit")
	}
	s := newTestSession(t)
	for _, budget := range []int{0, -1, 1, 12_000} {
		reg := tooldefs.NewRegistry()
		registered := *s.reg.Get("job_list")
		registered.Limit.MaxChars = budget
		if err := reg.Register(registered); err != nil {
			t.Fatal(err)
		}
		want := budget
		if budget == 0 {
			want = 20_000 // Register resolves zero to the tool's default.
		}
		if got := jobListOutputMaxChars(reg); got != want {
			t.Fatalf("effective budget = %d, want %d", got, want)
		}
	}
}

func seedJobListLabels(t *testing.T, s *Session, count int) []string {
	t.Helper()
	ids := make([]string, count)
	for i := range ids {
		ids[i] = fmt.Sprintf("dlg_preview_%03d", i)
		d := stableToolDescriptor(s, ids[i], "")
		d.Name = strings.Repeat("界", 250)
		d.Description = strings.Repeat("🙂", 250) + "\n\tEND"
		if i == 0 {
			d.Description += strings.Repeat("x", 4<<20)
		}
		d.Task = d.Description
		seedJobListLabelDelegate(t, s, ids[i], d, i)
	}
	return ids
}

func seedJobListLabelDelegate(t *testing.T, s *Session, id string, d delegatestore.Descriptor, index int) {
	t.Helper()
	started := time.Unix(int64(1000-index*2), 0).UTC()
	packet := delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: json.RawMessage(`"opaque-packet"`)}
	c := s.delegateController
	c.mu.Lock()
	_, err := c.appendLocked(
		delegatestore.Event{Kind: delegatestore.EventDelegateCreated, DelegateID: id, Created: &delegatestore.DelegateCreated{Descriptor: d}},
		delegateControllerRunStartedEvent(id, 1, delegatestore.TriggerInitial, started),
		delegatetree.RunFinishedEvent(delegateLeaseToCore(delegateLease{delegateID: id, generation: 1}), delegatestore.OutcomeCompleted, delegatestore.DispositionReported, "", started.Add(time.Second), delegatetree.DeliveryID(id, 1), &packet),
	)
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
}

func executeJobListLabels(t *testing.T, s *Session, args map[string]any) (tooldefs.ExecResult, jobListResult) {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	call := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{ID: "list", Name: "job_list", Arguments: raw})
	if call.IsError || call.Err != nil {
		t.Fatalf("job_list: %v", call.Err)
	}
	var state jobListResult
	if err := json.Unmarshal(call.ToolState, &state); err != nil {
		t.Fatal(err)
	}
	return call, state
}

func jobListLabelIDs(text string) []string {
	var ids []string
	for line := range strings.SplitSeq(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && (strings.HasPrefix(fields[0], "dlg_") || strings.HasPrefix(fields[0], "job_")) {
			ids = append(ids, fields[0])
		}
	}
	return ids
}

func assertJobListLabelPage(t *testing.T, call tooldefs.ExecResult, state jobListResult, ids []string, offset, total, budget int) {
	t.Helper()
	if call.Truncated || !utf8.ValidString(call.Output) || utf8.RuneCountInString(call.Output) > budget {
		t.Errorf("page output: %d runes, truncated %t", utf8.RuneCountInString(call.Output), call.Truncated)
	}
	if got := jobListLabelIDs(call.Output); !slices.Equal(got, ids) {
		t.Errorf("page identities = %v, want %v", got, ids)
	}
	if state.Total != total || state.Offset != offset || state.Count != len(ids) || len(state.Items) != len(ids) {
		t.Fatalf("page metadata: total %d offset %d count %d items %d", state.Total, state.Offset, state.Count, len(state.Items))
	}
	for i, row := range state.Items {
		if row.ID != ids[i] || row.TranscriptRef == nil {
			t.Fatalf("row %d identity/reference lost", i)
		}
		if row.Type == "delegate" && (row.Status != "idle" || *row.TranscriptRef != "local:child-"+ids[i] || row.DurationMS == nil || *row.DurationMS != 1000 || row.EndedAt == nil) {
			t.Fatalf("row %d lifecycle/reference changed", i)
		}
	}
	// The page footer's numbers are data, independent of its surrounding copy.
	_, footer, ok := strings.Cut(call.Output, "\n\n")
	if !ok {
		t.Error("page footer missing")
		return
	}
	footer, _, _ = strings.Cut(footer, "\n")
	got := regexp.MustCompile(`[0-9]+`).FindAllString(footer, -1)
	want := []string{strconv.Itoa(len(ids))}
	if offset > 0 || total > len(ids) {
		want = []string{strconv.Itoa(offset + 1), strconv.Itoa(offset + len(ids)), strconv.Itoa(total)}
	}
	if !slices.Equal(got, want) {
		t.Errorf("footer numbers = %v, want %v", got, want)
	}
}

func BenchmarkFormatJobListLabels(b *testing.B) {
	for _, count := range []int{50, 100} {
		for _, size := range []int{200, 4 << 20} {
			b.Run(fmt.Sprintf("rows%d/bytes%d", count, size), func(b *testing.B) {
				description := strings.Repeat("x", size)
				out := jobListResult{Count: count, Total: count}
				for i := range count {
					out.Items = append(out.Items, jobListEntry{ID: fmt.Sprintf("dlg_%03d", i), Type: "delegate", Status: "idle", Name: strings.Repeat("n", 200), Description: description})
				}
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					text := formatJobList(out, jobToolResultDefaultMaxChar)
					b.ReportMetric(float64(utf8.RuneCountInString(text)), "output-runes")
				}
			})
		}
	}
}

func jobListState(t *testing.T, s *Session, args map[string]any) jobListResult {
	t.Helper()
	value, err := jobListTool(s, args, 1<<20)
	if err != nil {
		t.Fatalf("jobListTool: %v", err)
	}
	stateResult, ok := value.(tooldefs.StateResult)
	if !ok {
		t.Fatalf("jobListTool result = %T, want StateResult", value)
	}
	result, ok := stateResult.State.(jobListResult)
	if !ok {
		t.Fatalf("jobListTool state = %T, want jobListResult", stateResult.State)
	}
	return result
}

func TestJobListIncludesDelegateWithoutActivationAlias(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	started := time.Unix(100, 0).UTC()
	seedStableToolDelegate(t, s, "dlg_listed", "", started, started.Add(time.Second))

	result := jobListState(t, s, nil)
	if len(result.Items) != 1 {
		t.Fatalf("job_list items = %#v, want one stable delegate", result.Items)
	}
	item := result.Items[0]
	if item.ID != "dlg_listed" || item.Kind != jobstore.DelegateResourceType || item.Type != jobstore.DelegateResourceType {
		t.Fatalf("stable delegate row = %#v", item)
	}
	if item.JobID != "" || item.ParentJobID != nil {
		t.Fatalf("stable delegate row exposes activation aliases: %#v", item)
	}
}

func TestJobListRowIsLean(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	record, err := s.jobManager.createShell(createShellOpts{Command: "sleep 30", Description: "lean shell"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, record.JobID) })

	result := jobListState(t, s, nil)
	if len(result.Items) != 1 {
		t.Fatalf("job_list items = %#v, want one shell", result.Items)
	}
	item := result.Items[0]
	if item.ID != record.JobID || item.Type != string(jobstore.JobShell) || item.TranscriptRef == nil || *item.TranscriptRef != jobstore.ShellTranscriptRef(record.JobID) || item.Resumable != nil {
		t.Fatalf("lean shell row = %#v", item)
	}
	rendered := formatJobList(result, jobToolResultDefaultMaxChar)
	for _, banned := range []string{"visible_to_session_id", "null", "{"} {
		if strings.Contains(rendered, banned) {
			t.Fatalf("lean job_list output contains %q:\n%s", banned, rendered)
		}
	}
	if !strings.Contains(rendered, "lean shell") || !strings.Contains(rendered, "bytes") {
		t.Fatalf("shell row lacks label or output size:\n%s", rendered)
	}
	if !strings.Contains(rendered, "transcript_ref "+jobstore.ShellTranscriptRef(record.JobID)) {
		t.Fatalf("shell row lacks transcript_ref:\n%s", rendered)
	}
}

func TestJobListDefaultListingOmitsDepth(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	record, err := s.jobManager.createShell(createShellOpts{Command: "sleep 1", Description: "job"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, record.JobID) })
	value, err := jobListTool(s, nil, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(handlerJSON(t, value)), `"depth"`) {
		t.Fatalf("default job_list output contains depth: %s", handlerJSON(t, value))
	}
}

func TestJobListWatchesOmittedWhenNoneConfigured(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	result := jobListState(t, s, nil)
	if len(result.Watches) != 0 || len(result.RecentWatches) != 0 {
		t.Fatalf("idle job_list supervision = watches %#v recent %#v", result.Watches, result.RecentWatches)
	}
}

func TestJobListEnumeratesActiveWatch(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	record, err := s.jobManager.createShell(createShellOpts{Command: "sleep 30", Description: "watched shell"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, record.JobID) })
	if _, err := s.jobManager.configureWatch(watch.Request{Target: record.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatal(err)
	}
	result := jobListState(t, s, nil)
	if len(result.Watches) != 1 || result.Watches[0].Source != record.JobID || result.Watches[0].Condition != "output_match: ready" {
		t.Fatalf("active watches = %#v", result.Watches)
	}
	if _, err := time.Parse(time.RFC3339Nano, result.Watches[0].CreatedAt); err != nil {
		t.Fatalf("watch created_at = %q: %v", result.Watches[0].CreatedAt, err)
	}
}

func TestJobListWatchReflectsDeliveries(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.jobManager.enqueue = func(delivery.JobNotification) {}
	installWatchBelowValidation(t, s.jobManager, watch.Request{Target: watch.Caller, Events: []string{"communicate"}})
	for range 3 {
		onSessionEventKD(s.jobManager, events.EventCommunicate, nil)
	}
	result := jobListState(t, s, nil)
	if len(result.Watches) != 1 || result.Watches[0].Deliveries != 3 {
		t.Fatalf("watch deliveries = %#v, want 3", result.Watches)
	}
}

func TestJobListReportsDelegationAllowance(t *testing.T) {
	t.Parallel()
	// Reported exactly when some legal grant lets the child delegate, matching
	// the delegate schema's own elision of the parameter.
	for _, tc := range []struct{ own, want int }{{2, 2}, {3, 3}, {1, 0}, {0, 0}} {
		s := newTestSession(t)
		s.delegationAllowance = tc.own
		if result := jobListState(t, s, nil); result.DelegationAllowance != tc.want {
			t.Errorf("allowance %d: delegation_allowance reported %d, want %d", tc.own, result.DelegationAllowance, tc.want)
		}
	}
}

func TestJobListSurfacesRecentWatches(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	record, err := s.jobManager.createShell(createShellOpts{Command: "sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, record.JobID) })
	res, err := s.jobManager.configureWatch(watch.Request{Target: record.JobID, OutputMatch: "ready"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.jobManager.clearWatchByID(res.WatchID); err != nil {
		t.Fatal(err)
	}
	result := jobListState(t, s, nil)
	if len(result.RecentWatches) != 1 || result.RecentWatches[0].Source != record.JobID || result.RecentWatches[0].EndReason != "cleared" {
		t.Fatalf("recent watches = %#v", result.RecentWatches)
	}
}

func seedShellJobRecords(t *testing.T, s *Session, count int) {
	t.Helper()
	base := time.Unix(1_700_000_000, 0).UTC()
	for i := range count {
		started := base.Add(time.Duration(i) * time.Second)
		jobID := fmt.Sprintf("job_seed_%03d", i)
		if err := s.jobManager.appendJobEvents([]jobstore.Event{
			{Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &started},
			{Kind: jobstore.EventJobFinished, TS: started, JobID: jobID, Status: jobstore.StatusCompleted},
		}); err != nil {
			t.Fatalf("seed job %d: %v", i, err)
		}
	}
}

func callJobListText(t *testing.T, s *Session, argsJSON string) string {
	t.Helper()
	call := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{ID: "list", Name: "job_list", Arguments: json.RawMessage(argsJSON)})
	if call.IsError {
		t.Fatalf("job_list returned error: %s", call.Output)
	}
	return call.Output
}

func TestJobListOffsetWindowing(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	seedShellJobRecords(t, s, 120)
	for args, want := range map[string]string{
		`{"limit":50,"offset":50}`:  "showing 51-100 of 120 jobs.",
		`{"limit":50,"offset":100}`: "showing 101-120 of 120 jobs.",
		`{"limit":100}`:             "showing 1-100 of 120 jobs.",
		`{"limit":50,"offset":150}`: "showing none of 120 jobs (offset 150 past end).",
	} {
		if output := callJobListText(t, s, args); !strings.Contains(output, want) {
			t.Fatalf("job_list %s lacks %q:\n%s", args, want, output)
		}
	}
	call := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{ID: "list", Name: "job_list", Arguments: json.RawMessage(`{"offset":-1}`)})
	if !call.IsError {
		t.Fatal("negative offset accepted")
	}
}

func TestJobListShowsTurnSlotOccupancy(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.driveCounter = supervision.NewTreeCounter(defaultMaxConcurrentDriveTurns)
	t.Cleanup(func() {
		s.delegateController.mu.Lock()
		s.delegateController.releaseCapacityLocked(delegateTurnCapacity)
		s.delegateController.mu.Unlock()
	})
	s.delegateController.mu.Lock()
	reserved := s.delegateController.reserveCapacityLocked(delegateTurnCapacity)
	s.delegateController.mu.Unlock()
	if !reserved {
		t.Fatal("setup reserves failed")
	}
	slot, ok := s.reserveDriveSlot()
	if !ok {
		t.Fatal("setup reserves failed")
	}
	t.Cleanup(slot.Release)
	output := callJobListText(t, s, `{}`)
	if !strings.Contains(output, "delegate turn slots: 1/50 in use (1 jobs, 1 drive turns).") {
		t.Fatalf("occupancy line missing: %q", output)
	}
}

func TestJobListDelegateByteCountsAndPhase(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	started := time.Unix(100, 0).UTC()
	ended := started.Add(time.Second)

	seedStableToolRunningDelegate(t, s, "dlg_run", "", started)
	seedStableToolDelegate(t, s, "dlg_done", "", started, ended)

	result := jobListState(t, s, nil)
	if len(result.Items) != 2 {
		t.Fatalf("job_list items = %d, want 2", len(result.Items))
	}

	var runItem, doneItem *jobListEntry
	for i := range result.Items {
		switch result.Items[i].ID {
		case "dlg_run":
			runItem = &result.Items[i]
		case "dlg_done":
			doneItem = &result.Items[i]
		}
	}
	if runItem == nil || doneItem == nil {
		t.Fatalf("missing expected delegates: %#v", result.Items)
	}
	if runItem.Phase != "running" {
		t.Errorf("running delegate phase = %q, want running", runItem.Phase)
	}
	if doneItem.Phase != "idle" {
		t.Errorf("finished delegate phase = %q, want idle", doneItem.Phase)
	}

	output := callJobListText(t, s, `{}`)
	for line := range strings.SplitSeq(output, "\n") {
		if strings.HasPrefix(line, "dlg_run") {
			if strings.Contains(line, "bytes") {
				t.Errorf("running delegate must omit bytes token entirely: %q", line)
			}
			if !strings.Contains(line, "phase running") {
				t.Errorf("running delegate lacks phase: %q", line)
			}
			if !strings.Contains(line, "running_for_ms") || !strings.Contains(line, "quiet_for_ms") {
				t.Errorf("running delegate lacks running/quiet clocks: %q", line)
			}
			if !strings.Contains(line, "transcript_ref local:child-dlg_run") {
				t.Errorf("running delegate lacks transcript_ref: %q", line)
			}
		}
		if strings.HasPrefix(line, "dlg_done") {
			if strings.Contains(line, "bytes") {
				t.Errorf("finished delegate must omit bytes token entirely: %q", line)
			}
			if !strings.Contains(line, "phase idle") {
				t.Errorf("finished delegate lacks phase: %q", line)
			}
			if !strings.Contains(line, "transcript_ref local:child-dlg_done") {
				t.Errorf("finished delegate lacks transcript_ref: %q", line)
			}
		}
	}
}

func TestJobListRowRendersOrientationFieldsShell(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	record, err := s.jobManager.createShell(createShellOpts{Command: "sleep 30", Description: "running shell"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { finishRunningTestJob(t, s.jobManager, record.JobID) })

	output := callJobListText(t, s, `{}`)
	var shellLine string
	for line := range strings.SplitSeq(output, "\n") {
		if strings.HasPrefix(line, record.JobID) {
			shellLine = line
			break
		}
	}
	if shellLine == "" {
		t.Fatalf("job_list output missing shell row: %q", output)
	}
	if !strings.Contains(shellLine, "phase process_running") {
		t.Errorf("shell row lacks phase: %q", shellLine)
	}
	if !strings.Contains(shellLine, "running_for_ms") {
		t.Errorf("shell row lacks running_for_ms: %q", shellLine)
	}
	if !strings.Contains(shellLine, "quiet_for_ms") {
		t.Errorf("shell row lacks quiet_for_ms: %q", shellLine)
	}
	if !strings.Contains(shellLine, "transcript_ref "+jobstore.ShellTranscriptRef(record.JobID)) {
		t.Errorf("shell row lacks transcript_ref: %q", shellLine)
	}
}

func TestJobListFiltersWithoutReDecodingUnchangedHistoricalJobs(t *testing.T) {
	// Not parallel: wraps package-level jobstore.DecodeJournalEvent and uses testing.AllocsPerRun.
	s := newTestSession(t)
	base := time.Unix(1_700_000_000, 0).UTC()
	appendCompletedShellBatch := func(startIdx, endIdx int) {
		t.Helper()
		events := make([]jobstore.Event, 0, 2*(endIdx-startIdx))
		for i := startIdx; i < endIdx; i++ {
			started := base.Add(time.Duration(i) * time.Second)
			ended := started.Add(time.Second)
			jobID := fmt.Sprintf("job_hist_%03d", i)
			events = append(events,
				jobstore.Event{
					Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell,
					Command: fmt.Sprintf("cmd_%03d", i), Description: fmt.Sprintf("desc_%03d", i),
					OwnerSessionID: s.ID(), VisibleToSession: s.ID(), StartedAt: &started,
				},
				jobstore.Event{
					Kind: jobstore.EventJobFinished, TS: ended, JobID: jobID, Status: jobstore.StatusCompleted, EndedAt: &ended,
				},
			)
		}
		if err := s.jobManager.appendJobEvents(events); err != nil {
			t.Fatal(err)
		}
	}

	const (
		smallHistory = 10
		largeHistory = 210
		liveJobID    = "job_live_running"
	)
	appendCompletedShellBatch(0, smallHistory)

	liveStarted := base.Add(time.Hour)
	journalJob(t, s.jobManager, liveJobID, s.ID(), "", liveStarted)
	_ = runLiveJob(s.jobManager, liveJobID, "")
	liveRun, _, _ := s.jobManager.recordForRead(liveJobID)
	liveRec := liveRun.Rec
	liveRec.OwnerSessionID = s.ID()
	liveRec.VisibleToSession = s.ID()
	liveRec.StartedAt = liveStarted
	liveRec.Command = "sleep 30"
	liveRec.Description = "desc_running"

	dlgStarted := base.Add(2 * time.Hour)
	seedStableToolRunningDelegate(t, s, "dlg_running", "", dlgStarted)
	seedStableToolDelegate(t, s, "dlg_completed", "", dlgStarted, dlgStarted.Add(time.Second))

	if _, _, err := s.jobManager.listing().ListPage(jobview.Filter{}); err != nil {
		t.Fatal(err)
	}

	var decoded atomic.Int64
	oldDecode := jobstore.DecodeJournalEvent
	jobstore.DecodeJournalEvent = func(data []byte, v any) error {
		decoded.Add(1)
		return oldDecode(data, v)
	}
	t.Cleanup(func() { jobstore.DecodeJournalEvent = oldDecode })

	itemIDs := func(items []jobListEntry) []string {
		ids := make([]string, len(items))
		for i, item := range items {
			ids[i] = item.ID
		}
		slices.Sort(ids)
		return ids
	}
	// Average allocations over many calls so incidental allocations dilute
	// well below the per-call growth bound.
	const allocRuns = 50
	measureFiltered := func(args map[string]any, wantIDs []string) float64 {
		t.Helper()
		var got jobListResult
		allocs := testing.AllocsPerRun(allocRuns, func() {
			got = jobListState(t, s, args)
		})
		if got.Total != len(wantIDs) || !slices.Equal(itemIDs(got.Items), wantIDs) {
			t.Fatalf("job_list(%v) = total %d ids %v, want %v", args, got.Total, itemIDs(got.Items), wantIDs)
		}
		return allocs
	}

	wantRunning := []string{"dlg_running", liveJobID}
	wantDelegates := []string{"dlg_completed", "dlg_running"}
	runningArgs := map[string]any{"status": []any{"running"}, "limit": 10}
	delegateArgs := map[string]any{"type": []any{"delegate"}, "limit": 10}

	smallRunningAllocs := measureFiltered(runningArgs, wantRunning)
	smallDelegateAllocs := measureFiltered(delegateArgs, wantDelegates)
	if got := decoded.Load(); got != 0 {
		t.Fatalf("warm small-history job_list decoded %d events, want 0", got)
	}

	// Grow nonmatching completed shell history by 200 rows, warm the fold once,
	// and verify filtered queries neither decode journal lines nor scale
	// allocations with nonmatching historical rows.
	jobstore.DecodeJournalEvent = oldDecode
	appendCompletedShellBatch(smallHistory, largeHistory)
	if _, _, err := s.jobManager.listing().ListPage(jobview.Filter{}); err != nil {
		t.Fatal(err)
	}
	decoded.Store(0)
	jobstore.DecodeJournalEvent = func(data []byte, v any) error {
		decoded.Add(1)
		return oldDecode(data, v)
	}

	largeRunningAllocs := measureFiltered(runningArgs, wantRunning)
	largeDelegateAllocs := measureFiltered(delegateArgs, wantDelegates)
	t.Logf("filtered job_list allocs: running small=%.0f large=%.0f; delegate small=%.0f large=%.0f",
		smallRunningAllocs, largeRunningAllocs, smallDelegateAllocs, largeDelegateAllocs)
	if largeRunningAllocs > smallRunningAllocs+10 {
		t.Fatalf("running job_list allocations grew with nonmatching history: %d completed shells=%.0f, %d completed shells=%.0f",
			smallHistory, smallRunningAllocs, largeHistory, largeRunningAllocs)
	}
	if largeDelegateAllocs > smallDelegateAllocs+10 {
		t.Fatalf("delegate job_list allocations grew with nonmatching history: %d completed shells=%.0f, %d completed shells=%.0f",
			smallHistory, smallDelegateAllocs, largeHistory, largeDelegateAllocs)
	}

	completedShells := jobListState(t, s, map[string]any{"status": []any{"completed"}, "type": []any{"shell"}, "limit": 5})
	if completedShells.Total != largeHistory || len(completedShells.Items) != 5 {
		t.Fatalf("completed shell job_list = total %d count %d, want total %d count 5",
			completedShells.Total, len(completedShells.Items), largeHistory)
	}
	if completedShells.Items[0].Command == nil || *completedShells.Items[0].Command == "" || completedShells.Items[0].Description == "" {
		t.Fatalf("completed shell item missing command or description: %#v", completedShells.Items[0])
	}
	if got := decoded.Load(); got != 0 {
		t.Fatalf("warm large-history job_list decoded %d events, want 0", got)
	}
}

// TestCovJobListFilterFromArgs covers jobListFilterFromArgs.
func TestCovJobListFilterFromArgs(t *testing.T) {
	t.Parallel()
	// Default filter.
	f, err := jobListFilterFromArgs(map[string]any{})
	if err != nil || f.Limit != defaultJobListLimit || f.Offset != 0 {
		t.Fatalf("default filter = %+v, err = %v", f, err)
	}

	// Custom limit and offset.
	f, err = jobListFilterFromArgs(map[string]any{"limit": 5, "offset": 10})
	if err != nil || f.Limit != 5 || f.Offset != 10 {
		t.Fatalf("custom filter = %+v, err = %v", f, err)
	}

	// Limit exceeding max.
	f, err = jobListFilterFromArgs(map[string]any{"limit": maxJobListLimit + 100})
	if err != nil || f.Limit != maxJobListLimit {
		t.Fatalf("clamped limit = %d, err = %v", f.Limit, err)
	}

	// Limit <= 0 error.
	_, err = jobListFilterFromArgs(map[string]any{"limit": 0})
	if err == nil || !strings.Contains(err.Error(), "limit must be greater than 0") {
		t.Fatalf("expected limit error, got %v", err)
	}
	_, err = jobListFilterFromArgs(map[string]any{"limit": -1})
	if err == nil {
		t.Fatal("expected error for negative limit")
	}

	// Negative offset error.
	_, err = jobListFilterFromArgs(map[string]any{"offset": -1})
	if err == nil || !strings.Contains(err.Error(), "offset must be non-negative") {
		t.Fatalf("expected offset error, got %v", err)
	}

	// Statuses and types.
	f, err = jobListFilterFromArgs(map[string]any{
		"status":              []any{"running", "completed"},
		"type":                []any{"shell"},
		"include_nested":      true,
		"include_descendants": true,
	})
	if err != nil || !reflect.DeepEqual(f.Statuses, []jobstore.Status{jobstore.StatusRunning, jobstore.StatusCompleted}) || !reflect.DeepEqual(f.Types, []jobstore.JobType{jobstore.JobShell}) || !f.IncludeNested || !f.IncludeDescendants {
		t.Fatalf("statuses/types filter = %+v, err = %v", f, err)
	}
}

// TestCovJobListItemActivity covers jobListItemActivity.
func TestCovJobListItemActivity(t *testing.T) {
	t.Parallel()
	// LatestActivitySortAt set — returned directly.
	sortAt := time.Date(2026, 8, 24, 12, 4, 0, 123, time.UTC)
	lastAt := time.Date(2026, 8, 24, 12, 3, 0, 456, time.UTC)
	endedAt := time.Date(2026, 8, 24, 12, 2, 0, 789, time.UTC)
	startedAt := time.Date(2026, 8, 24, 12, 1, 0, 321, time.UTC)
	lastRaw := lastAt.Format(time.RFC3339Nano)
	endedRaw := endedAt.Format(time.RFC3339Nano)
	startedRaw := startedAt.Format(time.RFC3339Nano)
	item := jobListEntry{LatestActivitySortAt: sortAt, LastActivity: &lastRaw, EndedAt: &endedRaw, StartedAt: startedRaw}
	if got := jobListItemActivity(item); !got.Equal(sortAt) {
		t.Fatalf("sort activity = %v, want %v", got, sortAt)
	}

	// Without the explicit sort field, LastActivity wins over both fallbacks.
	item.LatestActivitySortAt = time.Time{}
	if got := jobListItemActivity(item); !got.Equal(lastAt) {
		t.Fatalf("last activity = %v, want %v", got, lastAt)
	}

	// EndedAt wins when LastActivity is absent.
	item.LastActivity = nil
	if got := jobListItemActivity(item); !got.Equal(endedAt) {
		t.Fatalf("ended activity = %v, want %v", got, endedAt)
	}

	// StartedAt is the final timestamp fallback.
	item.EndedAt = nil
	if got := jobListItemActivity(item); !got.Equal(startedAt) {
		t.Fatalf("started activity = %v, want %v", got, startedAt)
	}

	// Nothing set — zero time.
	item = jobListEntry{}
	got := jobListItemActivity(item)
	if !got.IsZero() {
		t.Fatal("should return zero time")
	}

	// Invalid LastActivity falls through to the exact EndedAt value.
	bad := "not-a-time"
	item = jobListEntry{LastActivity: &bad, EndedAt: &endedRaw, StartedAt: startedRaw}
	got = jobListItemActivity(item)
	if !got.Equal(endedAt) {
		t.Fatalf("invalid LastActivity fallback = %v, want %v", got, endedAt)
	}

	// Empty LastActivity also falls through to the exact EndedAt value.
	empty := ""
	item = jobListEntry{LastActivity: &empty, EndedAt: &endedRaw, StartedAt: startedRaw}
	got = jobListItemActivity(item)
	if !got.Equal(endedAt) {
		t.Fatalf("empty LastActivity fallback = %v, want %v", got, endedAt)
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

// TestCovProjectDelegateListItem is a helper test covering the projection
// of a stable delegate into a job list entry (used by job_list).
func TestCovProjectDelegateListItem(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	startedAt := now.Add(-10 * time.Second)
	endedAt := now.Add(-2 * time.Second)
	latestActivityAt := now.Add(-3 * time.Second)
	entry := projectDelegateListItem(now, delegateVisibleRow{
		depth: 2,
		snapshot: delegateSnapshot{
			id: "dlg_1", parentID: "dlg_parent", lifecycle: delegateLifecycleIdle,
			runStartedAt: startedAt, latestActivityAt: latestActivityAt,
			resumable: false, notResumableReason: "exhausted", transcriptRef: "local:child_1",
			descriptor: delegatestore.Descriptor{
				Description: "worker", OwnerSessionID: "owner", VisibleSessionID: "visible",
				Task: "do work", AgentType: "researcher", ResolvedModel: "model-x",
				Config: schema.ConfigSnapshot{ReasoningEffort: "high"},
			},
			lastOutcome: &delegatestore.Outcome{Reason: "budget", EndedAt: endedAt, ExhaustionBudget: delegatestore.ExhaustionBudgetTurns, ExhaustionLimit: 42},
		},
	})
	if entry.ID != "dlg_1" || entry.Kind != "delegate" || entry.Type != "delegate" || entry.Status != string(delegateLifecycleIdle) || entry.Description != "worker" || entry.OwnerSessionID != "owner" || entry.VisibleToSessionID != "visible" {
		t.Fatalf("projected identity = %+v", entry)
	}
	if entry.TranscriptRef == nil || *entry.TranscriptRef != "local:child_1" || entry.Resumable == nil || *entry.Resumable || entry.NotResumableReason == nil || *entry.NotResumableReason != "exhausted" {
		t.Fatalf("projected resume fields = %+v", entry)
	}
	if entry.StartedAt != startedAt.Format(time.RFC3339Nano) || entry.DurationMS == nil || *entry.DurationMS != 8000 || entry.LastActivity == nil || *entry.LastActivity != latestActivityAt.Format(time.RFC3339Nano) || !entry.LatestActivitySortAt.Equal(latestActivityAt) {
		t.Fatalf("projected timing = %+v", entry)
	}
	if entry.Depth != 2 || entry.Task != "do work" || entry.AgentType != "researcher" || entry.Model != "model-x" || entry.ReasoningEffort != "high" || entry.ParentDelegateID == nil || *entry.ParentDelegateID != "dlg_parent" {
		t.Fatalf("projected delegate fields = %+v", entry)
	}
	if entry.Reason == nil || *entry.Reason != "budget" || entry.EndedAt == nil || *entry.EndedAt != endedAt.Format(time.RFC3339Nano) || entry.ExhaustionBudget != string(delegatestore.ExhaustionBudgetTurns) || entry.ExhaustionLimit != 42 {
		t.Fatalf("projected outcome = %+v", entry)
	}
}

func watchToolResult(t *testing.T, cfg *watchConfig) watch.ToolResult {
	t.Helper()
	value, err := watch.MarshalResult(watchResultFromConfig(cfg, false), 0)
	if err != nil {
		t.Fatalf("watch.MarshalResult: %v", err)
	}
	state, ok := value.(tooldefs.StateResult)
	if !ok {
		t.Fatalf("value = %T, want tooldefs.StateResult", value)
	}
	out, ok := state.State.(watch.ToolResult)
	if !ok {
		t.Fatalf("state = %T, want watch.ToolResult", state.State)
	}
	return out
}

// TestMarshalWatchResult_TimerFieldsSurviveConfigToToolResult crosses both hops a
// timer takes on its way to the model: watchResultFromConfig reads the config's
// seconds and drops the derived progressIntervalMS, and marshalWatchResult routes
// those seconds into after_seconds or repeat_seconds by oneShot.
func TestMarshalWatchResult_TimerFieldsSurviveConfigToToolResult(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		cfg                *watchConfig
		afterSeconds       int
		repeatSeconds      int
		note               string
		progressIntervalMS int
	}{
		{
			name:          "repeat timer",
			cfg:           &watchConfig{timer: true, timerSeconds: 300, progressIntervalMS: 300000, note: "n"},
			repeatSeconds: 300,
			note:          "n",
		},
		{
			name:         "one-shot timer",
			cfg:          &watchConfig{timer: true, oneShot: true, timerSeconds: 600, progressIntervalMS: 600000},
			afterSeconds: 600,
		},
		{
			name:               "job progress watch",
			cfg:                &watchConfig{progressIntervalMS: 1000},
			progressIntervalMS: 1000,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := watchToolResult(t, tc.cfg)
			if out.AfterSeconds != tc.afterSeconds {
				t.Errorf("after_seconds = %d, want %d", out.AfterSeconds, tc.afterSeconds)
			}
			if out.RepeatSeconds != tc.repeatSeconds {
				t.Errorf("repeat_seconds = %d, want %d", out.RepeatSeconds, tc.repeatSeconds)
			}
			if out.Note != tc.note {
				t.Errorf("note = %q, want %q", out.Note, tc.note)
			}
			if out.ProgressIntervalMS != tc.progressIntervalMS {
				t.Errorf("progress_interval_ms = %d, want %d", out.ProgressIntervalMS, tc.progressIntervalMS)
			}
		})
	}
}

func TestMarshalWatchResult_EventEverySurvivesConfigToToolResult(t *testing.T) {
	t.Parallel()
	cfg := &watchConfig{
		watchID:      "watch_every",
		sourcePublic: "self",
		events:       []string{"communicate"},
		triggerEvery: 2,
	}
	out := watchToolResult(t, cfg)
	if out.Every != 2 {
		t.Fatalf("every = %d, want 2", out.Every)
	}
	if got := watch.FormatResult(out); !strings.Contains(got, "events: communicate every 2") {
		t.Fatalf("create text = %q, want the every echo", got)
	}
}

func TestJobWatchTool_TimerRefusedWhenTurnEndsProcess(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.cfg.TurnEndsProcess = true
	for _, tc := range []struct {
		name string
		args string
	}{
		{"after_seconds", `{"operation":"create","after_seconds":300}`},
		{"repeat_seconds", `{"operation":"create","repeat_seconds":300}`},
	} {
		res := callJobWatchTool(t, s, "refused-"+tc.name, tc.args)
		if !res.IsError {
			t.Fatalf("%s run-mode timer create succeeded: %+v", tc.name, res)
		}
	}
	if got := s.jobManager.watchCount(); got != 0 {
		t.Fatalf("refused timer installed %d watch(es)", got)
	}
	s.cfg.TurnEndsProcess = false
	for _, tc := range []struct {
		name       string
		args       string
		wantAfter  int
		wantRepeat int
	}{
		{"after_seconds", `{"operation":"create","after_seconds":300,"note":"x"}`, 300, 0},
		{"repeat_seconds", `{"operation":"create","repeat_seconds":300,"note":"x"}`, 0, 300},
	} {
		served := newTestSession(t)
		ok := callJobWatchTool(t, served, "served-"+tc.name, tc.args)
		if ok.IsError {
			t.Fatalf("served %s timer create: %+v", tc.name, ok)
		}
		state := decodeJobWatchToolState(t, ok)
		if !state.Watching || state.AfterSeconds != tc.wantAfter || state.RepeatSeconds != tc.wantRepeat {
			t.Fatalf("served %s timer state = %+v, want after=%d repeat=%d", tc.name, state, tc.wantAfter, tc.wantRepeat)
		}
	}
}

func TestJobWatchTool_OneShotDelegateTimerRefused(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.cfg.TurnEndsProcess = true
	s.cfg.spawn.parentSessionID = "parent-session"
	s.cfg.spawn.depth = 1
	if !s.reportsToParent() {
		t.Fatal("fixture is not a delegate session")
	}
	res := callJobWatchTool(t, s, "delegate-timer", `{"operation":"create","repeat_seconds":300}`)
	if !res.IsError {
		t.Fatalf("one-shot delegate timer create succeeded: %+v", res)
	}
	if got := s.jobManager.watchCount(); got != 0 {
		t.Fatalf("refused delegate timer installed %d watch(es)", got)
	}
}

func TestJobWatchTool_OneShotDelegateTimerRefusalAllowsBoundSchemaHandoff(t *testing.T) {
	t.Parallel()
	profile := WithCommunicateOutputSchema(NewOpenAIProfile("gpt-5.2"), map[string]any{"type": "string"})
	call := func(id, name, args string) llm.Response {
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: id, Name: name, Arguments: json.RawMessage(args)})
	}
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return call("timer", "job_watch", `{"operation":"create","repeat_seconds":300}`)
		},
		func(llm.Request) llm.Response {
			return call("missing-output", "submit_report", `{"content":"Check back in five minutes.","next":"send_and_end_turn"}`)
		},
		func(llm.Request) llm.Response {
			return call("final", "submit_report", `{"content":"Check back in five minutes.","next":"send_and_end_turn","output":"Check back in five minutes."}`)
		},
	)
	cfg := minimalTestSessionConfig(t)
	cfg.spawn.parentSessionID = "parent-session"
	cfg.TurnEndsProcess = true
	cfg.ResultToolName = "submit_report"
	s := newSession(t, withAdapter(adapter), withProfile(profile), withStateDir(t.TempDir()), withConfig(cfg))
	reply, err := s.ProcessInput(tripwireCtx(t), "start", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	timer := communicateToolResult(t, s, "timer")
	if !timer.IsError {
		t.Fatalf("one-shot delegate timer create succeeded: %+v", timer)
	}
	if got := s.jobManager.watchCount(); got != 0 {
		t.Fatalf("refused timer installed %d watch(es)", got)
	}
	missing := communicateToolResult(t, s, "missing-output")
	if !missing.IsError {
		t.Fatalf("bound-schema handoff without output = %+v, want error", missing)
	}
	final := communicateToolResult(t, s, "final")
	if final.IsError || !s.communicated() {
		t.Fatalf("bound-schema handoff with output = %+v, communicated=%v", final, s.communicated())
	}
	if reply != "Check back in five minutes." {
		t.Fatalf("reply = %q, want the handed-off timing and purpose", reply)
	}
}

func TestJobWatchTool_OneShotAcceptsProgressWatch(t *testing.T) {
	t.Parallel()
	env := newHeldJobEnvironment(t.TempDir())
	s := newSession(t, withEnv(env), withStateDir(t.TempDir()), withConfig(SessionConfig{TurnEndsProcess: true}))
	t.Cleanup(env.releaseJob)
	jobID := startBackgroundShellJob(t, s, idleShellCommand)
	res := callJobWatchTool(t, s, "one-shot-progress", `{"operation":"create","source":"`+jobID+`","progress_interval_ms":180000}`)
	if res.IsError {
		t.Fatalf("one-shot progress source watch failed: %+v", res)
	}
	state := decodeJobWatchToolState(t, res)
	if !state.Watching || state.Source != jobID || state.ProgressIntervalMS != 180000 {
		t.Fatalf("one-shot progress watch state = %+v, want source=%s interval=180000", state, jobID)
	}
}

func decodeJobWatchToolState(t *testing.T, res tooldefs.ExecResult) watch.ToolResult {
	t.Helper()
	if len(res.ToolState) == 0 {
		t.Fatalf("job_watch result has no ToolState: %+v", res)
	}
	var state watch.ToolResult
	if err := json.Unmarshal(res.ToolState, &state); err != nil {
		t.Fatalf("decode job_watch ToolState: %v", err)
	}
	return state
}

func callJobWatchTool(t *testing.T, s *Session, id, args string) tooldefs.ExecResult {
	t.Helper()
	return s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID: id, Name: "job_watch", Arguments: json.RawMessage(args),
	})
}

// TestJobWatchTool_NegativeTimerReportsTheBoundsError pins which error a
// negative time field earns. A present nonzero value is a timer create however
// far out of range it is, so the source defaults to self and the request reaches
// the bounds check; reading only positive values as timers reported the missing
// source instead, pointing the model at a field it did not get wrong.
func TestJobWatchTool_NegativeTimerReportsTheBoundsError(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{"after_seconds", `{"operation":"create","after_seconds":-5}`, "after_seconds must be between 60 and 86400"},
		{"repeat_seconds", `{"operation":"create","repeat_seconds":-1}`, "repeat_seconds must be between 60 and 3600"},
	} {
		res := callJobWatchTool(t, s, "c_"+tc.name, tc.args)
		if !res.IsError || !strings.Contains(res.Output, tc.want) {
			t.Errorf("%s: result = %+v, want the error %q", tc.name, res, tc.want)
		}
	}
}

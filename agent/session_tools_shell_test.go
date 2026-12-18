package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func TestPaginateDirEntries(t *testing.T) {
	t.Parallel()
	entries := []execenv.DirEntry{
		{Name: "a"}, {Name: "b"}, {Name: "c"}, {Name: "d"}, {Name: "e"},
	}

	// First page of 2 of 5: truncated, total reported so the agent knows more exists.
	r := paginateDirEntries("/x", entries, 0, 2)
	if r.Path != "/x" || r.Total != 5 || r.Returned != 2 || len(r.Entries) != 2 || !r.Truncated || r.Offset != 0 {
		t.Fatalf("first page = %+v", r)
	}
	if r.Entries[0].Name != "a" || r.Entries[1].Name != "b" {
		t.Fatalf("first page entries = %+v", r.Entries)
	}

	// Middle page via offset.
	r = paginateDirEntries("/x", entries, 2, 2)
	if r.Returned != 2 || r.Entries[0].Name != "c" || !r.Truncated {
		t.Fatalf("offset page = %+v", r)
	}

	// Last page: exactly reaches the end, not truncated.
	r = paginateDirEntries("/x", entries, 4, 2)
	if r.Returned != 1 || r.Entries[0].Name != "e" || r.Truncated {
		t.Fatalf("last page = %+v", r)
	}

	// Offset past the end: empty page, not truncated.
	r = paginateDirEntries("/x", entries, 10, 2)
	if r.Returned != 0 || r.Truncated {
		t.Fatalf("past-end page = %+v", r)
	}

	// Unset limit (0, as strict-schema providers send) applies the default cap;
	// a small dir is returned whole and untruncated.
	r = paginateDirEntries("/x", entries, 0, 0)
	if r.Returned != 5 || r.Truncated {
		t.Fatalf("default-limit page = %+v", r)
	}
}

func TestFormatDirListing(t *testing.T) {
	t.Parallel()
	entries := []execenv.DirEntry{
		{Name: "alpha", Size: 10},
		{Name: "sub", IsDir: true},
		{Name: "link", IsSymlink: true, Size: 7},
		{Name: "run", IsExec: true, Size: 99},
		{Name: "zeta", Size: 2048},
	}

	// A whole small directory renders like ls -F: one entry per line, with a type
	// sigil — '/' for directories, '@' for symlinks, '*' for executables — files
	// show their size, and there is no JSON scaffolding.
	out := formatDirListing(paginateDirEntries("/d", entries, 0, 0))
	if strings.Contains(out, "{") || strings.Contains(out, `"name"`) || strings.Contains(out, "is_dir") {
		t.Fatalf("listing must be plain text, not JSON:\n%s", out)
	}
	if !strings.Contains(out, "sub/") {
		t.Fatalf("directory entry must end with a slash:\n%s", out)
	}
	if !strings.Contains(out, "link@\t7") {
		t.Fatalf("symlink entry must carry an @ sigil:\n%s", out)
	}
	if !strings.Contains(out, "run*\t99") {
		t.Fatalf("executable entry must carry a * sigil:\n%s", out)
	}
	if !strings.Contains(out, "alpha\t10") || !strings.Contains(out, "zeta\t2048") {
		t.Fatalf("plain file entry must show name and size with no sigil:\n%s", out)
	}
	if !strings.Contains(out, "5 entries") {
		t.Fatalf("a complete listing reports the total count:\n%s", out)
	}

	// A truncated page reports the count and how to fetch the next page.
	many := make([]execenv.DirEntry, 50)
	for i := range many {
		many[i] = execenv.DirEntry{Name: fmt.Sprintf("f%02d", i)}
	}
	out = formatDirListing(paginateDirEntries("/d", many, 0, 10))
	if !strings.Contains(out, "10 of 50 entries") || !strings.Contains(out, "offset=10") {
		t.Fatalf("truncated listing must report count and next offset:\n%s", out)
	}
}

func TestPaginateDirEntriesStaysUnderToolCap(t *testing.T) {
	t.Parallel()
	// list_dir's tool-output cap (registry defaultToolLimit) — the marshalled page
	// must stay under it so the generic char truncator never guts the entries array.
	const toolCap = 20_000

	// A large directory of realistically-named entries whose full listing would
	// blow past the cap many times over.
	var entries []execenv.DirEntry
	for range 5000 {
		entries = append(entries, execenv.DirEntry{Name: "some-package-binary-name-" + strings.Repeat("x", 12), Size: 12345})
	}

	// Even with no caller limit (the strict-zero default), the page is bounded by a
	// record budget: returned < total, truncated true, and at least one entry.
	r := paginateDirEntries("/usr/bin", entries, 0, 0)
	if r.Total != 5000 {
		t.Fatalf("total = %d, want 5000", r.Total)
	}
	if !r.Truncated || r.Returned >= r.Total || r.Returned == 0 {
		t.Fatalf("budget-bounded page = {returned:%d total:%d truncated:%v}, want a bounded non-empty prefix", r.Returned, r.Total, r.Truncated)
	}
	out := formatDirListing(r)
	if len(out) > toolCap {
		t.Fatalf("rendered page is %d chars, exceeds the %d tool cap — would be middle-truncated", len(out), toolCap)
	}

	// Paging from the returned offset advances through the directory.
	next := paginateDirEntries("/usr/bin", entries, r.Returned, 0)
	if next.Offset != r.Returned || next.Returned == 0 || next.Entries[0].Name == "" {
		t.Fatalf("second page = {offset:%d returned:%d}, want continuation", next.Offset, next.Returned)
	}
}

type bufferedShellEnv struct {
	agenttest.FakeEnv
	timeoutMS int
}

type cancellationGrepEnv struct {
	agenttest.FakeEnv
	started chan struct{}
	release chan struct{}
}

func (e *cancellationGrepEnv) Grep(ctx context.Context, _ string, _ string, _ string, _ bool, _ int, _ string, _ ...int) (string, error) {
	e.started <- struct{}{}
	select {
	case <-ctx.Done():
	case <-e.release:
	}
	return "", ctx.Err()
}

func TestGrepFilesExecToolPassesCancellationContext(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	env := &cancellationGrepEnv{
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	env.FakeEnv = agenttest.FakeEnv{WorkDir: t.TempDir()}
	// Register after newTestSession so this release runs before Session.Close's
	// cleanup when a context.Background mutation leaves Grep blocked.
	t.Cleanup(func() { close(env.release) })
	s.env = env

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan tool.ExecResult, 1)
	go func() {
		done <- s.execTool(ctx, llm.ToolCallData{
			ID:        "grep-cancel",
			Name:      "grep",
			Arguments: json.RawMessage(`{"pattern":"needle","path":"."}`),
		}, "")
	}()

	select {
	case <-env.started:
		cancel()
	// TRIPWIRE: this generous bound must fail a Background-context mutation without leaking the blocked tool goroutine.
	case <-time.After(2 * time.Second):
		t.Fatal("grep_files did not reach ExecutionEnvironment.Grep")
	}

	select {
	case result := <-done:
		if !result.IsError || !strings.Contains(result.FullOutput, context.Canceled.Error()) {
			t.Fatalf("grep_files cancellation result = %+v, want context.Canceled error", result)
		}
	// TRIPWIRE: this generous bound must fail a Background-context mutation without hanging the test indefinitely.
	case <-time.After(2 * time.Second):
		t.Fatal("registered grep_files did not stop after context cancellation")
	}
}

func (e *bufferedShellEnv) ExecCommand(_ context.Context, _ string, timeoutMS int, _ string, _ map[string]string) (execenv.ExecResult, error) {
	e.timeoutMS = timeoutMS
	return execenv.ExecResult{
		ExitCode:   -1,
		DurationMS: int64(timeoutMS),
		TimedOut:   true,
	}, nil
}

type detachedShellEnv struct {
	agenttest.FakeEnv
	command    string
	workingDir string
	calls      int
	process    execenv.DetachedProcess
	err        error
}

func (e *detachedShellEnv) DetachCommand(_ context.Context, command, workingDir string, _ map[string]string) (execenv.DetachedProcess, error) {
	e.calls++
	e.command = command
	e.workingDir = workingDir
	return e.process, e.err
}

type streamingShellEnv struct {
	agenttest.FakeEnv
}

func (streamingShellEnv) StreamCommand(context.Context, string, string, map[string]string, io.Writer) (*execenv.StreamHandle, error) {
	return nil, errors.New("unexpected streaming shell dispatch")
}

func TestShellDetachedBypassesJobManager(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	workDir := t.TempDir()
	env := &detachedShellEnv{
		WorkDir: workDir,
		process: execenv.DetachedProcess{PID: 4242},
	}

	res := s.reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"serve","mode":"detached"}`),
	})
	if res.IsError {
		t.Fatalf("detached shell returned error: %s", res.Output)
	}
	var got detachedShellToolResult
	if err := json.Unmarshal(toolResultJSON(res), &got); err != nil {
		t.Fatalf("unmarshal detached shell state: %v (output: %s)", err, res.Output)
	}
	want := detachedShellToolResult{Type: "shell", Mode: "detached", Status: "started", PID: 4242}
	if got != want {
		t.Fatalf("detached shell state = %+v, want %+v", got, want)
	}
	var fields map[string]any
	if err := json.Unmarshal(toolResultJSON(res), &fields); err != nil {
		t.Fatalf("unmarshal detached shell fields: %v", err)
	}
	if len(fields) != 4 {
		t.Fatalf("detached shell fields = %+v, want only type, mode, status, and pid", fields)
	}
	if env.calls != 1 || env.command != "serve" || env.workingDir != workDir {
		t.Fatalf("DetachCommand calls = %d command = %q cwd = %q, want 1, serve, %q", env.calls, env.command, env.workingDir, workDir)
	}
	if jobs := s.jobManager.list(listFilter{}); len(jobs) != 0 {
		t.Fatalf("detached shell created jobs: %+v", jobs)
	}
	events, err := s.jobManager.store.LoadEvents()
	if err != nil {
		t.Fatalf("load job-store events: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("detached shell appended job-store events: %+v", events)
	}
}

func TestShellDetachedRejectsUnsupportedExecutor(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	env := &streamingShellEnv{WorkDir: t.TempDir()}

	res := s.reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"serve","mode":"detached"}`),
	})
	if !res.IsError || !errors.Is(res.Err, execenv.ErrDetachUnsupported) {
		t.Fatalf("detached shell error = %v, want ErrDetachUnsupported", res.Err)
	}
}

func TestShellDetachedRejectsZeroPID(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	env := &detachedShellEnv{WorkDir: t.TempDir()}

	res := s.reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"serve","mode":"detached"}`),
	})
	if !res.IsError || res.Err == nil || res.Err.Error() != "detached command started without a valid pid" {
		t.Fatalf("detached shell error = %v, want invalid pid error", res.Err)
	}
}

func TestShellDetachedRejectsInvalidCwdBeforeDetach(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	env := &detachedShellEnv{WorkDir: t.TempDir(), process: execenv.DetachedProcess{PID: 4242}}

	res := s.reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"serve","mode":"detached","cwd":"does-not-exist"}`),
	})
	if !res.IsError {
		t.Fatalf("detached shell with invalid cwd succeeded: %s", res.Output)
	}
	if env.calls != 0 {
		t.Fatalf("DetachCommand calls = %d, want 0 after cwd rejection", env.calls)
	}
}

// TestShellToolIntentLandsOnJobRecord: the tool call's `intent` argument is
// captured on the shell job record, so job surfaces (the sidebar rail, the
// activity panel) can show why the model said it is running the command. The
// registry strips intent from args before handlers run and threads it onto
// ctx (tool.IntentFromContext) at the strip point, so parseShellToolArgs can
// read it back.
func TestShellToolIntentLandsOnJobRecord(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	// TRIPWIRE: starting a background shell job returns as soon as the job
	// is recorded (see TestShellToolBackgroundReturnsJobID); this normally
	// returns in well under a second, so 30s only fires on a genuine hang.
	ctx := tripwireCtx(t)

	res := s.reg.ExecuteCall(ctx, s.env, llm.ToolCallData{
		ID:   "c-intent",
		Name: "shell",
		Arguments: idleShellJSON(
			`,"mode":"background","intent":"Running the suite to find the failure"`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal shell output: %v (output: %s)", err, res.Output)
	}
	t.Cleanup(func() {
		_, _ = s.jobManager.stop(out.JobID)
		waitForShellDone(t, s.jobManager, out.JobID)
	})

	jobs := s.jobManager.list(listFilter{})
	if len(jobs) != 1 {
		t.Fatalf("jobs = %d, want 1", len(jobs))
	}
	if got := jobs[0].Intent; got != "Running the suite to find the failure" {
		t.Fatalf("job record Intent = %q, want the tool call's intent", got)
	}
}

func TestShellToolBackgroundReturnsJobID(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	// TRIPWIRE: starting a background shell job returns as soon as the job is
	// recorded, without waiting for the "sleep 30" command itself; this
	// normally returns in well under a second, so 30s only fires on a
	// genuine hang.
	ctx := tripwireCtx(t)

	res := s.reg.ExecuteCall(ctx, s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID  string `json:"job_id"`
		Type   string `json:"type"`
		Status string `json:"status"`
		Mode   string `json:"mode"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal shell output: %v (output: %s)", err, res.Output)
	}
	var state map[string]any
	if err := json.Unmarshal(toolResultJSON(res), &state); err != nil {
		t.Fatalf("unmarshal shell state: %v (output: %s)", err, res.Output)
	}
	if _, exists := state["running_in_background"]; exists {
		t.Fatal("legacy running_in_background result property is still exposed")
	}
	if out.JobID == "" ||
		out.Type != string(jobstore.JobShell) ||
		out.Status != string(jobstore.StatusRunning) ||
		out.Mode != "background" {
		t.Fatalf("shell output = %+v, want running background shell job", out)
	}
	t.Cleanup(func() {
		_, _ = s.jobManager.stop(out.JobID)
		waitForShellDone(t, s.jobManager, out.JobID)
	})

	jobs := s.jobManager.list(listFilter{})
	if len(jobs) != 1 || jobs[0].JobID != out.JobID || jobs[0].Status != jobstore.StatusRunning {
		t.Fatalf("jobs = %+v, want one running shell job %q", jobs, out.JobID)
	}
}

func TestShellToolBackgroundModelOutputRetainsJobIDUnderRegistryLimits(t *testing.T) {
	t.Parallel()
	s := newShellToolTestSession(t, SessionConfig{
		ToolOutputLimits: map[string]schema.ToolOutputLimit{
			"shell": {MaxChars: 800, MaxLines: 1, Strategy: schema.TruncHeadTail},
		},
	})

	// TRIPWIRE: background launch normally returns in well under a second;
	// 30s only fires if the registered shell path genuinely hangs.
	ctx := tripwireCtx(t)
	res := s.reg.ExecuteCall(ctx, s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal shell output: %v (output: %s)", err, res.Output)
	}
	if out.JobID == "" {
		t.Fatal("background shell returned no job_id")
	}
	t.Cleanup(func() {
		_, _ = s.jobManager.stop(out.JobID)
		waitForShellDone(t, s.jobManager, out.JobID)
	})
	if !strings.Contains(res.Output, out.JobID) {
		t.Fatalf("shell model output lost job_id %q under constrained registry limits: %q", out.JobID, res.Output)
	}
}

func TestShellBackgroundCompletionRetainsUnterminatedOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unterminated-output fixture uses POSIX printf")
	}
	t.Parallel()
	s := newTestSession(t)
	notifications := make(chan jobNotification, 1)
	s.jobManager.enqueue = func(n jobNotification) { notifications <- n }

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"printf done","mode":"background"}`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var started struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &started); err != nil {
		t.Fatalf("unmarshal shell output: %v (output: %s)", err, res.Output)
	}
	if started.JobID == "" {
		t.Fatal("background shell returned no job_id")
	}

	var notification jobNotification
	select {
	case notification = <-notifications:
	// TRIPWIRE: "printf done" is a near-instant background command; the
	// completion notification normally arrives in well under a second, so
	// 30s only fires on a genuine hang.
	case <-time.After(30 * time.Second):
		t.Fatal("background shell completion notification did not arrive")
	}
	if notification.JobID != started.JobID ||
		notification.Status != string(jobstore.StatusCompleted) ||
		notification.Reason != "exit_zero" {
		t.Fatalf("completion notification = %+v, want completed/exit_zero for %s", notification, started.JobID)
	}
	if notification.ExitCode == nil || *notification.ExitCode != 0 {
		t.Fatalf("completion notification exit code = %v, want 0", notification.ExitCode)
	}
	if notification.OutputBytes != int64(len("done")) {
		t.Fatalf("completion notification output bytes = %d, want %d", notification.OutputBytes, len("done"))
	}
	if notification.TranscriptRef != "job:"+started.JobID {
		t.Fatalf("completion notification transcript ref = %q, want job ref", notification.TranscriptRef)
	}

	waitForShellDone(t, s.jobManager, started.JobID)
	rec := loadShellRecord(t, s.jobManager, started.JobID)
	if rec.Status != jobstore.StatusCompleted || rec.Reason != "exit_zero" {
		t.Fatalf("job record = %+v, want completed/exit_zero", rec)
	}
	if rec.ExitCode == nil || *rec.ExitCode != 0 {
		t.Fatalf("job exit code = %v, want 0", rec.ExitCode)
	}

	readRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "read",
		Name:      "read_transcript",
		Arguments: json.RawMessage(fmt.Sprintf(`{"transcript_ref":"job:%s"}`, started.JobID)),
	})
	if readRes.IsError {
		t.Fatalf("read_transcript returned error: %s", readRes.Output)
	}
	var transcript readMarkdownEnvelope
	if err := json.Unmarshal(toolResultJSON(readRes), &transcript); err != nil {
		t.Fatalf("unmarshal read_transcript: %v (output: %s)", err, readRes.Output)
	}
	if !strings.Contains(transcript.Content, "done") {
		t.Fatalf("transcript content = %q, want unterminated shell output", transcript.Content)
	}
}

func TestParseShellToolArgsClampsSmallMaxRuntime(t *testing.T) {
	t.Parallel()
	args, err := parseShellToolArgs(context.Background(), map[string]any{
		"command":        idleShellCommand,
		"max_runtime_ms": float64(1),
	})
	if err != nil {
		t.Fatalf("parseShellToolArgs: %v", err)
	}
	if args.MaxRuntimeMS != minShellMaxRuntimeMS {
		t.Fatalf("MaxRuntimeMS = %d, want clamp to %d", args.MaxRuntimeMS, minShellMaxRuntimeMS)
	}
}

func TestBufferedShellHonorsMaxRuntime(t *testing.T) {
	t.Parallel()
	env := &bufferedShellEnv{}
	out, err := runBufferedShell(context.Background(), env, nil, shellArgs{
		Command:        "sleep 30",
		BlockTimeoutMS: 5000,
		MaxRuntimeMS:   1000,
	})
	if err != nil {
		t.Fatalf("runBufferedShell: %v", err)
	}
	if env.timeoutMS != 1000 {
		t.Fatalf("ExecCommand timeout = %d, want max_runtime_ms cap 1000", env.timeoutMS)
	}
	if !strings.Contains(out.Output, "max_runtime_ms") {
		t.Fatalf("timeout output = %q, want max_runtime_ms guidance", out.Output)
	}
}

func TestShellToolStreamingPathHonorsSessionTimeouts(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name             string
		turnEndsProcess  bool
		resultToolName   string
		limit            schema.ToolOutputLimit
		args             json.RawMessage
		wantPreviewBytes int64
		outputCapBytes   int64
	}{
		{
			name:  "default",
			limit: schema.ToolOutputLimit{MaxChars: 800, MaxLines: 1, Strategy: schema.TruncHeadTail},
			args:  json.RawMessage(`{"command":"printf start; sleep 2; ls"}`),
		},
		{
			name:            "one_shot_silent_min_char_limit",
			turnEndsProcess: true,
			limit:           schema.ToolOutputLimit{MaxChars: shellToolResultMinJSONChars, Strategy: schema.TruncHeadTail},
			args:            idleShellJSON(""),
		},
		{
			name:             "one_shot_preview_min_char_limit",
			turnEndsProcess:  true,
			resultToolName:   "reply_parent",
			limit:            schema.ToolOutputLimit{MaxChars: shellToolResultMinJSONChars, Strategy: schema.TruncHeadTail},
			args:             json.RawMessage(`{"command":"printf '%0600d\\n' 1; ` + idleShellCommand + `"}`),
			wantPreviewBytes: 600,
		},
		{
			name:             "one_shot_retention_overflow_min_char_limit",
			turnEndsProcess:  true,
			limit:            schema.ToolOutputLimit{MaxChars: shellToolResultMinJSONChars, Strategy: schema.TruncHeadTail},
			args:             json.RawMessage(`{"command":"printf '%0600d\\n' 1; ` + idleShellCommand + `"}`),
			wantPreviewBytes: 600,
			outputCapBytes:   256,
		},
		{
			name:             "persistent_preview_min_char_limit",
			limit:            schema.ToolOutputLimit{MaxChars: shellToolResultMinJSONChars, Strategy: schema.TruncHeadTail},
			args:             json.RawMessage(`{"command":"printf '%0600d\\n' 1; ` + idleShellCommand + `"}`),
			wantPreviewBytes: 600,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newShellToolTestSession(t, SessionConfig{
				DefaultCommandTimeoutMS: 100,
				MaxCommandTimeoutMS:     100,
				TurnEndsProcess:         tc.turnEndsProcess,
				ResultToolName:          tc.resultToolName,
				ToolOutputLimits: map[string]schema.ToolOutputLimit{
					"shell": tc.limit,
				},
			})
			clk := agenttest.NewFakeClock()
			s.jobManager.clock = clk
			if tc.outputCapBytes > 0 {
				capBytes := tc.outputCapBytes
				s.jobManager.createOutput = func(path string, _ int64) (*jobstore.OutputStore, error) {
					return jobstore.CreateOutputNoSync(path, capBytes)
				}
			}

			resCh := make(chan tool.ExecResult, 1)
			go func() {
				resCh <- s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
					ID:        "c1",
					Name:      "shell",
					Arguments: tc.args,
				})
			}()
			clk.BlockUntil(1)
			if tc.wantPreviewBytes > 0 {
				testwait.Until(t, "shell preview output before promotion", func() bool {
					s.jobManager.mu.Lock()
					defer s.jobManager.mu.Unlock()
					for _, run := range s.jobManager.running {
						if run.output.Len() >= tc.wantPreviewBytes {
							if tc.outputCapBytes > 0 && run.output.RetainedStart() <= 0 {
								continue
							}
							return true
						}
					}
					return false
				})
			}
			clk.Advance(time.Second)

			var res tool.ExecResult

			select {
			case res = <-resCh:
			// TRIPWIRE: the fake clock is advanced deterministically right
			// before this select, so the foreground-timeout promotion
			// normally returns in well under a second; 30s only fires on a
			// genuine hang.
			case <-time.After(30 * time.Second):
				t.Fatal("shell tool did not return after foreground timeout")
			}
			if res.IsError {
				t.Fatalf("shell returned error: %s", res.Output)
			}
			var out struct {
				JobID         string `json:"job_id"`
				Status        string `json:"status"`
				Reason        string `json:"reason"`
				Mode          string `json:"mode"`
				WaitElapsedMS int64  `json:"wait_elapsed_ms"`
			}
			if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
				t.Fatalf("unmarshal shell output: %v (output: %s)", err, res.Output)
			}
			if out.JobID == "" ||
				out.Status != string(jobstore.StatusRunning) ||
				out.Reason != "foreground_timeout" ||
				out.Mode != "background" {
				t.Fatalf("shell output = %+v, want foreground timeout promoted to background", out)
			}
			t.Cleanup(func() {
				_, _ = s.jobManager.stop(out.JobID)
				waitForShellDone(t, s.jobManager, out.JobID)
			})
			if tc.wantPreviewBytes > 0 && res.Truncated {
				t.Fatalf("promoted shell result tripped registry truncation instead of reserving space for reminder and footer: %q", res.Output)
			}
			if tc.outputCapBytes > 0 {
				if gotRunes := len([]rune(res.Output)); gotRunes > shellToolResultMinJSONChars {
					t.Fatalf("promoted retention-overflow result = %d runes, want <= %d: %q", gotRunes, shellToolResultMinJSONChars, res.Output)
				}
				if !strings.Contains(res.Output, "bytes dropped (retention cap)") {
					t.Fatalf("promoted retention-overflow result missing retention warning: %q", res.Output)
				}
			}
			if !strings.Contains(res.Output, out.JobID) {
				t.Fatalf("promoted shell model output lost job_id %q under constrained registry limits: %q", out.JobID, res.Output)
			}
			// #501: the promoted footer must state how long the foreground wait
			// actually blocked. The wait bound clamps to 1000ms and the fake
			// clock advanced exactly one second past it, so the model must see
			// the real one-second wait rather than the command's intended sleep.
			if out.WaitElapsedMS != 1000 {
				t.Fatalf("promoted shell output wait_elapsed_ms = %d, want 1000", out.WaitElapsedMS)
			}
			if !strings.Contains(res.Output, "after 1s") {
				t.Fatalf("promoted shell model output does not state the elapsed wait: %q", res.Output)
			}
			wantResultTool := tc.resultToolName
			if wantResultTool == "" {
				wantResultTool = tool.DefaultResultToolName
			}
			wantQuietCall := wantResultTool + `(next="log_quietly_and_end_turn"`
			if !strings.Contains(res.Output, wantQuietCall) {
				t.Fatalf("promoted shell model output lost quiet-yield call %q under constrained registry limits: %q", wantQuietCall, res.Output)
			}
			if tc.resultToolName != "" && strings.Contains(res.Output, tool.DefaultResultToolName+`(next="log_quietly_and_end_turn"`) {
				t.Fatalf("promoted shell model output still suggested %s when ResultToolName=%q: %q", tool.DefaultResultToolName, tc.resultToolName, res.Output)
			}
			if tc.turnEndsProcess {
				wantWatchCall := fmt.Sprintf(`job_watch(operation="create", source=%q, progress_interval_ms=180000)`, out.JobID)
				if !strings.Contains(res.Output, wantWatchCall) {
					t.Fatalf("promoted one-shot shell model output lost watch call %q under constrained registry limits: %q", wantWatchCall, res.Output)
				}
			}
		})
	}
}

func TestSessionCloseMarksBackgroundShellCancelledBeforeEnvCleanup(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	s := newShellToolTestSession(t, SessionConfig{StateDir: stateDir})
	sessionID := s.ID()

	// Close marks the running shell cancelled, signals it, then joins its real
	// durable completion before the environment cleanup can reap the process.
	// Wait on that real completion with production's graceful-shutdown window
	// rather than the shared 200ms test window: under full-suite load a killed
	// shell's finalization can outlast the short window, and closeRuntimeState
	// then abandons the job — leaving the record "running" instead of the
	// cancellation this test exists to pin. The join returns as soon as the
	// shell finalizes, so the wider window costs nothing on a normal run.
	// TRIPWIRE: production's defaultCloseGrace (agent/jobs.go, 5s) only fires
	// on a genuine finalization hang.
	s.jobManager.closeGrace = 5 * time.Second

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal shell output: %v (output: %s)", err, res.Output)
	}
	if out.JobID == "" {
		t.Fatal("background shell returned no job_id")
	}

	s.Close()

	st, err := jobstore.OpenNoSync(filepath.Join(jobsDir(stateDir, sessionID), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("reopen job store: %v", err)
	}
	defer st.Close()
	recs, err := st.Load()
	if err != nil {
		t.Fatalf("load jobs: %v", err)
	}
	rec := recs[out.JobID]
	if rec == nil {
		t.Fatalf("job %s not found after close", out.JobID)
	}
	if rec.Status != jobstore.StatusCancelled || rec.Reason != "stopped_by_parent" {
		t.Fatalf("record = %+v, want cancelled/stopped_by_parent", rec)
	}
}

func TestParentCloseMarksSubagentBackgroundShellCancelledBeforeSharedEnvCleanup(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	workDir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(workDir)
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	parent, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatalf("NewSession parent: %v", err)
	}
	t.Cleanup(func() { parent.Close() })

	child, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatalf("NewSession child: %v", err)
	}
	childID := child.ID()
	parent.subagents.track(&subagent{id: childID, sess: child})

	res := child.reg.ExecuteCall(context.Background(), child.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if res.IsError {
		t.Fatalf("child shell returned error: %s", res.Output)
	}
	var out struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal child shell output: %v (output: %s)", err, res.Output)
	}
	if out.JobID == "" {
		t.Fatal("child background shell returned no job_id")
	}

	parent.Close()

	st, err := jobstore.OpenNoSync(filepath.Join(jobsDir(stateDir, childID), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("reopen child job store: %v", err)
	}
	defer st.Close()
	recs, err := st.Load()
	if err != nil {
		t.Fatalf("load child jobs: %v", err)
	}
	rec := recs[out.JobID]
	if rec == nil {
		t.Fatalf("child job %s not found after parent close", out.JobID)
	}
	if rec.Status != jobstore.StatusCancelled || rec.Reason != "stopped_by_parent" {
		t.Fatalf("child record = %+v, want cancelled/stopped_by_parent", rec)
	}
}

func TestParentCloseRejectsSubagentShellStartedDuringClose(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	workDir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(workDir)
	modelEntered := make(chan struct{})
	releaseModel := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseModel) })
	}
	defer release()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		close(modelEntered)
		<-releaseModel
		return llm.Response{
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{
					Kind: llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{
						ID:        "late-shell",
						Name:      "shell",
						Arguments: idleShellJSON(`,"mode":"background"`),
						Type:      "function",
					},
				}},
			},
		}
	})
	c := llm.NewClient()
	c.Register(adapter)

	parent, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatalf("NewSession parent: %v", err)
	}
	t.Cleanup(func() { parent.Close() })

	child, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatalf("NewSession child: %v", err)
	}
	childID := child.ID()
	parent.subagents.track(&subagent{id: childID, sess: child})

	childDone := make(chan struct{})
	go func() {
		_, _ = child.ProcessInput(context.Background(), "start late shell", nil)
		close(childDone)
	}()
	select {
	case <-modelEntered:
	// TRIPWIRE: the child's fakeAdapter step closes modelEntered as soon as
	// it is invoked, with no real I/O; this normally fires in well under a
	// second, so 30s only fires on a genuine hang.
	case <-time.After(30 * time.Second):
		t.Fatal("child model call did not start")
	}

	// Drain the child's event stream so we are notified when child.close()
	// has run to completion. The events channel is closed as the very last
	// act of close(), after closeRuntimeState() has set jm.closing=true.
	// Waiting for this eliminates the busy-poll race where the session
	// closing flag was visible but the job manager had not yet rejected
	// new work.
	childClosed := make(chan struct{})
	go func() {
		for range child.Events() {
		}
		close(childClosed)
	}()

	parentCloseDone := make(chan struct{})
	go func() {
		parent.Close()
		close(parentCloseDone)
	}()
	select {
	case <-childClosed:
	// TRIPWIRE: the child's events channel is closed as the last act of
	// close(), an in-process operation with no real I/O; this normally
	// completes in well under a second, so 30s only fires on a genuine hang.
	case <-time.After(30 * time.Second):
		t.Fatal("child session did not close within timeout")
	}
	release()

	select {
	case <-parentCloseDone:
	// TRIPWIRE: parent.Close() here is an in-process operation over scripted
	// state with no real I/O; 30s only fires on a genuine hang.
	case <-time.After(30 * time.Second):
		t.Fatal("parent close did not finish")
	}
	select {
	case <-childDone:
	// TRIPWIRE: the child's ProcessInput call resumes once releaseModel is
	// closed above and is otherwise scripted in-process work; 30s only fires
	// on a genuine hang.
	case <-time.After(30 * time.Second):
		t.Fatal("child turn did not finish")
	}

	st, err := jobstore.OpenNoSync(filepath.Join(jobsDir(stateDir, childID), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("reopen child job store: %v", err)
	}
	defer st.Close()
	recs, err := st.Load()
	if err != nil {
		t.Fatalf("load child jobs: %v", err)
	}
	if len(recs) != 0 {
		t.Fatalf("late child shell created durable jobs during close: %+v", recs)
	}
}

// TestShellNegativeMaxWaitMSIsRejected pins spec §2: negative max_wait_ms is
// invalid_request on shell. The old background+block_timeout_ms combo rejection
// is gone (spec §3).
// TestShellRejectsMaxWaitMS pins that shell no longer accepts max_wait_ms: the
// param is gone from the schema, so additionalProperties:false rejects it at the
// registry (the wait knob on shell is `background`).
func TestShellRejectsMaxWaitMS(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"echo hi","max_wait_ms":1000}`),
	})
	if !res.IsError {
		t.Fatalf("shell with max_wait_ms should be rejected, got success: %s", res.Output)
	}
}

// --- kata 84xs: optional, validated `cwd` on the shell tool ---

// TestShellToolCwdOmittedDefaultsToWorkingDirectory is the regression case:
// with no cwd argument, the command must run in env.WorkingDirectory(),
// exactly as before this kata.
func TestShellToolCwdOmittedDefaultsToWorkingDirectory(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("pwd is POSIX-only")
	}
	s := newTestSession(t)
	root := s.env.WorkingDirectory()
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		resolvedRoot = root
	}

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"pwd"}`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	if !strings.Contains(res.Output, resolvedRoot) {
		t.Fatalf("shell output = %q, want it to contain the session working directory %q", res.Output, resolvedRoot)
	}
}

// TestShellToolCwdRelativeResolvesUnderSandboxRoot: a relative cwd is joined
// against env.WorkingDirectory() and the command runs there.
func TestShellToolCwdRelativeResolvesUnderSandboxRoot(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("pwd is POSIX-only")
	}
	s := newSession(t, withDir(t.TempDir()))
	root := s.env.WorkingDirectory()
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	resolvedSub, err := filepath.EvalSymlinks(sub)
	if err != nil {
		resolvedSub = sub
	}

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"pwd","cwd":"sub"}`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	if !strings.Contains(res.Output, resolvedSub) {
		t.Fatalf("shell output = %q, want it to contain resolved cwd %q", res.Output, resolvedSub)
	}
}

// TestShellToolCwdAbsoluteInsideSandboxRootAccepted: an absolute cwd inside
// the sandbox root is accepted as-is.
func TestShellToolCwdAbsoluteInsideSandboxRootAccepted(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("pwd is POSIX-only")
	}
	s := newSession(t, withDir(t.TempDir()))
	root := s.env.WorkingDirectory()
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	resolvedSub, err := filepath.EvalSymlinks(sub)
	if err != nil {
		resolvedSub = sub
	}

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(fmt.Sprintf(`{"command":"pwd","cwd":%q}`, sub)),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	if !strings.Contains(res.Output, resolvedSub) {
		t.Fatalf("shell output = %q, want it to contain resolved cwd %q", res.Output, resolvedSub)
	}
}

// TestShellToolCwdEscapingSandboxRootRejected: a cwd that resolves outside the
// sandbox root is rejected before the process is spawned, and the error names
// the RESOLVED path (not the raw ".." input).
func TestShellToolCwdEscapingSandboxRootRejected(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	root := s.env.WorkingDirectory()
	s.env.(*execenv.LocalExecutionEnvironment).Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted}
	// The "resolved" path per this kata is the joined+cleaned path (not a
	// symlink-canonicalized one) — resolveShellWorkingDir joins raw against
	// env.WorkingDirectory() and filepath.Clean's the result before validating.
	wantPath := filepath.Dir(root)

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"pwd","cwd":".."}`),
	})
	if !res.IsError {
		t.Fatalf("shell with escaping cwd should be rejected, got success: %s", res.Output)
	}
	if !strings.Contains(res.Output, wantPath) {
		t.Fatalf("escaping-cwd error = %q, want it to contain the resolved path %q", res.Output, wantPath)
	}
}

// TestShellToolCwdNonexistentRejected: a cwd naming a nonexistent directory is
// rejected before the process is spawned, and the error names the RESOLVED
// (joined+cleaned) path.
func TestShellToolCwdNonexistentRejected(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	root := s.env.WorkingDirectory()
	wantPath := filepath.Join(root, "does-not-exist")

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"pwd","cwd":"does-not-exist"}`),
	})
	if !res.IsError {
		t.Fatalf("shell with nonexistent cwd should be rejected, got success: %s", res.Output)
	}
	if !strings.Contains(res.Output, wantPath) {
		t.Fatalf("nonexistent-cwd error = %q, want it to contain the resolved path %q", res.Output, wantPath)
	}
}

func TestParseShellToolArgsMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		args    map[string]any
		want    shellMode
		wantErr string
	}{
		{name: "omitted", args: map[string]any{"command": "true"}, want: shellModeForeground},
		{name: "foreground", args: map[string]any{"command": "true", "mode": "foreground"}, want: shellModeForeground},
		{name: "background", args: map[string]any{"command": "true", "mode": "background"}, want: shellModeBackground},
		{name: "detached", args: map[string]any{"command": "true", "mode": "detached"}, want: shellModeDetached},
		{name: "unknown", args: map[string]any{"command": "true", "mode": "daemon"}, wantErr: `mode must be one of "foreground", "background", or "detached"`},
		{name: "boolean", args: map[string]any{"command": "true", "mode": true}, wantErr: `mode must be one of "foreground", "background", or "detached"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseShellToolArgs(context.Background(), tt.args)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got.Mode != tt.want {
				t.Fatalf("parse = (%q, %v), want (%q, nil)", got.Mode, err, tt.want)
			}
		})
	}
}

func TestParseShellToolArgsRejectsNegativeMaxRuntime(t *testing.T) {
	t.Parallel()
	if _, err := parseShellToolArgs(context.Background(), map[string]any{
		"command":        "echo hi",
		"max_runtime_ms": -1,
	}); err == nil {
		t.Fatal("parseShellToolArgs with max_runtime_ms=-1: want error, got nil")
	}
}

// TestCompleteOrHandleEphemeral pins spec §6.4(a): a fast quiet command
// finishes within its max_wait_ms bound and returns complete output inline
// with no job_id and no durable record.
func TestCompleteOrHandleEphemeral(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"printf 'hello\n'"}`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID  string `json:"job_id"`
		Status string `json:"status"`
		Output string `json:"output"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
	}
	if out.JobID != "" {
		t.Fatalf("fast quiet command returned job_id=%q, want ephemeral (no job_id)", out.JobID)
	}
	if out.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want completed", out.Status)
	}
	if !strings.Contains(out.Output, "hello") {
		t.Fatalf("output = %q, want inline hello", out.Output)
	}
}

// TestCompleteOrHandleKeptLargeOutput pins spec §6.4(b): a fast command
// whose output exceeds the ride-whole budget (shellRideWholeBytes = 8KB)
// returns a kept result with job_id + truncated:true, and read_transcript
// returns the retained bytes.
func TestCompleteOrHandleKeptLargeOutput(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	// A finite producer produces >64KB without treating the consumer's early
	// completion as an upstream SIGPIPE failure under pipefail.
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"head -c 70000 </dev/zero | tr '\\0' 'x'"}`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID        string `json:"job_id"`
		Mode         string `json:"mode"`
		Status       string `json:"status"`
		ExitCode     *int   `json:"exit_code"`
		Output       string `json:"output"`
		Truncated    bool   `json:"truncated"`
		OutputStatus string `json:"output_status"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
	}
	if out.JobID == "" {
		t.Fatalf("large-output command returned no job_id; want kept durable record")
	}
	if out.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want completed", out.Status)
	}
	if out.Mode != string(shellModeForeground) {
		t.Fatalf("mode = %q, want foreground for a command that completed during the foreground wait", out.Mode)
	}
	if out.ExitCode == nil || *out.ExitCode != 0 {
		t.Fatalf("exit_code = %v, want 0", out.ExitCode)
	}
	if out.Output == "" || !out.Truncated || out.OutputStatus != "windowed" {
		t.Fatalf("output window = {bytes:%d truncated:%v status:%q}, want a non-empty windowed digest", len(out.Output), out.Truncated, out.OutputStatus)
	}

}

// TestShellRideWholeThresholdIs6KiB pins the context-managed default: completed
// output above shellRideWholeBytes (6 KiB) becomes a navigable handle (job_id)
// rather than being auto-injected inline, while output under 6 KiB rides whole.
func TestShellRideWholeThresholdIs6KiB(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	short := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c0",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"head -c 5000 </dev/zero | tr '\\0' 'x'"}`),
	})
	if short.IsError {
		t.Fatalf("5 KiB shell returned error: %s", short.Output)
	}
	var shortOut struct {
		JobID  string `json:"job_id"`
		Status string `json:"status"`
		Output string `json:"output"`
	}
	if err := json.Unmarshal(toolResultJSON(short), &shortOut); err != nil {
		t.Fatalf("unmarshal 5 KiB: %v (output: %s)", err, short.Output)
	}
	if shortOut.JobID != "" || len(shortOut.Output) != 5000 {
		t.Fatalf("5 KiB output = {job_id:%q bytes:%d}, want ephemeral inline 5000 bytes", shortOut.JobID, len(shortOut.Output))
	}

	// Emit 2,500 three-byte UTF-8 runes (7,500 bytes, <6,000 rendered chars,
	// <120 lines) so only the 6 KiB byte cutoff triggers and an 8 KiB cutoff
	// would fail this test.
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"s='€€€€€€€€€€'; s=\"$s$s$s$s$s\"; s=\"$s$s$s$s$s\"; s=\"$s$s$s$s$s$s$s$s$s$s\"; printf '%s' \"$s\""}`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID      string `json:"job_id"`
		Status     string `json:"status"`
		TotalBytes int64  `json:"total_bytes"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
	}
	if out.JobID == "" {
		t.Fatalf("7,500-byte multibyte output (2,500 runes) returned no job_id; want a navigable handle above the 6 KiB ride-whole threshold")
	}
	if out.TotalBytes != 7500 {
		t.Fatalf("total_bytes = %d, want 7500", out.TotalBytes)
	}
	if out.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want completed", out.Status)
	}
}

// TestShellResultReportsOutputBytes pins the legibility metadata: a handle
// result reports total_bytes (lifetime output) so the agent knows how much
// exists beyond the peek, and dropped_bytes=0 when nothing was evicted.
func TestShellResultReportsOutputBytes(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"head -c 9000 </dev/zero | tr '\\0' 'x'"}`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID        string `json:"job_id"`
		TotalBytes   int64  `json:"total_bytes"`
		DroppedBytes int64  `json:"dropped_bytes"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
	}
	if out.JobID == "" {
		t.Fatalf("9 KiB output returned no job_id; want a handle")
	}
	if out.TotalBytes < 9000 {
		t.Fatalf("total_bytes = %d, want >= 9000 (lifetime output)", out.TotalBytes)
	}
	if out.DroppedBytes != 0 {
		t.Fatalf("dropped_bytes = %d, want 0 (nothing evicted under the 8 MiB cap)", out.DroppedBytes)
	}
}

// TestShellOutputStatus pins the self-describing window status: a small command
// that rides whole is "complete"; a handle whose full log is retained but only
// peeked is "windowed".
func TestShellOutputStatus(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	r1 := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"printf 'hi\n'"}`),
	})
	var o1 struct {
		JobID        string `json:"job_id"`
		OutputStatus string `json:"output_status"`
	}
	if err := json.Unmarshal(toolResultJSON(r1), &o1); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, r1.Output)
	}
	if o1.JobID != "" {
		t.Fatalf("small command got job_id=%q, want ephemeral", o1.JobID)
	}
	if o1.OutputStatus != "all_retained" {
		t.Fatalf("output_status = %q, want all_retained", o1.OutputStatus)
	}

	r2 := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c2",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"head -c 9000 </dev/zero | tr '\\0' 'x'"}`),
	})
	var o2 struct {
		JobID        string `json:"job_id"`
		OutputStatus string `json:"output_status"`
	}
	if err := json.Unmarshal(toolResultJSON(r2), &o2); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, r2.Output)
	}
	if o2.JobID == "" {
		t.Fatalf("9 KiB output got no job_id, want a handle")
	}
	if o2.OutputStatus != "windowed" {
		t.Fatalf("output_status = %q, want windowed", o2.OutputStatus)
	}
}

// TestShellHandlePeekTailIsSmall pins the small-default-window rule: when
// completed output becomes a handle, the inline result carries only a small
// peek tail (shellDefaultTailBytes = 1 KiB), not the whole output — the full
// bytes stay retrievable via read_transcript.
func TestShellHandlePeekTailIsSmall(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"head -c 9000 </dev/zero | tr '\\0' 'x'"}`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID  string `json:"job_id"`
		Output string `json:"output"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
	}
	if out.JobID == "" {
		t.Fatalf("9 KiB output returned no job_id; want a handle")
	}
	if len(out.Output) > 1200 {
		t.Fatalf("inline peek tail = %d bytes, want a small peek (<= ~1 KiB), not the whole output", len(out.Output))
	}

}

// TestCompleteOrHandleKeptToolResultOverflow pins spec §6.4(c): a command
// whose output fits in the ride-whole budget but exceeds the tool-result char
// or line bound still gets a durable job_id, while output within all limits
// stays inline.
func TestCompleteOrHandleKeptToolResultOverflow(t *testing.T) {
	t.Parallel()

	t.Run("char_bound", func(t *testing.T) {
		t.Parallel()
		// Use MaxChars:1 so even a tiny output overflows the tool-result bound.
		s := newShellToolTestSession(t, SessionConfig{
			ToolOutputLimits: map[string]schema.ToolOutputLimit{
				"shell": {MaxChars: 1, Strategy: schema.TruncHeadTail},
			},
		})

		// 4KB < shellRideWholeBytes (6KB), so layer 1 budget is fine, but
		// MaxChars:1 ensures the tool-result char bound is exceeded (layer 2).
		res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
			ID:        "c1",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"head -c 4000 </dev/zero | tr '\\0' 'x'"}`),
		})
		if res.IsError {
			t.Fatalf("shell returned error: %s", res.Output)
		}
		var out struct {
			JobID     string `json:"job_id"`
			Status    string `json:"status"`
			Truncated bool   `json:"truncated"`
		}
		if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
			t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
		}
		if out.JobID == "" {
			t.Fatalf("tool-result overflow command returned no job_id; want kept durable record (spec §6.4c)")
		}
		if out.Status != string(jobstore.StatusCompleted) {
			t.Fatalf("status = %q, want completed", out.Status)
		}
	})

	t.Run("line_bound_default_session", func(t *testing.T) {
		t.Parallel()
		s := newTestSession(t)

		var want strings.Builder
		for i := 1; i <= 150; i++ {
			fmt.Fprintf(&want, "line-%03d\n", i)
		}
		path := filepath.Join(t.TempDir(), "lines150.txt")
		if err := os.WriteFile(path, []byte(want.String()), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		args, err := json.Marshal(map[string]string{"command": "cat -- " + shellSingleQuote(path)})
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}

		res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
			ID:        "c-lines-150",
			Name:      "shell",
			Arguments: args,
		})
		if res.IsError {
			t.Fatalf("shell returned error: %s", res.Output)
		}
		var out shellToolResult
		if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
			t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
		}
		if out.JobID == "" {
			t.Fatalf("150-line output (<5KB) returned no job_id (registry truncated=%v); want durable job digest:\n%s", res.Truncated, res.Output)
		}
		if res.Truncated {
			t.Fatalf("registry re-truncated line-overflow shell digest:\n%s", res.Output)
		}
		if gotLines := strings.Count(res.Output, "\n") + 1; gotLines > 120 {
			t.Fatalf("rendered digest has %d lines, want at most 120", gotLines)
		}
		if !strings.Contains(res.Output, "job:"+out.JobID) {
			t.Fatalf("rendered digest missing durable job ref job:%s:\n%s", out.JobID, res.Output)
		}

		readRes := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
			ID:        "read-lines-150",
			Name:      "read_transcript",
			Arguments: json.RawMessage(fmt.Sprintf(`{"transcript_ref":"job:%s","offset_bytes":0}`, out.JobID)),
		})
		if readRes.IsError {
			t.Fatalf("read_transcript returned error: %s", readRes.Output)
		}
		var transcript struct {
			Page struct {
				Data string `json:"data"`
			} `json:"page"`
		}
		if err := json.Unmarshal(toolResultJSON(readRes), &transcript); err != nil {
			t.Fatalf("unmarshal read_transcript: %v (output: %s)", err, readRes.Output)
		}
		if transcript.Page.Data != want.String() {
			t.Fatalf("read_transcript page data mismatch: got %d bytes, want %d bytes", len(transcript.Page.Data), want.Len())
		}
	})

	t.Run("within_all_limits_stays_inline", func(t *testing.T) {
		t.Parallel()
		s := newTestSession(t)

		var want strings.Builder
		for i := 1; i <= 119; i++ {
			fmt.Fprintf(&want, "line-%03d\n", i)
		}
		path := filepath.Join(t.TempDir(), "lines119.txt")
		if err := os.WriteFile(path, []byte(want.String()), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		args, err := json.Marshal(map[string]string{"command": "cat -- " + shellSingleQuote(path)})
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}

		res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
			ID:        "c-lines-119",
			Name:      "shell",
			Arguments: args,
		})
		if res.IsError {
			t.Fatalf("shell returned error: %s", res.Output)
		}
		var out shellToolResult
		if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
			t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
		}
		if out.JobID != "" {
			t.Fatalf("119-line output (120 rendered lines with footer) returned job_id=%q, want ephemeral inline", out.JobID)
		}
		if res.Truncated {
			t.Fatalf("119-line output unexpectedly truncated by registry:\n%s", res.Output)
		}
		if !strings.Contains(res.Output, "line-060") {
			t.Fatalf("inline output missing middle line:\n%s", res.Output)
		}
	})
}

func TestShellStructuredValue_UnwindowedAndCapped(t *testing.T) {
	t.Parallel()

	t.Run("12 KiB foreground shell preserves compact Output digest while StructuredValue carries full output", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		env := execenv.NewLocalExecutionEnvironment(dir)
		s := newSession(t, withEnv(env))

		// Emit 192 lines of 64 bytes each = 12288 bytes (12 KiB), well above the 6 KiB inline digest threshold.
		res := s.reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
			ID:        "shell_12k",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"awk 'BEGIN{for(i=0;i<192;i++) printf \"%063d\\n\", i}'"}`),
		})
		if res.IsError {
			t.Fatalf("shell returned error: %s", res.Output)
		}
		if !strings.Contains(res.Output, "job:") || len(res.Output) >= 12288 {
			t.Fatalf("direct shell Output should remain compact windowed digest with job: ref; len=%d output=%q", len(res.Output), res.Output)
		}

		sv, ok := res.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("shell StructuredValue = %T (%#v), want map[string]any", res.StructuredValue, res.StructuredValue)
		}
		outputVal, _ := sv["output"].(string)
		if len(outputVal) != 12288 {
			t.Fatalf("StructuredValue[output] len = %d, want 12288", len(outputVal))
		}
		if _, hasStdout := sv["stdout"]; hasStdout {
			t.Fatalf("streaming StructuredValue should not fabricate stdout: %#v", sv)
		}
		if _, hasStderr := sv["stderr"]; hasStderr {
			t.Fatalf("streaming StructuredValue should not fabricate stderr: %#v", sv)
		}
		if _, hasText := sv["text"]; hasText {
			t.Fatalf("streaming StructuredValue should not duplicate output into text: %#v", sv)
		}
		if !strings.HasPrefix(outputVal, strings.Repeat("0", 63)+"\n") || !strings.HasSuffix(outputVal, strings.Repeat("0", 60)+"191\n") {
			t.Fatalf("StructuredValue[output] missing expected head/tail content")
		}
		if sv["truncated"] != false {
			t.Fatalf("StructuredValue[truncated] = %#v, want false", sv["truncated"])
		}
		if sv["exit_code"] != 0 {
			t.Fatalf("StructuredValue[exit_code] = %#v, want 0", sv["exit_code"])
		}
		if sv["status"] != string(jobstore.StatusCompleted) || sv["mode"] != string(shellModeForeground) || sv["timed_out"] != false {
			t.Fatalf("StructuredValue metadata = status:%#v mode:%#v timed_out:%#v", sv["status"], sv["mode"], sv["timed_out"])
		}
		if jobID, _ := sv["job_id"].(string); jobID == "" {
			t.Fatalf("StructuredValue[job_id] = %#v, want non-empty job_id", sv["job_id"])
		}
		if total, _ := sv["total_bytes"].(int64); total != 12288 {
			t.Fatalf("StructuredValue[total_bytes] = %#v, want int64(12288)", sv["total_bytes"])
		}
	})

	t.Run("over 256 KiB output caps StructuredValue UTF-8 safely with truncated=true and job_id", func(t *testing.T) {
		t.Parallel()
		exitZero := 0
		// Build > 256 KiB output containing multi-byte UTF-8 runes ('é' = 2 bytes, '🚀' = 4 bytes).
		bigOut := "HEAD_MARKER\n" + strings.Repeat("é🚀abcd", 40_000) + "\nTAIL_MARKER\n"
		st, err := marshalCompleteOrHandleResult(shellResult{
			Type:       string(jobstore.JobShell),
			Status:     string(jobstore.StatusCompleted),
			ExitCode:   &exitZero,
			Output:     bigOut,
			TotalBytes: int64(len(bigOut)),
			settle:     func(keep bool) string { return "job_big_256k" },
		}, shellToolResultDefaultMaxChars, 0, false)
		if err != nil {
			t.Fatalf("marshalCompleteOrHandleResult: %v", err)
		}
		sv, ok := st.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("StateResult.StructuredValue = %T, want map[string]any", st.StructuredValue)
		}
		outputVal, _ := sv["output"].(string)
		if len(outputVal) > 256<<10 {
			t.Fatalf("StructuredValue[output] len = %d, want <= %d", len(outputVal), 256<<10)
		}
		if !utf8.ValidString(outputVal) {
			t.Fatal("StructuredValue[output] split a UTF-8 rune")
		}
		if !strings.HasPrefix(outputVal, "HEAD_MARKER\n") || !strings.HasSuffix(outputVal, "\nTAIL_MARKER\n") {
			t.Fatal("StructuredValue[output] did not preserve head and tail markers")
		}
		if _, hasStdout := sv["stdout"]; hasStdout {
			t.Fatalf("streaming StructuredValue should not fabricate stdout: %#v", sv)
		}
		if sv["truncated"] != true || sv["job_id"] != "job_big_256k" || sv["exit_code"] != 0 {
			t.Fatalf("StructuredValue = truncated:%#v job_id:%#v exit_code:%#v", sv["truncated"], sv["job_id"], sv["exit_code"])
		}
	})

	t.Run("streaming exposes combined output without fake stdout/stderr while buffered separates stdout and stderr", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		streamEnv := execenv.NewLocalExecutionEnvironment(dir)
		sStream := newSession(t, withEnv(streamEnv))

		const cmd = `printf '{"ok":true}\n'; printf 'WARN: noisy\n' >&2`
		argsJSON, _ := json.Marshal(map[string]any{"command": cmd})

		// 1. Streaming path merges stdout+stderr on one pipe: must expose combined
		// "output" without labeling it "stdout" or fabricating an empty "stderr".
		streamRes := sStream.reg.ExecuteCall(context.Background(), streamEnv, llm.ToolCallData{
			ID:        "shell_stream_combined",
			Name:      "shell",
			Arguments: argsJSON,
		})
		if streamRes.IsError {
			t.Fatalf("streaming shell returned error: %s", streamRes.Output)
		}
		streamSV, ok := streamRes.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("streaming StructuredValue = %T, want map[string]any", streamRes.StructuredValue)
		}
		combined, hasOutput := streamSV["output"].(string)
		if !hasOutput || !strings.Contains(combined, `{"ok":true}`) || !strings.Contains(combined, "WARN: noisy") {
			t.Fatalf("streaming StructuredValue[output] = %#v (has=%v), want combined stdout+stderr", streamSV["output"], hasOutput)
		}
		if _, hasStdout := streamSV["stdout"]; hasStdout {
			t.Fatalf("streaming StructuredValue fabricated stdout on combined pipe: %#v", streamSV)
		}
		if _, hasStderr := streamSV["stderr"]; hasStderr {
			t.Fatalf("streaming StructuredValue fabricated stderr on combined pipe: %#v", streamSV)
		}

		// 2. Buffered-only ExecutionEnvironment captures stdout and stderr separately.
		bufEnv := bufferedOnlyEnv{ExecutionEnvironment: streamEnv}
		sBuf := newSession(t, withEnv(bufEnv))
		bufRes := sBuf.reg.ExecuteCall(context.Background(), bufEnv, llm.ToolCallData{
			ID:        "shell_buffered_split",
			Name:      "shell",
			Arguments: argsJSON,
		})
		if bufRes.IsError {
			t.Fatalf("buffered shell returned error: %s", bufRes.Output)
		}
		bufSV, ok := bufRes.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("buffered StructuredValue = %T (%#v), want map[string]any", bufRes.StructuredValue, bufRes.StructuredValue)
		}
		if gotStdout, _ := bufSV["stdout"].(string); gotStdout != "{\"ok\":true}\n" {
			t.Fatalf("buffered StructuredValue[stdout] = %q, want exact JSON stdout", gotStdout)
		}
		if gotStderr, _ := bufSV["stderr"].(string); gotStderr != "WARN: noisy\n" {
			t.Fatalf("buffered StructuredValue[stderr] = %q, want exact stderr warning", gotStderr)
		}
		if gotOut, _ := bufSV["output"].(string); !strings.Contains(gotOut, `{"ok":true}`) || !strings.Contains(gotOut, "WARN: noisy") {
			t.Fatalf("buffered StructuredValue[output] = %q, want combined output", gotOut)
		}
		if bufSV["exit_code"] != 0 || bufSV["timed_out"] != false || bufSV["truncated"] != false {
			t.Fatalf("buffered StructuredValue metadata = %#v", bufSV)
		}
	})

	t.Run("streaming truncated tail and buffered combined-cap overflow report truncated=true", func(t *testing.T) {
		t.Parallel()
		// 1a. Streaming foreground timeout promotion via reg.ExecuteCall with >1 KiB
		// output exercises marshalShellToolResult -> dispatchedResult end to end.
		sPromo := newShellToolTestSession(t, SessionConfig{
			DefaultCommandTimeoutMS: 100,
			MaxCommandTimeoutMS:     100,
		})
		promoClk := agenttest.NewFakeClock()
		sPromo.jobManager.clock = promoClk

		promoArgs, err := json.Marshal(map[string]any{
			"command": "printf '%02048d\\n' 1; " + idleShellCommand,
		})
		if err != nil {
			t.Fatalf("marshal promo args: %v", err)
		}
		promoResCh := make(chan tool.ExecResult, 1)
		go func() {
			promoResCh <- sPromo.reg.ExecuteCall(context.Background(), sPromo.env, llm.ToolCallData{
				ID:        "shell_stream_fg_timeout",
				Name:      "shell",
				Arguments: promoArgs,
			})
		}()
		promoClk.BlockUntil(1)
		testwait.Until(t, "streaming shell output before foreground promotion", func() bool {
			sPromo.jobManager.mu.Lock()
			defer sPromo.jobManager.mu.Unlock()
			for _, run := range sPromo.jobManager.running {
				if run.output.Len() >= 2048 {
					return true
				}
			}
			return false
		})
		promoClk.Advance(time.Second)

		var promoRes tool.ExecResult
		select {
		case promoRes = <-promoResCh:
		// TRIPWIRE: the fake clock fired foreground promotion right before this
		// select, so ExecuteCall normally returns in milliseconds; 30s guards
		// only against a genuine hang.
		case <-time.After(30 * time.Second):
			t.Fatal("streaming shell did not return after foreground timeout promotion")
		}
		if promoRes.IsError {
			t.Fatalf("streaming foreground timeout IsError = true (%s), want false", promoRes.Output)
		}
		promoSV, ok := promoRes.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("streaming foreground timeout StructuredValue = %T (%#v), want map[string]any", promoRes.StructuredValue, promoRes.StructuredValue)
		}
		promoJobID, _ := promoSV["job_id"].(string)
		if promoJobID == "" {
			t.Fatalf("streaming foreground timeout StructuredValue[job_id] = %#v, want non-empty job_id", promoSV["job_id"])
		}
		t.Cleanup(func() {
			_, _ = sPromo.jobManager.stop(promoJobID)
			waitForShellDone(t, sPromo.jobManager, promoJobID)
		})
		if promoSV["status"] != string(jobstore.StatusRunning) || promoSV["timed_out"] != true || promoSV["truncated"] != true {
			t.Fatalf("streaming foreground timeout StructuredValue = %#v, want running/timed_out=true/truncated=true", promoSV)
		}

		// 1b. Streaming foreground command exceeding max_runtime_ms after emitting >1 KiB
		// exercises the registered shell handler -> runShell -> finishForegroundRuntimeTimeout
		// -> marshalShellToolResult path (max_runtime_ms is intentionally hidden from the
		// model-facing DefShell schema, so dispatch invokes the registered handler directly).
		sStream := newShellToolTestSession(t, SessionConfig{
			DefaultCommandTimeoutMS: 5000,
			MaxCommandTimeoutMS:     5000,
		})
		clk := agenttest.NewFakeClock()
		sStream.jobManager.clock = clk
		shellTool := sStream.reg.Get("shell")
		if shellTool == nil {
			t.Fatal("shell tool not registered")
		}
		type execOut struct {
			v   any
			err error
		}
		streamResCh := make(chan execOut, 1)
		go func() {
			v, callErr := shellTool.Exec(context.Background(), sStream.env, map[string]any{
				"command":        "printf '%02048d\\n' 1; " + idleShellCommand,
				"max_runtime_ms": 1000,
			})
			streamResCh <- execOut{v: v, err: callErr}
		}()
		clk.BlockUntil(2)
		testwait.Until(t, "streaming shell output before max_runtime_ms timeout", func() bool {
			sStream.jobManager.mu.Lock()
			defer sStream.jobManager.mu.Unlock()
			for _, run := range sStream.jobManager.running {
				if run.output.Len() >= 2048 {
					return true
				}
			}
			return false
		})
		clk.Advance(2 * time.Second)

		var gotExec execOut
		select {
		case gotExec = <-streamResCh:
		// TRIPWIRE: the fake clock fired max_runtime_ms right before this select,
		// so the signalled shell normally returns in milliseconds; 30s guards only
		// against a genuine hang.
		case <-time.After(30 * time.Second):
			t.Fatal("streaming shell did not return after max_runtime_ms")
		}
		if gotExec.err != nil {
			t.Fatalf("streaming max_runtime_ms Exec err = %v", gotExec.err)
		}
		st, ok := gotExec.v.(tool.StateResult)
		if !ok {
			t.Fatalf("streaming max_runtime_ms result = %T, want tool.StateResult", gotExec.v)
		}
		sv, ok := st.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("streaming timeout StructuredValue = %T (%#v), want map[string]any", st.StructuredValue, st.StructuredValue)
		}
		if jobID, _ := sv["job_id"].(string); jobID == "" {
			t.Fatalf("streaming timeout StructuredValue[job_id] = %#v, want non-empty job_id", sv["job_id"])
		}
		if sv["status"] != string(jobstore.StatusStopped) {
			t.Fatalf("streaming timeout StructuredValue[status] = %#v, want %q", sv["status"], jobstore.StatusStopped)
		}
		if sv["timed_out"] != true {
			t.Fatalf("streaming timeout StructuredValue[timed_out] = %#v, want true", sv["timed_out"])
		}
		if sv["truncated"] != true {
			t.Fatalf("streaming timeout StructuredValue[truncated] = %#v, want true", sv["truncated"])
		}

		// 2. Buffered path where stdout and stderr each fit under 256 KiB individually
		// (~200 KiB each) but their combined output (~400 KiB) exceeds 256 KiB must
		// report truncated=true.
		bufEnv := bufferedOnlyEnv{ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(t.TempDir())}
		sBuf := newSession(t, withEnv(bufEnv))
		cmd := `head -c 200000 /dev/zero | tr '\0' 'a'; head -c 200000 /dev/zero | tr '\0' 'b' >&2`
		argsJSON, _ := json.Marshal(map[string]any{"command": cmd})
		res := sBuf.reg.ExecuteCall(context.Background(), bufEnv, llm.ToolCallData{
			ID:        "shell_buf_combined_cap",
			Name:      "shell",
			Arguments: argsJSON,
		})
		if res.IsError {
			t.Fatalf("buffered shell error: %s", res.Output)
		}
		bufSV := res.StructuredValue.(map[string]any)
		if bufSV["truncated"] != true {
			t.Fatalf("buffered combined-cap StructuredValue[truncated] = %#v, want true", bufSV["truncated"])
		}
		if gotTotal, _ := bufSV["total_bytes"].(int64); gotTotal != 400_000 {
			t.Fatalf("buffered complete-capture StructuredValue[total_bytes] = %#v, want 400000", bufSV["total_bytes"])
		}
		if gotCombined, _ := bufSV["output"].(string); len(gotCombined) > maxShellStructuredBytes {
			t.Fatalf("buffered combined-cap StructuredValue[output] len = %d, want <= %d", len(gotCombined), maxShellStructuredBytes)
		}

		// 2b. Buffered path where both stdout and stderr individually exceed 256 KiB
		// must cap output, stdout, and stderr each within 256 KiB while preserving
		// each stream's head/tail and counting the full captures in total_bytes.
		overCmd := `printf 'HEAD_OUT_'; head -c 300000 /dev/zero | tr '\0' 'a'; printf '_TAIL_OUT'; printf 'HEAD_ERR_' >&2; head -c 300000 /dev/zero | tr '\0' 'b' >&2; printf '_TAIL_ERR' >&2`
		overArgsJSON, _ := json.Marshal(map[string]any{"command": overCmd})
		overRes := sBuf.reg.ExecuteCall(context.Background(), bufEnv, llm.ToolCallData{
			ID:        "shell_buf_both_over_cap",
			Name:      "shell",
			Arguments: overArgsJSON,
		})
		if overRes.IsError {
			t.Fatalf("buffered both-over-cap shell error: %s", overRes.Output)
		}
		overSV := overRes.StructuredValue.(map[string]any)
		if overSV["truncated"] != true {
			t.Fatalf("buffered both-over-cap StructuredValue[truncated] = %#v, want true", overSV["truncated"])
		}
		const wantOverTotal = int64(2 * (len("HEAD_OUT_") + 300_000 + len("_TAIL_OUT")))
		if gotTotal, _ := overSV["total_bytes"].(int64); gotTotal != wantOverTotal {
			t.Fatalf("buffered both-over-cap StructuredValue[total_bytes] = %#v, want %d", overSV["total_bytes"], wantOverTotal)
		}
		for _, field := range []struct {
			key, head, tail string
		}{
			{key: "output", head: "HEAD_OUT_", tail: "_TAIL_ERR"},
			{key: "stdout", head: "HEAD_OUT_", tail: "_TAIL_OUT"},
			{key: "stderr", head: "HEAD_ERR_", tail: "_TAIL_ERR"},
		} {
			val, _ := overSV[field.key].(string)
			if len(val) > maxShellStructuredBytes {
				t.Fatalf("buffered both-over-cap StructuredValue[%s] len = %d, want <= %d", field.key, len(val), maxShellStructuredBytes)
			}
			if !utf8.ValidString(val) {
				t.Fatalf("buffered both-over-cap StructuredValue[%s] is not valid UTF-8", field.key)
			}
			if !strings.HasPrefix(val, field.head) || !strings.HasSuffix(val, field.tail) {
				t.Fatalf("buffered both-over-cap StructuredValue[%s] did not preserve head %q and tail %q", field.key, field.head, field.tail)
			}
		}

		// 3. Buffered path where the runner clipped stdout/stderr (StdoutTruncated/StderrTruncated)
		// must keep truncated=true and omit total_bytes rather than reporting the excerpt size.
		clipEnv := &clippedExecStubEnv{
			ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(t.TempDir()),
			res: execenv.ExecResult{
				Stdout:          "head\n[... 2000000 bytes omitted ...]\ntail",
				StdoutTruncated: true,
			},
		}
		sClip := newSession(t, withEnv(clipEnv))
		clipRes := sClip.reg.ExecuteCall(context.Background(), clipEnv, llm.ToolCallData{
			ID:        "shell_buf_capture_clipped",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"echo clipped"}`),
		})
		if clipRes.IsError {
			t.Fatalf("clipped buffered shell error: %s", clipRes.Output)
		}
		clipSV := clipRes.StructuredValue.(map[string]any)
		if clipSV["truncated"] != true {
			t.Fatalf("clipped capture StructuredValue[truncated] = %#v, want true", clipSV["truncated"])
		}
		if _, hasTotal := clipSV["total_bytes"]; hasTotal {
			t.Fatalf("clipped capture StructuredValue unexpectedly included total_bytes=%#v", clipSV["total_bytes"])
		}
	})

	t.Run("buffered shell classifies signalled command as command_killed while preserving nonzero exit and cancellation precedence", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("POSIX SIGTERM test")
		}
		// Wrap LocalExecutionEnvironment behind execenv.ExecutionEnvironment alone
		// so runShell takes the buffered ExecCommand path backed by the real local runner.
		localEnv := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(localEnv.Cleanup)
		bufEnv := bufferedOnlyEnv{ExecutionEnvironment: localEnv}
		sBuf := newSession(t, withEnv(bufEnv))

		sigRes := sBuf.reg.ExecuteCall(context.Background(), bufEnv, llm.ToolCallData{
			ID:        "shell_buf_sigterm",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"kill -TERM $$"}`),
		})
		sigSV, ok := sigRes.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("signalled buffered shell StructuredValue = %T, want map[string]any (output=%q)", sigRes.StructuredValue, sigRes.Output)
		}
		if sigSV["exit_code"] != -1 {
			t.Fatalf("signalled buffered shell exit_code = %#v, want -1 (output=%q)", sigSV["exit_code"], sigRes.Output)
		}
		if sigSV["status"] != string(jobstore.StatusCommandKilled) {
			t.Fatalf("signalled buffered shell status = %#v, want %q", sigSV["status"], jobstore.StatusCommandKilled)
		}
		if sigSV["timed_out"] != false {
			t.Fatalf("signalled buffered shell timed_out = %#v, want false", sigSV["timed_out"])
		}

		nzRes := sBuf.reg.ExecuteCall(context.Background(), bufEnv, llm.ToolCallData{
			ID:        "shell_buf_nonzero",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"exit 7"}`),
		})
		nzSV := nzRes.StructuredValue.(map[string]any)
		if nzSV["exit_code"] != 7 || nzSV["status"] != string(jobstore.StatusCommandExitedNonzero) {
			t.Fatalf("nonzero buffered shell = exit_code:%#v status:%#v, want 7/%q", nzSV["exit_code"], nzSV["status"], jobstore.StatusCommandExitedNonzero)
		}

		// Cancellation precedence: a cancelled context still reports cancelled even if exit_code < 0.
		cancelEnv := &clippedExecStubEnv{
			ExecutionEnvironment: localEnv,
			res:                  execenv.ExecResult{ExitCode: -1},
			err:                  context.Canceled,
		}
		sCancel := newSession(t, withEnv(cancelEnv))
		cancelRes := sCancel.reg.ExecuteCall(context.Background(), cancelEnv, llm.ToolCallData{
			ID:        "shell_buf_cancel",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"echo waiting"}`),
		})
		cancelSV, ok := cancelRes.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("cancelled buffered shell StructuredValue = %T, want map[string]any (output=%q)", cancelRes.StructuredValue, cancelRes.Output)
		}
		if cancelSV["status"] != string(jobstore.StatusCancelled) {
			t.Fatalf("cancelled buffered shell status = %#v, want %q", cancelSV["status"], jobstore.StatusCancelled)
		}

		// Timeout classification: a buffered command that exceeds its timeout
		// reports status="stopped" with timed_out=true and preserves timeout Output.
		sTimeout := newSession(t, withEnv(bufEnv), withConfig(SessionConfig{
			DefaultCommandTimeoutMS: 200,
			MaxCommandTimeoutMS:     200,
		}))
		toRes := sTimeout.reg.ExecuteCall(context.Background(), bufEnv, llm.ToolCallData{
			ID:        "shell_buf_timeout",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"printf 'partial\\n'; sleep 5"}`),
		})
		toSV, ok := toRes.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("timed-out buffered shell StructuredValue = %T, want map[string]any (output=%q)", toRes.StructuredValue, toRes.Output)
		}
		if toSV["status"] != string(jobstore.StatusStopped) {
			t.Fatalf("timed-out buffered shell status = %#v, want %q", toSV["status"], jobstore.StatusStopped)
		}
		if toSV["timed_out"] != true {
			t.Fatalf("timed-out buffered shell timed_out = %#v, want true", toSV["timed_out"])
		}
		if toSV["exit_code"] != 124 {
			t.Fatalf("timed-out buffered shell exit_code = %#v, want 124", toSV["exit_code"])
		}
		if !strings.Contains(toRes.Output, "timed_out=true") {
			t.Fatalf("timed-out buffered shell Output lost timeout text: %q", toRes.Output)
		}

		// Launch failure (moved/removed session working directory) vs real exit 127:
		// a runner launch error returns status="failed", while an actual exit 127
		// (or CommandStartError) returns status="command_exited_nonzero".
		exit127Res := sBuf.reg.ExecuteCall(context.Background(), bufEnv, llm.ToolCallData{
			ID:        "shell_buf_exit127",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"exit 127"}`),
		})
		exit127SV := exit127Res.StructuredValue.(map[string]any)
		if exit127SV["exit_code"] != 127 || exit127SV["status"] != string(jobstore.StatusCommandExitedNonzero) {
			t.Fatalf("exit 127 buffered shell = exit_code:%#v status:%#v, want 127/%q", exit127SV["exit_code"], exit127SV["status"], jobstore.StatusCommandExitedNonzero)
		}

		vanishingDir := filepath.Join(t.TempDir(), "moved-cwd")
		if err := os.Mkdir(vanishingDir, 0o755); err != nil {
			t.Fatal(err)
		}
		vanishingLocal := execenv.NewLocalExecutionEnvironment(vanishingDir)
		t.Cleanup(vanishingLocal.Cleanup)
		vanishingBuf := bufferedOnlyEnv{ExecutionEnvironment: vanishingLocal}
		sVanish := newSession(t, withEnv(vanishingBuf))
		if err := os.Remove(vanishingDir); err != nil {
			t.Fatal(err)
		}
		launchRes := sVanish.reg.ExecuteCall(context.Background(), vanishingBuf, llm.ToolCallData{
			ID:        "shell_buf_launch_fail",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"echo hi | cat"}`),
		})
		if !launchRes.IsError {
			t.Fatalf("moved-cwd buffered shell IsError = false, want true (output=%q)", launchRes.Output)
		}
		launchSV, ok := launchRes.StructuredValue.(map[string]any)
		if !ok {
			t.Fatalf("moved-cwd buffered shell StructuredValue = %T, want map[string]any (output=%q)", launchRes.StructuredValue, launchRes.Output)
		}
		if launchSV["status"] != string(jobstore.StatusFailed) {
			t.Fatalf("moved-cwd buffered shell status = %#v, want %q (exit_code=%#v output=%q)", launchSV["status"], jobstore.StatusFailed, launchSV["exit_code"], launchRes.Output)
		}

		// CommandStartError represents a shell-equivalent 126/127 exit, not a runner failure.
		refusalEnv := &clippedExecStubEnv{
			ExecutionEnvironment: localEnv,
			res:                  execenv.ExecResult{ExitCode: 126},
			err:                  &execenv.CommandStartError{Status: 126, Err: os.ErrPermission},
		}
		sRefusal := newSession(t, withEnv(refusalEnv))
		refusalRes := sRefusal.reg.ExecuteCall(context.Background(), refusalEnv, llm.ToolCallData{
			ID:        "shell_buf_start_refusal",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"echo refused"}`),
		})
		refusalSV := refusalRes.StructuredValue.(map[string]any)
		if refusalSV["status"] != string(jobstore.StatusCommandExitedNonzero) {
			t.Fatalf("CommandStartError buffered shell status = %#v, want %q", refusalSV["status"], jobstore.StatusCommandExitedNonzero)
		}
	})
}

type bufferedOnlyEnv struct {
	execenv.ExecutionEnvironment
}

type clippedExecStubEnv struct {
	execenv.ExecutionEnvironment
	res execenv.ExecResult
	err error
}

func (c *clippedExecStubEnv) ExecCommand(context.Context, string, int, string, map[string]string) (execenv.ExecResult, error) {
	return c.res, c.err
}

// TestCompleteOrHandleKeptNoNotification pins spec §6.4(d): a within-bound
// job that finishes and is kept (large output) has NotifyState "not_armed" —
// synchronous completion needs no duplicate terminal notification.
func TestCompleteOrHandleKeptNoNotification(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"head -c 70000 </dev/zero | tr '\\0' 'x'"}`),
	})
	if res.IsError {
		t.Fatalf("shell returned error: %s", res.Output)
	}
	var out struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal: %v (output: %s)", err, res.Output)
	}
	if out.JobID == "" {
		t.Skip("command did not produce a kept job_id; notification test requires kept record")
	}

	rec := loadShellRecord(t, s.jobManager, out.JobID)
	if rec.NotifyState != jobstore.NotifyNotArmed {
		t.Fatalf("kept within-bound job NotifyState = %q, want %q (spec §6.4d — synchronous completion must not arm notification)", rec.NotifyState, jobstore.NotifyNotArmed)
	}
}

// TestFormatShellResultPromotionFooter pins the wording a promoted foreground
// command sees (job-control.md: foreground promotion). The command is not
// done and did not fail — the foreground wait ended and the work continues as
// a durable job. The footer must say the job is still running, name the job
// id, point at read_transcript for durable output, describe completion as
// notification-driven, and tell the agent not to relaunch or poll.
func TestFormatShellResultPromotionFooter(t *testing.T) {
	t.Parallel()
	reason := "foreground_timeout"
	output := "partial output\n"
	got := formatShellResult(shellToolResult{
		JobID:         "job_promoted",
		Type:          "shell",
		Status:        string(jobstore.StatusRunning),
		Reason:        &reason,
		Mode:          "background",
		TimedOut:      true,
		WaitElapsedMS: 120000,
		Output:        &output,
	})
	for _, want := range []string{
		"still running",
		"job_promoted",
		`read_transcript(transcript_ref="job:job_promoted")`,
		"notification",
		"do not relaunch or poll",
		// #501: the footer must state the measured wait, so the model's pacing
		// arithmetic uses the real 120s foreground wait, not the 600s the
		// command intended to sleep.
		"the foreground wait ended after 2m, not the command",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("promotion footer = %q, want it to contain %q", got, want)
		}
	}
	if strings.Contains(got, "timed out") {
		t.Fatalf("promotion footer = %q, must not say the command itself timed out", got)
	}
}

// TestFormatShellResultBackgroundReminderOneShot pins #2644: the background-job
// reminder must not promise a wake that a one-shot run cannot deliver. Under
// `evener run` (TurnEndsProcess) the process exits once the turn's work drains,
// and a background job still running then is stopped unless a job_watch is set.
// The serve-mode reminder keeps its notify-and-wake wording.
func TestFormatShellResultBackgroundReminderOneShot(t *testing.T) {
	t.Parallel()
	fgTimeoutReason := "foreground_timeout"
	cases := []struct {
		name string
		res  shellToolResult
	}{
		{
			name: "direct",
			res: shellToolResult{
				JobID:  "job_direct",
				Type:   "shell",
				Status: string(jobstore.StatusRunning),
				Mode:   "background",
			},
		},
		{
			name: "promoted",
			res: shellToolResult{
				JobID:         "job_promoted",
				Type:          "shell",
				Status:        string(jobstore.StatusRunning),
				Reason:        &fgTimeoutReason,
				Mode:          "background",
				TimedOut:      true,
				WaitElapsedMS: 120000,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reason := ""
			if tc.res.Reason != nil {
				reason = *tc.res.Reason
			}
			res := shellResult{
				JobID:               tc.res.JobID,
				Type:                tc.res.Type,
				Status:              tc.res.Status,
				Reason:              reason,
				RunningInBackground: true,
				TimedOut:            tc.res.TimedOut,
				WaitElapsedMS:       tc.res.WaitElapsedMS,
			}

			normalRes, err := marshalShellToolResult(res, 30000, 0, false, "")
			if err != nil {
				t.Fatalf("marshalShellToolResult(normal): %v", err)
			}
			normal := normalRes.Output
			if !strings.Contains(normal, "<system-reminder>") || !strings.Contains(normal, "</system-reminder>") {
				t.Fatalf("serve-mode reminder = %q, want <system-reminder> wrapper", normal)
			}
			if strings.Contains(normal, "job_watch") {
				t.Fatalf("serve-mode reminder = %q, must not mention the one-shot job_watch remedy", normal)
			}
			if !strings.Contains(normal, tc.res.JobID) {
				t.Fatalf("serve-mode result = %q, want job id %q", normal, tc.res.JobID)
			}
			for _, token := range []string{
				"job:" + tc.res.JobID,
				`next="log_quietly_and_end_turn"`,
			} {
				if !strings.Contains(normal, token) {
					t.Fatalf("serve-mode reminder = %q, want API contract token %q", normal, token)
				}
			}

			oneShotOut, err := marshalShellToolResult(res, 30000, 0, true, "")
			if err != nil {
				t.Fatalf("marshalShellToolResult(one-shot): %v", err)
			}
			oneShot := oneShotOut.Output
			for _, token := range []string{
				"<system-reminder>",
				"</system-reminder>",
				"job:" + tc.res.JobID,
				"job_watch",
				`operation="create"`,
				fmt.Sprintf(`source=%q`, tc.res.JobID),
				"progress_interval_ms",
				"output_match",
				`next="log_quietly_and_end_turn"`,
			} {
				if !strings.Contains(oneShot, token) {
					t.Fatalf("one-shot reminder = %q, want API contract token %q", oneShot, token)
				}
			}
			// The progress-watch and quiet-yield sequence must be gated on
			// needing completion, with output_match named for readiness wakes
			// (e.g., local servers that should not hold one-shot drain open).
			if !strings.Contains(oneShot, "If you need completion") {
				t.Fatalf("one-shot reminder = %q, must make progress_interval_ms conditional on needing completion", oneShot)
			}
			if !strings.Contains(oneShot, "output_match") || !strings.Contains(oneShot, "ready") {
				t.Fatalf("one-shot reminder = %q, must describe output_match as the readiness wake path", oneShot)
			}

			// A realistic 39-char job ID plus >8 MiB retention overflow and
			// preview output must still fit inside shellToolResultMinJSONChars
			// (800 runes) without losing the retention notice or wait calls.
			overflowRes := res
			overflowRes.JobID = "job_035514ILLd2AItKGBsTeAf_5W7EwEDzQi0B"
			overflowRes.Output = strings.Repeat("x", 600)
			overflowRes.TotalBytes = 108 * 1024 * 1024
			overflowRes.DroppedBytes = 100 * 1024 * 1024
			overflowOut, err := marshalShellToolResult(overflowRes, shellToolResultMinJSONChars, 0, true, "")
			if err != nil {
				t.Fatalf("marshalShellToolResult(one-shot overflow): %v", err)
			}
			if gotRunes := len([]rune(overflowOut.Output)); gotRunes > shellToolResultMinJSONChars {
				t.Fatalf("one-shot retention-overflow output = %d runes, want <= %d: %q", gotRunes, shellToolResultMinJSONChars, overflowOut.Output)
			}
			for _, token := range []string{
				overflowRes.JobID,
				"104857600 bytes dropped (retention cap)",
				fmt.Sprintf(`job_watch(operation="create", source=%q, progress_interval_ms=180000)`, overflowRes.JobID),
				`communicate(next="log_quietly_and_end_turn", content="Waiting.")`,
				"output_match",
			} {
				if !strings.Contains(overflowOut.Output, token) {
					t.Fatalf("one-shot retention-overflow output missing %q: %q", token, overflowOut.Output)
				}
			}

			// The tool-result reminder must never emit a literal <job-notification
			// tag; reserve that wire frame strictly for delivered notifications.
			if strings.Contains(oneShot, "<job-notification") {
				t.Fatalf("one-shot reminder = %q, must not contain literal <job-notification frame tag", oneShot)
			}
			if strings.Contains(normal, "<job-notification") {
				t.Fatalf("serve-mode reminder = %q, must not contain literal <job-notification frame tag", normal)
			}

			namedOut, err := marshalShellToolResult(res, 30000, 0, true, "reply_parent")
			if err != nil {
				t.Fatalf("marshalShellToolResult(named): %v", err)
			}
			if !strings.Contains(namedOut.Output, `reply_parent(next="log_quietly_and_end_turn"`) {
				t.Fatalf("custom result tool reminder = %q, want reply_parent call", namedOut.Output)
			}
		})
	}
}

// TestFormatShellResultRunTimeoutFooter pins the wording for a genuine
// stopped/run_timeout terminal result (job-control.md:212, :214): the process
// was stopped by evener's own runtime limit, not by failing on its own. The
// footer must attribute the stop to evener's runtime limit and must not present
// it as an ordinary exit/failure.
func TestFormatShellResultRunTimeoutFooter(t *testing.T) {
	t.Parallel()
	reason := "run_timeout"
	output := "built most of the way\n"
	exitCode := -1
	got := formatShellResult(shellToolResult{
		Type:     "shell",
		Status:   string(jobstore.StatusStopped),
		Reason:   &reason,
		Mode:     "foreground",
		TimedOut: false,
		ExitCode: &exitCode,
		Output:   &output,
	})
	for _, want := range []string{"evener", "runtime limit"} {
		if !strings.Contains(got, want) {
			t.Fatalf("run_timeout footer = %q, want it to contain %q", got, want)
		}
	}
	for _, notWant := range []string{"exit -1", "exit -"} {
		if strings.Contains(got, notWant) {
			t.Fatalf("run_timeout footer = %q, must not present the stop as an ordinary exit code", got)
		}
	}
}

// TestFormatShellResultRunTimeoutZeroOutputFooter pins the zero-output case of
// a genuine run_timeout stop: the footer must additionally say the process
// produced no output before the limit, since a silent process may simply
// still have been working (e.g. compiling).
func TestFormatShellResultRunTimeoutZeroOutputFooter(t *testing.T) {
	t.Parallel()
	reason := "run_timeout"
	exitCode := -1
	got := formatShellResult(shellToolResult{
		Type:     "shell",
		Status:   string(jobstore.StatusStopped),
		Reason:   &reason,
		Mode:     "foreground",
		TimedOut: false,
		ExitCode: &exitCode,
	})
	for _, want := range []string{"evener", "runtime limit", "no output"} {
		if !strings.Contains(got, want) {
			t.Fatalf("zero-output run_timeout footer = %q, want it to contain %q", got, want)
		}
	}
}

func newShellToolTestSession(t *testing.T, cfg SessionConfig) *Session {
	t.Helper()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess
}

func TestShellToolSandboxOffCwdOutsideWorkingDirectory(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("pwd is POSIX-only")
	}
	for _, explicit := range []bool{false, true} {
		base := t.TempDir()
		root := filepath.Join(base, "workspace")
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		s := newSession(t, withDir(root))
		if explicit {
			s.env.(*execenv.LocalExecutionEnvironment).Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeOff}
		}
		want, err := filepath.EvalSymlinks(base)
		if err != nil {
			t.Fatal(err)
		}
		for _, cwd := range []string{base, ".."} {
			res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{ID: "c1", Name: "shell", Arguments: json.RawMessage(fmt.Sprintf(`{"command":"pwd","cwd":%q}`, cwd))})
			if res.IsError || !strings.Contains(res.Output, want) {
				t.Fatalf("cwd %q returned error=%v, output=%q; want %s", cwd, res.IsError, res.Output, want)
			}
		}
	}
}

func TestShellToolConfinedCwdOutsideWorkingDirectory(t *testing.T) {
	t.Parallel()
	for _, policy := range []sandbox.ResolvedPolicy{
		{Mode: sandbox.ModeReadOnly}, {Mode: sandbox.ModeWorkspaceWrite}, {Mode: sandbox.ModeRestricted}, {Mode: sandbox.ModeOff, WriteBlocked: true},
	} {
		env := execenv.NewLocalExecutionEnvironment(t.TempDir())
		t.Cleanup(env.Cleanup)
		env.Sandbox = &policy
		if _, err := resolveShellWorkingDir(env, t.TempDir()); err == nil {
			t.Fatalf("policy %+v accepted external cwd", policy)
		}
	}
}

// TestShellToolConfinedCwdRefusalPreservesWorkViaCd pins the actionable-refusal
// resolution for issue #4332: a confined session still refuses an outside cwd,
// and the caller's operation succeeds through the documented `cd <path> && …`
// form inside the command. The refusal asserts only that the call failed, not
// the human-readable wording.
func TestShellToolConfinedCwdRefusalPreservesWorkViaCd(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("pwd is POSIX-only")
	}
	s := newSession(t, withDir(t.TempDir()))
	s.env.(*execenv.LocalExecutionEnvironment).Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeRestricted}

	// A space and a quote in the path pin the suggested command's shell quoting;
	// the cd form below runs it for real.
	outside := filepath.Join(t.TempDir(), "my project's dir")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	const payload = "preserved-through-cd"
	if err := os.WriteFile(filepath.Join(outside, "marker.txt"), []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}

	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "shell",
		Arguments: json.RawMessage(fmt.Sprintf(`{"command":"cat marker.txt","cwd":%q}`, outside)),
	})
	if !res.IsError {
		t.Fatalf("shell with an outside cwd should be refused, got: %s", res.Output)
	}
	if strings.Contains(res.Output, payload) {
		t.Fatalf("refused command still read the outside file: %s", res.Output)
	}

	cdArgs, err := json.Marshal(map[string]any{"command": fmt.Sprintf("cd %s && cat marker.txt", shellSingleQuote(outside))})
	if err != nil {
		t.Fatal(err)
	}
	res = s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "c2",
		Name:      "shell",
		Arguments: cdArgs,
	})
	if res.IsError || !strings.Contains(res.Output, payload) {
		t.Fatalf("documented cd form did not preserve the work: error=%v output=%q", res.IsError, res.Output)
	}
}

// advertisedShellMode reads the mode property from the definition the session
// actually advertises, resolving the provider's wire name for shell rather
// than assuming the canonical name.
func advertisedShellMode(t *testing.T, s *Session) map[string]any {
	t.Helper()
	name := providerToolName("shell", s.profile.ToolNameMap())
	for _, def := range s.ToolDefinitions() {
		if def.Name != name {
			continue
		}
		props, ok := def.Parameters["properties"].(map[string]any)
		if !ok {
			t.Fatalf("shell definition has no properties: %#v", def.Parameters)
		}
		mode, ok := props["mode"].(map[string]any)
		if !ok {
			t.Fatalf("shell definition has no mode property: %#v", props)
		}
		return mode
	}
	t.Fatalf("session does not advertise %q", name)
	return nil
}

// advertisedShellModeEnum reads the mode enum from the definition the session
// actually advertises.
func advertisedShellModeEnum(t *testing.T, s *Session) []any {
	t.Helper()
	mode := advertisedShellMode(t, s)
	enum, ok := mode["enum"].([]any)
	if !ok {
		t.Fatalf("shell mode has no enum: %#v", mode)
	}
	return enum
}

// requireShellModeEnum asserts the session's advertised shell mode enum.
func requireShellModeEnum(t *testing.T, s *Session, context string, want ...any) {
	t.Helper()
	if got := advertisedShellModeEnum(t, s); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s shell mode enum = %#v, want %#v", context, got, want)
	}
}

// requireDetachUnsupported asserts the fixture's environment cannot disown a
// process and that a detached call through the real registry still refuses.
func requireDetachUnsupported(t *testing.T, s *Session) {
	t.Helper()
	env := s.currentEnv()
	reporter, ok := env.(execenv.DetachSupportReporter)
	if !ok || reporter.DetachSupported() {
		t.Fatal("environment reports DetachSupported; the fixture does not reproduce the mismatch")
	}
	res := s.reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
		ID:        "detached-under-sandbox",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"true","mode":"detached"}`),
	})
	if !res.IsError || !errors.Is(res.Err, execenv.ErrDetachUnsupported) {
		t.Fatalf("sandboxed detached call = (%q, %v), want ErrDetachUnsupported", res.Output, res.Err)
	}
}

// TestShellModeDetachedFollowsEnvironment pins the advertised shell mode enum
// to the live environment's detach capability (issue #4422): a sandboxed
// session must not offer mode:"detached" that DetachCommand refuses, and a
// detach-capable environment must still offer and accept it. The subtests share
// one session and drive it through both directions of the environment swap, so
// an implementation that narrows the enum forever after the first swap fails
// the capable-return control.
func TestShellModeDetachedFollowsEnvironment(t *testing.T) {
	s := newTestSession(t)
	base, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("session environment = %T, want *execenv.LocalExecutionEnvironment", s.currentEnv())
	}

	t.Run("init-time sandboxed session narrows at construction", func(t *testing.T) {
		wrapped := execenv.NewLocalExecutionEnvironment(t.TempDir())
		wrapped.Wrapper = &sandbox.Wrapper{}
		cfg := minimalTestSessionConfig(t)
		cfg.DisableMemory = true
		initSess := newSession(t, withEnv(wrapped), withConfig(cfg))
		requireShellModeEnum(t, initSess, "init-time sandboxed session", "foreground", "background")
		requireDetachUnsupported(t, initSess)
	})

	t.Run("baseline follows the platform", func(t *testing.T) {
		want := []any{"foreground", "background"}
		if base.DetachSupported() {
			want = append(want, "detached")
		}
		requireShellModeEnum(t, s, "fresh session", want...)
	})

	t.Run("sandboxed swap narrows the enum", func(t *testing.T) {
		wrapped := base.WithWorkingDirectory(t.TempDir())
		wrapped.Wrapper = &sandbox.Wrapper{}
		if err := s.swapEnvAndRefresh(wrapped, nil); err != nil {
			t.Fatalf("swap to sandboxed environment: %v", err)
		}
		want := []any{"foreground", "background"}
		requireShellModeEnum(t, s, "sandboxed session", want...)
		preparedMode, _ := s.shellToolForDiagnostics(s.reg.Get("shell")).Definition.Parameters["properties"].(map[string]any)["mode"].(map[string]any)
		if got := preparedMode["enum"]; !reflect.DeepEqual(got, want) {
			t.Fatalf("shell repair schema mode enum = %#v, want %#v; validation prose would still list detached", got, want)
		}
		requireDetachUnsupported(t, s)
		res := s.execTool(context.Background(), llm.ToolCallData{
			ID:        "detached-through-preparation",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"true","mode":"detached"}`),
		}, "")
		if !res.IsError || !errors.Is(res.Err, execenv.ErrDetachUnsupported) {
			t.Fatalf("sandboxed detached call through preparation = (%q, %v), want ErrDetachUnsupported", res.Output, res.Err)
		}
	})

	t.Run("capable return restores the enum and acceptance", func(t *testing.T) {
		if !base.DetachSupported() {
			t.Skip("detached execution is unsupported on this platform")
		}
		plain := base.WithWorkingDirectory(t.TempDir())
		if err := s.swapEnvAndRefresh(plain, nil); err != nil {
			t.Fatalf("swap to plain environment: %v", err)
		}
		if !plain.DetachSupported() {
			t.Fatal("plain environment reports DetachSupported false; the capable-return fixture is wrong")
		}
		requireShellModeEnum(t, s, "unsandboxed session", "foreground", "background", "detached")
		res := s.reg.ExecuteCall(context.Background(), s.currentEnv(), llm.ToolCallData{
			ID:        "detached-unsandboxed",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"exec true","mode":"detached"}`),
		})
		if res.IsError {
			t.Fatalf("unsandboxed detached call failed: %s", res.Output)
		}
		var out detachedShellToolResult
		if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
			t.Fatalf("unmarshal detached result: %v (output: %s)", err, res.Output)
		}
		if out.Mode != "detached" || out.PID <= 0 {
			t.Fatalf("detached result = %+v, want mode detached and a positive pid", out)
		}
		s.mu.Lock()
		receipts := append([]sessionDetachedProcess(nil), s.detachedProcesses...)
		s.mu.Unlock()
		if len(receipts) != 1 {
			t.Fatalf("detached completion receipts = %d, want 1", len(receipts))
		}
		select {
		case <-receipts[0].done:
		// TRIPWIRE: `exec true` reports completion in milliseconds; this bound only keeps a broken completion receipt from hanging the suite.
		case <-time.After(10 * time.Second):
			if p, err := os.FindProcess(receipts[0].pid); err == nil {
				_ = p.Kill()
			}
			t.Fatalf("detached process %d did not report completion", receipts[0].pid)
		}
	})
}

func TestShellCwdWithShellOperatorsGetsPathHint(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("directory names with ; are POSIX-only")
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "a;b"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := execenv.NewLocalExecutionEnvironment(root)
	t.Cleanup(env.Cleanup)

	got, err := resolveShellWorkingDir(env, "a;b")
	if err != nil || got != filepath.Join(root, "a;b") {
		t.Fatalf("existing directory a;b = %q, %v; want it accepted", got, err)
	}
	for _, fragment := range []string{
		"missing 2>/dev/null || sed -n 1p x",
		"missing && ls",
		"missing | head",
		"missing; ls",
		"cd missing",
		"ls -la missing",
		"git -C missing status",
	} {
		if _, err := resolveShellWorkingDir(env, fragment); !errors.Is(err, errShellCwdIsCommand) {
			t.Fatalf("cwd %q error = %v, want errShellCwdIsCommand", fragment, err)
		}
	}
	_, err = resolveShellWorkingDir(env, "my missing dir")
	if !errors.Is(err, errShellCwdNotFound) || errors.Is(err, errShellCwdIsCommand) {
		t.Fatalf("missing path with spaces error = %v, want only errShellCwdNotFound", err)
	}
	_, err = resolveShellWorkingDir(env, "missing")
	if !errors.Is(err, errShellCwdNotFound) || errors.Is(err, errShellCwdIsCommand) {
		t.Fatalf("plain missing path error = %v, want only errShellCwdNotFound", err)
	}
}

func TestShellTimeoutPolicyOneShotDefaults(t *testing.T) {
	t.Parallel()

	t.Run("policy helper", func(t *testing.T) {
		t.Parallel()
		interactive := &toolDeps{cmdTimeouts: func() (int, int) { return defaultShellBlockTimeoutMS, maxShellBlockTimeoutMS }}
		oneShot := &toolDeps{turnEndsProcess: true, cmdTimeouts: func() (int, int) { return defaultShellBlockTimeoutMS, maxShellBlockTimeoutMS }}
		oneShotCustomDef := &toolDeps{turnEndsProcess: true, cmdTimeouts: func() (int, int) { return 30_000, maxShellBlockTimeoutMS }}

		if got := applyShellTimeoutPolicy(interactive, shellArgs{Mode: shellModeForeground}); got.BlockTimeoutMS != defaultShellBlockTimeoutMS {
			t.Fatalf("interactive foreground BlockTimeoutMS = %d, want %d", got.BlockTimeoutMS, defaultShellBlockTimeoutMS)
		}
		if got := applyShellTimeoutPolicy(oneShot, shellArgs{Mode: shellModeForeground}); got.BlockTimeoutMS != defaultShellBlockTimeoutMS {
			t.Fatalf("one-shot foreground BlockTimeoutMS = %d, want %d", got.BlockTimeoutMS, defaultShellBlockTimeoutMS)
		}
		if got := applyShellTimeoutPolicy(oneShot, shellArgs{Mode: shellModeForeground, BlockTimeoutMS: 45_000}); got.BlockTimeoutMS != 45_000 {
			t.Fatalf("one-shot explicit BlockTimeoutMS = %d, want 45000", got.BlockTimeoutMS)
		}
		if got := applyShellTimeoutPolicy(oneShot, shellArgs{Mode: shellModeBackground}); got.BlockTimeoutMS != defaultShellBlockTimeoutMS {
			t.Fatalf("one-shot background BlockTimeoutMS = %d, want %d", got.BlockTimeoutMS, defaultShellBlockTimeoutMS)
		}
		if got := applyShellTimeoutPolicy(oneShotCustomDef, shellArgs{Mode: shellModeForeground}); got.BlockTimeoutMS != 30_000 {
			t.Fatalf("one-shot custom default BlockTimeoutMS = %d, want 30000", got.BlockTimeoutMS)
		}
	})

	t.Run("session tool execution", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name            string
			turnEndsProcess bool
			want            int
		}{
			{name: "interactive", turnEndsProcess: false, want: defaultShellBlockTimeoutMS},
			{name: "one-shot", turnEndsProcess: true, want: defaultShellBlockTimeoutMS},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				env := &captureEnv{wd: t.TempDir()}
				s := newSession(t, withEnv(env), withConfig(SessionConfig{TurnEndsProcess: tc.turnEndsProcess}))
				res := s.reg.ExecuteCall(context.Background(), env, llm.ToolCallData{
					ID:        "c1",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"echo hi"}`),
				})
				if res.IsError {
					t.Fatalf("shell returned error: %s", res.Output)
				}
				if got := env.LastTimeoutMS(); got != tc.want {
					t.Fatalf("timeout = %d, want %d", got, tc.want)
				}
			})
		}
	})
}

func TestShellHeadSampleResultPresentationAndRetention(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("head sample grammar is POSIX only")
	}
	jm, env := newShellTestRig(t)
	env.EnvPolicy = execenv.EnvPolicyCoreOnly
	defer jm.close()
	small := runShell(context.Background(), jm, env, shellArgs{Command: "yes item | head -2", BlockTimeoutMS: 5000})
	smallResult, err := marshalShellToolResult(small, shellToolResultDefaultMaxChars, 200, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if smallResult.IsError {
		t.Fatalf("small sample is_error = true; output %q", smallResult.Output)
	}
	smallOut, ok := smallResult.State.(shellToolResult)
	if !ok {
		t.Fatalf("state type = %T, want shellToolResult", smallResult.State)
	}
	if smallOut.Status != string(jobstore.StatusCompleted) || smallOut.Reason == nil || *smallOut.Reason != headSampleReason || smallOut.ExitCode == nil || *smallOut.ExitCode != 141 {
		t.Fatalf("small state = %s/%v/%v, want completed/%s/141", smallOut.Status, smallOut.Reason, smallOut.ExitCode, headSampleReason)
	}
	if smallOut.JobID != "" {
		t.Fatalf("small sample retained job %q, want inline", smallOut.JobID)
	}
	if strings.Count(strings.TrimSpace(smallResult.Output), "item") != 2 {
		t.Fatalf("small output = %q, want two sample lines", smallResult.Output)
	}
	if strings.Count(strings.ToLower(smallResult.Output), strings.ToLower(headSampleNote)) != 1 {
		t.Fatalf("small output note count != 1: %q", smallResult.Output)
	}
	smallStructured, ok := smallResult.StructuredValue.(map[string]any)
	if !ok {
		t.Fatalf("small structured type = %T, want map[string]any", smallResult.StructuredValue)
	}
	if smallStructured["status"] != string(jobstore.StatusCompleted) || smallStructured["exit_code"] != 141 || smallStructured["reason"] != headSampleReason {
		t.Fatalf("small structured = %#v, want completed/%s/141", smallStructured, headSampleReason)
	}
	if output, _ := smallStructured["output"].(string); strings.Contains(strings.ToLower(output), strings.ToLower(headSampleNote)) || strings.Count(output, "item") != 2 {
		t.Fatalf("small structured output = %q, want raw sample without footer", output)
	}

	large := runShell(context.Background(), jm, env, shellArgs{Command: "yes item | head -2000", BlockTimeoutMS: 5000})
	largeResult, err := marshalShellToolResult(large, shellToolResultDefaultMaxChars, 200, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if largeResult.IsError {
		t.Fatalf("large sample is_error = true")
	}
	largeOut, ok := largeResult.State.(shellToolResult)
	if !ok {
		t.Fatalf("large state type = %T, want shellToolResult", largeResult.State)
	}
	if largeOut.Status != string(jobstore.StatusCompleted) || largeOut.Reason == nil || *largeOut.Reason != headSampleReason || largeOut.ExitCode == nil || *largeOut.ExitCode != 141 {
		t.Fatalf("large state = %s/%v/%v, want completed/%s/141", largeOut.Status, largeOut.Reason, largeOut.ExitCode, headSampleReason)
	}
	if largeOut.JobID == "" {
		t.Fatalf("large sample was not retained as a durable job")
	}
	if !strings.Contains(largeResult.Output, "exit 141") {
		t.Fatalf("large footer lost raw exit: %q", largeResult.Output)
	}
	if strings.Count(strings.ToLower(largeResult.Output), strings.ToLower(headSampleNote)) != 1 {
		t.Fatalf("large output note count != 1: %q", largeResult.Output)
	}
	largeStructured, ok := largeResult.StructuredValue.(map[string]any)
	if !ok {
		t.Fatalf("large structured type = %T, want map[string]any", largeResult.StructuredValue)
	}
	if largeStructured["status"] != string(jobstore.StatusCompleted) || largeStructured["exit_code"] != 141 || largeStructured["reason"] != headSampleReason {
		t.Fatalf("large structured = %#v, want completed/%s/141", largeStructured, headSampleReason)
	}
	if output, _ := largeStructured["output"].(string); strings.Contains(strings.ToLower(output), strings.ToLower(headSampleNote)) {
		t.Fatalf("large structured output carries footer text")
	}
}

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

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
	case <-time.After(2 * time.Second):
		t.Fatal("grep_files did not reach ExecutionEnvironment.Grep")
	}

	select {
	case result := <-done:
		if !result.IsError || !strings.Contains(result.FullOutput, context.Canceled.Error()) {
			t.Fatalf("grep_files cancellation result = %+v, want context.Canceled error", result)
		}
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
	var got shelltool.DetachedState
	if err := json.Unmarshal(toolResultJSON(res), &got); err != nil {
		t.Fatalf("unmarshal detached shell state: %v (output: %s)", err, res.Output)
	}
	want := shelltool.DetachedState{Type: "shell", Mode: "detached", Status: "started", PID: 4242}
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
	if jobs := s.jobManager.Listing().List(jobview.Filter{}); len(jobs) != 0 {
		t.Fatalf("detached shell created jobs: %+v", jobs)
	}
	events, err := s.jobManager.Store().LoadEvents()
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
		_, _ = s.jobManager.Stop(out.JobID)
		waitForShellDone(t, s.jobManager, out.JobID)
	})

	jobs := s.jobManager.Listing().List(jobview.Filter{})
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
		_, _ = s.jobManager.Stop(out.JobID)
		waitForShellDone(t, s.jobManager, out.JobID)
	})

	jobs := s.jobManager.Listing().List(jobview.Filter{})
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
		_, _ = s.jobManager.Stop(out.JobID)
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
	notifications := make(chan delivery.JobNotification, 1)
	s.jobManager.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) { notifications <- n }
	}})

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

	var notification delivery.JobNotification
	select {
	case notification = <-notifications:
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
	var transcript transcriptview.MarkdownEnvelope
	if err := json.Unmarshal(toolResultJSON(readRes), &transcript); err != nil {
		t.Fatalf("unmarshal read_transcript: %v (output: %s)", err, readRes.Output)
	}
	if !strings.Contains(transcript.Content, "done") {
		t.Fatalf("transcript content = %q, want unterminated shell output", transcript.Content)
	}
}

func TestBufferedShellHonorsMaxRuntime(t *testing.T) {
	t.Parallel()
	env := &bufferedShellEnv{}
	out, err := runBufferedShell(context.Background(), env, nil, shelltool.Request{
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
			limit:           schema.ToolOutputLimit{MaxChars: 800, Strategy: schema.TruncHeadTail},
			args:            idleShellJSON(""),
		},
		{
			name:             "one_shot_preview_min_char_limit",
			turnEndsProcess:  true,
			resultToolName:   "reply_parent",
			limit:            schema.ToolOutputLimit{MaxChars: 800, Strategy: schema.TruncHeadTail},
			args:             json.RawMessage(`{"command":"printf '%0600d\\n' 1; ` + idleShellCommand + `"}`),
			wantPreviewBytes: 600,
		},
		{
			name:             "one_shot_retention_overflow_min_char_limit",
			turnEndsProcess:  true,
			limit:            schema.ToolOutputLimit{MaxChars: 800, Strategy: schema.TruncHeadTail},
			args:             json.RawMessage(`{"command":"printf '%0600d\\n' 1; ` + idleShellCommand + `"}`),
			wantPreviewBytes: 600,
			outputCapBytes:   256,
		},
		{
			name:             "persistent_preview_min_char_limit",
			limit:            schema.ToolOutputLimit{MaxChars: 800, Strategy: schema.TruncHeadTail},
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
			s.jobManager.SetTestHooks(jobmgr.TestHooks{Clock: clk})
			if tc.outputCapBytes > 0 {
				capBytes := tc.outputCapBytes
				s.jobManager.SetTestHooks(jobmgr.TestHooks{CreateOutput: func(path string, _ int64) (*jobstore.OutputStore, error) {
					return jobstore.CreateOutputNoSync(path, capBytes)
				}})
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
					for _, run := range s.jobManager.TestSnapshot().Runs {
						if run.Output.Len() >= tc.wantPreviewBytes {
							if tc.outputCapBytes > 0 && run.Output.RetainedStart() <= 0 {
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
				_, _ = s.jobManager.Stop(out.JobID)
				waitForShellDone(t, s.jobManager, out.JobID)
			})
			if tc.wantPreviewBytes > 0 && res.Truncated {
				t.Fatalf("promoted shell result tripped registry truncation instead of reserving space for reminder and footer: %q", res.Output)
			}
			if tc.outputCapBytes > 0 {
				if gotRunes := len([]rune(res.Output)); gotRunes > 800 {
					t.Fatalf("promoted retention-overflow result = %d runes, want <= %d: %q", gotRunes, 800, res.Output)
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

type closeOrderCleanupEnv struct {
	*execenv.LocalExecutionEnvironment
	mu                  sync.Mutex
	startedCount        int
	signaledCount       int
	settledCount        int
	cleanedCount        int
	cleanedBeforeSettle bool
	terminators         []func(int)
}

func newCloseOrderCleanupEnv(dir string) *closeOrderCleanupEnv {
	return &closeOrderCleanupEnv{
		LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(dir),
	}
}

func (e *closeOrderCleanupEnv) StreamCommand(_ context.Context, _, _ string, _ map[string]string, _ io.Writer) (*execenv.StreamHandle, error) {
	exitCh := make(chan int, 1)
	var once sync.Once
	finish := func(code int) { once.Do(func() { exitCh <- code }) }

	e.mu.Lock()
	e.startedCount++
	e.terminators = append(e.terminators, finish)
	e.mu.Unlock()

	return &execenv.StreamHandle{
		Wait: func() (int, error) {
			code := <-exitCh
			e.mu.Lock()
			e.settledCount++
			e.mu.Unlock()
			return code, nil
		},
		Signal: func() {
			e.mu.Lock()
			e.signaledCount++
			e.mu.Unlock()
			finish(0)
		},
	}, nil
}

func (e *closeOrderCleanupEnv) Cleanup() {
	e.mu.Lock()
	e.cleanedCount++
	if e.signaledCount < e.startedCount || e.settledCount < e.startedCount {
		e.cleanedBeforeSettle = true
	}
	terminators := slices.Clone(e.terminators)
	e.mu.Unlock()
	for _, fn := range terminators {
		fn(137)
	}
	e.LocalExecutionEnvironment.Cleanup()
}

func (e *closeOrderCleanupEnv) assertCleanedAfterJobsSettled(t *testing.T, wantJobs int) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.startedCount != wantJobs || e.signaledCount != wantJobs || e.settledCount != wantJobs {
		t.Fatalf("close-order shell counts: started=%d signaled=%d settled=%d, want %d each",
			e.startedCount, e.signaledCount, e.settledCount, wantJobs)
	}
	if e.cleanedCount == 0 {
		t.Fatal("env.Cleanup was never called during session close")
	}
	if e.cleanedBeforeSettle {
		t.Fatal("env.Cleanup ran before the job manager signaled and settled running background shells")
	}
}

func TestSessionCloseMarksBackgroundShellCancelledBeforeEnvCleanup(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	env := newCloseOrderCleanupEnv(t.TempDir())
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	s, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), env, SessionConfig{StateDir: stateDir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	s.jobManager.SetTestHooks(jobmgr.TestHooks{Clock: agenttest.NewFakeClock()})
	t.Cleanup(func() { s.Close() })
	sessionID := s.ID()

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
	env.assertCleanedAfterJobsSettled(t, 1)

	st, err := jobstore.OpenNoSync(filepath.Join(jobmgr.JobsDir(stateDir, sessionID), "jobs.jsonl"))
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
	env := newCloseOrderCleanupEnv(workDir)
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
	child.jobManager.SetTestHooks(jobmgr.TestHooks{Clock: agenttest.NewFakeClock()})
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
	env.assertCleanedAfterJobsSettled(t, 1)

	st, err := jobstore.OpenNoSync(filepath.Join(jobmgr.JobsDir(stateDir, childID), "jobs.jsonl"))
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
	case <-time.After(30 * time.Second):
		t.Fatal("child session did not close within timeout")
	}
	release()

	select {
	case <-parentCloseDone:
	case <-time.After(30 * time.Second):
		t.Fatal("parent close did not finish")
	}
	select {
	case <-childDone:
	case <-time.After(30 * time.Second):
		t.Fatal("child turn did not finish")
	}

	st, err := jobstore.OpenNoSync(filepath.Join(jobmgr.JobsDir(stateDir, childID), "jobs.jsonl"))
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
	name := toolcatalog.ProviderName("shell", s.profile.ToolNameMap())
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
		var out shelltool.DetachedState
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
		interactive := &toolDeps{cmdTimeouts: func() (int, int) { return job.DefaultBlockTimeoutMS, job.MaxBlockTimeoutMS }}
		oneShot := &toolDeps{turnEndsProcess: true, cmdTimeouts: func() (int, int) { return job.DefaultBlockTimeoutMS, job.MaxBlockTimeoutMS }}
		oneShotCustomDef := &toolDeps{turnEndsProcess: true, cmdTimeouts: func() (int, int) { return 30_000, job.MaxBlockTimeoutMS }}

		if got := applyShellTimeoutPolicy(interactive, shelltool.Request{Mode: shelltool.Foreground}); got.BlockTimeoutMS != job.DefaultBlockTimeoutMS {
			t.Fatalf("interactive foreground BlockTimeoutMS = %d, want %d", got.BlockTimeoutMS, job.DefaultBlockTimeoutMS)
		}
		if got := applyShellTimeoutPolicy(oneShot, shelltool.Request{Mode: shelltool.Foreground}); got.BlockTimeoutMS != job.DefaultBlockTimeoutMS {
			t.Fatalf("one-shot foreground BlockTimeoutMS = %d, want %d", got.BlockTimeoutMS, job.DefaultBlockTimeoutMS)
		}
		if got := applyShellTimeoutPolicy(oneShot, shelltool.Request{Mode: shelltool.Foreground, BlockTimeoutMS: 45_000}); got.BlockTimeoutMS != 45_000 {
			t.Fatalf("one-shot explicit BlockTimeoutMS = %d, want 45000", got.BlockTimeoutMS)
		}
		if got := applyShellTimeoutPolicy(oneShot, shelltool.Request{Mode: shelltool.Background}); got.BlockTimeoutMS != job.DefaultBlockTimeoutMS {
			t.Fatalf("one-shot background BlockTimeoutMS = %d, want %d", got.BlockTimeoutMS, job.DefaultBlockTimeoutMS)
		}
		if got := applyShellTimeoutPolicy(oneShotCustomDef, shelltool.Request{Mode: shelltool.Foreground}); got.BlockTimeoutMS != 30_000 {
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
			{name: "interactive", turnEndsProcess: false, want: job.DefaultBlockTimeoutMS},
			{name: "one-shot", turnEndsProcess: true, want: job.DefaultBlockTimeoutMS},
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

// s1cov_instantExitExecutor completes synchronously so the foreground runShell
// path settles through the returned settle closure.
type s1cov_instantExitExecutor struct{}

func (s1cov_instantExitExecutor) StreamCommand(_ context.Context, _ string, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	_, _ = out.Write([]byte("done output\n"))
	return &execenv.StreamHandle{
		Wait:   func() (int, error) { return 0, nil },
		Signal: func() {},
	}, nil
}

// A closing job manager can't stand up the delayed shell, so runShell fails to
// start.
func TestS1Cov_runShell_ClosingFailsToStart(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.TestSetClosing(true)
	res := runShell(context.Background(), jm, s1cov_instantExitExecutor{}, shelltool.Request{Command: "x", BlockTimeoutMS: 5000})
	if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" {
		t.Fatalf("res = %+v, want failed/start_failed", res)
	}
}

// The foreground settle closure discards the job when its deferred durable start
// commit fails.
func TestS1Cov_runShell_SettleCommitFailureDiscards(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res := runShell(context.Background(), jm, s1cov_instantExitExecutor{}, shelltool.Request{Command: "x", BlockTimeoutMS: 5000})
	if res.Settle == nil {
		t.Fatalf("foreground completion must return a settle closure; res = %+v", res)
	}
	// The deferred start-event commit fails: settle keeps=true → commit error →
	// discard → empty job id.
	failAppendN(jm, jobstore.EventJobStarted, 1)
	if id := res.Settle(true); id != "" {
		t.Fatalf("settle after commit failure = %q, want empty", id)
	}
}

// The foreground settle closure still returns the job id when the terminal write
// fails, handing the retry to a durable finalize goroutine.
func TestS1Cov_runShell_SettleFinalizeFailureRetries(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res := runShell(context.Background(), jm, s1cov_instantExitExecutor{}, shelltool.Request{Command: "x", BlockTimeoutMS: 5000})
	if res.Settle == nil {
		t.Fatalf("foreground completion must return a settle closure; res = %+v", res)
	}
	// Commit (start event) succeeds; the terminal finalize append fails once, so
	// settle spawns the durable retry and still reports the kept job id.
	failAppendN(jm, jobstore.EventJobFinished, 1)
	id := res.Settle(true)
	if id == "" {
		t.Fatal("settle after finalize failure must still report the kept job id")
	}
	// Let the durable-retry goroutine reach quiescence on the healed seam.
	waitForShellDone(t, jm, id)
}

// TestW2Conc_RunShellForegroundBlockTimeoutCommitFails pins the foreground
// block-timeout promotion arm where committing the delayed job to durable
// background fails: the block timer fires while the process is still running
// (no runtime timeout), commitDelayedShell's durable EventJobStarted append is
// injected to fail, and runShell must signal the process and return
// failed/start_failed. Virtual time (jm.Clock() FakeClock) fires the block timer
// deterministically while the real subprocess stays alive.
func TestW2Conc_RunShellForegroundBlockTimeoutCommitFails(t *testing.T) {
	t.Parallel()
	jm, se := newShellTestRig(t)
	clk := agenttest.NewFakeClock()
	jm.SetTestHooks(jobmgr.TestHooks{Clock: clk})

	// Fail the first durable EventJobStarted append; for a foreground delayed
	// shell that first append happens inside commitDelayedShell.
	failAppendN(jm, jobstore.EventJobStarted, 1)

	resCh := make(chan shelltool.Result, 1)
	go func() {
		resCh <- runShell(context.Background(), jm, se, shelltool.Request{
			Command:        "sleep 30",
			BlockTimeoutMS: 1000,
		})
	}()

	clk.BlockUntil(1) // block timer armed
	clk.Advance(time.Second)

	select {
	case res := <-resCh:
		if res.Status != string(jobstore.StatusFailed) || res.Reason != "start_failed" {
			t.Fatalf("res = %+v, want failed/start_failed on commit failure", res)
		}
		if res.JobID != "" || res.RunningInBackground {
			t.Fatalf("res = %+v, want no durable/background job on commit failure", res)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("runShell did not return after the block timer fired")
	}
}

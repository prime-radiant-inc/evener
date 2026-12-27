package doctor

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

func TestTranscriptHealthPairsToolResultsOnce(t *testing.T) {
	base, sid := countFixture(t)

	originalPairs := pairToolResultsFor
	pairs := 0
	pairToolResultsFor = func(entries []transcript.Entry) map[toolCallPosition]pairedToolResult {
		pairs++
		return originalPairs(entries)
	}
	t.Cleanup(func() { pairToolResultsFor = originalPairs })

	if _, err := TranscriptHealth(t.Context(), base, sid); err != nil {
		t.Fatal(err)
	}
	if pairs != 1 {
		t.Fatalf("tool-call/result pairings = %d, want 1 per health check", pairs)
	}
}

func TestTranscriptHealth_CodeNestedCallsStaySeparateFromProviderCalls(t *testing.T) {
	t.Parallel()

	runCall := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		healthToolCall("c_run", "run_code", `{"code":"return 1"}`),
	}})
	runRes := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		healthToolResult("c_run", "run_code", "ok", false),
	}})
	runRes.CodeCalls = schema.NewCodeCalls([]schema.CodeCallEvidence{{
		OuterCallID:   "c_run",
		ResultOrdinal: 0,
		ToolCalls: []schema.CodeToolCallRecord{
			{CallID: "in_1", Tool: "read_file", OK: true},
			{CallID: "in_2", Tool: "read_file", OK: true},
			{CallID: "in_3", Tool: "grep_search", OK: true},
		},
		LLMCalls: []schema.CodeLLMCallRecord{{QueryID: "q_1"}},
	}})
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("go")}}),
		runCall,
		runRes,
		// A compaction fold copy of the result must not double-count its
		// nested calls, matching how provider ToolCalls are counted.
		foldCopy(runRes, 2),
	}

	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeRichSession(t, bucket, sidA, turns, nil, schema.SessionMeta{})

	h, err := TranscriptHealth(context.Background(), base, sidA)
	if err != nil {
		t.Fatalf("TranscriptHealth: %v", err)
	}
	if h.ToolCalls["run_code"] != 1 {
		t.Errorf("ToolCalls[run_code] = %d, want 1 provider call", h.ToolCalls["run_code"])
	}
	if h.ToolCalls["read_file"] != 0 {
		t.Errorf("ToolCalls[read_file] = %d, nested calls must not inflate provider counts", h.ToolCalls["read_file"])
	}
	if h.CodeNestedToolCalls["read_file"] != 2 {
		t.Errorf("CodeNestedToolCalls[read_file] = %d, want 2", h.CodeNestedToolCalls["read_file"])
	}
	if h.CodeNestedToolCalls["grep"] != 1 {
		t.Errorf("CodeNestedToolCalls[grep] = %d, want 1", h.CodeNestedToolCalls["grep"])
	}
	if h.CodeNestedLLMCalls != 1 {
		t.Errorf("CodeNestedLLMCalls = %d, want 1", h.CodeNestedLLMCalls)
	}
}

// healthToolCall and healthToolResult build tool call/result parts with an
// explicit, caller-chosen id — unlike transcript_test.go's toolCall/
// toolResult (which derive a fixed "tc-"+name id), a health fixture needs
// several distinct calls to the SAME tool (the identical-run scenario), so
// every occurrence needs its own id to pair correctly with its result.
func healthToolCall(id, name, args string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
		ID: id, Name: name, Arguments: json.RawMessage(args)}}
}

func healthToolResult(id, name string, content any, isError bool) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
		ToolCallID: id, Name: name, Content: content, IsError: isError}}
}

func steeringTurn(text, kind string) schema.Turn {
	t := schema.NewTurn(schema.TurnSteering, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText(text)}})
	t.SteeringKind = kind
	return t
}

// healthFixtureTurns builds one session's turns exercising every
// TranscriptHealth metric in a single pass:
//   - tool_calls / tool_errors by class: read_file (success), shell (denied
//     x4 identical + timeout x1), grep (success x2 identical, shorter run),
//     some_tool (schema-rejection, other).
//   - longest_identical_run: 4 identical failing "shell" calls (same
//     args/signature) — longer than grep's 2-call identical successful run.
//   - truncation_warnings: one read_file result carrying the registry's
//     truncation banner.
//   - steering: one loop-detected steering turn (mid-session, BEFORE the
//     final end_turn=true communicate — must not count toward
//     stale_notifications/user_corrections) and one notification steering
//     turn AFTER it (stale).
//   - stale_notifications / user_corrections: the notification steering turn
//     and a plain USER_INPUT turn, both after the final end_turn=true
//     communicate call.
func healthFixtureTurns() []schema.Turn {
	return []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("please help")}}),

		// read_file: one clean success.
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c1", "read_file", `{"path":"a"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c1", "read_file", "file a contents", false),
		}}),

		// shell: 4 identical failing calls (same args -> same signature),
		// the longest identical run in the fixture, all "denied" class.
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c2", "shell", `{"cmd":"cat /root/secret"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c2", "shell", "permission denied: /root/secret", true),
		}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c3", "shell", `{"cmd":"cat /root/secret"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c3", "shell", "permission denied: /root/secret", true),
		}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c4", "shell", `{"cmd":"cat /root/secret"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c4", "shell", "permission denied: /root/secret", true),
		}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c5", "shell", `{"cmd":"cat /root/secret"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c5", "shell", "permission denied: /root/secret", true),
		}}),

		// the runtime's own loop-detected steering, mid-session — before the
		// final end_turn=true communicate.
		steeringTurn("you've repeated this tool call; try something else", events.SteeringKindLoopDetected),

		// shell: one more call, different args, times out (a distinct
		// signature so it does not extend the identical run above).
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c10", "shell", `{"cmd":"long-process"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c10", "shell", "command timed out after 30000ms", true),
		}}),

		// grep: 2 identical successful calls — a shorter identical run than
		// shell's failing 4, and not an error run at all.
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c6", "grep", `{"q":"TODO"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c6", "grep", "no matches", false),
		}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c7", "grep", `{"q":"TODO"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c7", "grep", "no matches", false),
		}}),

		// read_file: a truncated result (not an error).
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c8", "read_file", `{"path":"huge.log"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c8", "read_file",
				"[WARNING: Tool output was truncated. First 100 characters were removed. The full output is available in the event stream.]\n\nrest of file", false),
		}}),

		// some_tool: a schema-rejection error and an unclassified ("other") error.
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c9", "some_tool", `{"bad":true}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c9", "some_tool", "tool args schema validation failed: bad is not allowed", true),
		}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c11", "some_tool", `{"weird":true}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c11", "some_tool", "boom, unexpected failure", true),
		}}),

		// the final end_turn=true communicate — everything after this line is
		// "post-done" activity.
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			communicateCall(true, ""),
		}}),

		// stale: a notification steering turn delivered after the session
		// already declared itself done.
		steeringTurn("job_42 finished", events.SteeringKindNotification),
		// a post-done user message: the session kept going after end_turn=true.
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("wait, actually...")}}),
	}
}

// healthFixtureJobsEvents builds a run_timeout job with zero output bytes
// (the 2026-07-31 diagnosis shape) alongside a completed job with real
// output, so ZeroOutputTerminal and ByTerminalReason must each pick out only
// the timeout job.
func healthFixtureJobsEvents() []jobstore.Event {
	exitTimeout, exitOK := -1, 0
	return []jobstore.Event{
		{Kind: jobstore.EventJobStarted, JobID: "job_health_timeout", Type: jobstore.JobShell, Command: "npm run dev",
			OwnerSessionID: sidA, VisibleToSession: sidA, StartedAt: &jobStartedAt},
		{Kind: jobstore.EventJobFinished, JobID: "job_health_timeout", Status: jobstore.StatusStopped, Reason: "run_timeout",
			ExitCode: &exitTimeout, EndedAt: &jobEndedAt, OutputBytes: 0},

		{Kind: jobstore.EventJobStarted, JobID: "job_health_ok", Type: jobstore.JobShell, Command: "make test",
			OwnerSessionID: sidA, VisibleToSession: sidA, StartedAt: &jobStartedAt},
		{Kind: jobstore.EventJobFinished, JobID: "job_health_ok", Status: jobstore.StatusCompleted,
			ExitCode: &exitOK, EndedAt: &jobEndedAt, OutputBytes: 4096},
	}
}

func healthFixture(t *testing.T) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid = sidA
	writeRichSession(t, bucket, sid, healthFixtureTurns(), nil, schema.SessionMeta{})
	jobsPath := filepath.Join(bucket, "sessions", sid, "jobs.jsonl")
	// jobstore.OpenNoSync does not create the per-session subdir, so lay down
	// the (possibly empty) jobs.jsonl first — mirroring
	// writeSessionsFixtureSession's convention in sessions_test.go.
	writeFile(t, jobsPath, "")
	writeJobsEvents(t, jobsPath, healthFixtureJobsEvents())
	return base, sid
}

// Not parallel: rows share one fixture built once.
func TestTranscriptHealth_Report(t *testing.T) {
	base, sid := healthFixture(t)
	h, err := TranscriptHealth(context.Background(), base, sid)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		check func(t *testing.T)
	}{
		{
			name: "tool calls and error classes",
			check: func(t *testing.T) {
				wantCalls := map[string]int{"read_file": 2, "shell": 5, "grep": 2, "some_tool": 2, "communicate": 1}
				for name, want := range wantCalls {
					if got := h.ToolCalls[name]; got != want {
						t.Errorf("ToolCalls[%q] = %d, want %d (all: %+v)", name, got, want, h.ToolCalls)
					}
				}

				shellErrs := h.ToolErrors["shell"]
				if shellErrs["denied"] != 4 {
					t.Errorf("shell denied errors = %d, want 4: %+v", shellErrs["denied"], shellErrs)
				}
				if shellErrs["timeout"] != 1 {
					t.Errorf("shell timeout errors = %d, want 1: %+v", shellErrs["timeout"], shellErrs)
				}

				someErrs := h.ToolErrors["some_tool"]
				if someErrs["schema-rejection"] != 1 {
					t.Errorf("some_tool schema-rejection errors = %d, want 1: %+v", someErrs["schema-rejection"], someErrs)
				}
				if someErrs["other"] != 1 {
					t.Errorf("some_tool other errors = %d, want 1: %+v", someErrs["other"], someErrs)
				}

				if _, ok := h.ToolErrors["read_file"]; ok {
					t.Errorf("read_file should have no errors, got: %+v", h.ToolErrors["read_file"])
				}
			},
		},
		{
			name: "longest identical run",
			check: func(t *testing.T) {
				run := h.LongestIdenticalRun
				if run.Tool != "shell" {
					t.Errorf("LongestIdenticalRun.Tool = %q, want shell", run.Tool)
				}
				if run.Length != 4 {
					t.Errorf("LongestIdenticalRun.Length = %d, want 4", run.Length)
				}
				if !run.AllErrors {
					t.Error("LongestIdenticalRun.AllErrors = false, want true (all 4 shell calls errored)")
				}
			},
		},
		{
			name: "truncation warnings",
			check: func(t *testing.T) {
				if h.TruncationWarnings != 1 {
					t.Errorf("TruncationWarnings = %d, want 1", h.TruncationWarnings)
				}
			},
		},
		{
			name: "steering by kind",
			check: func(t *testing.T) {
				if h.Steering[events.SteeringKindLoopDetected] != 1 {
					t.Errorf("Steering[loop-detected] = %d, want 1: %+v", h.Steering[events.SteeringKindLoopDetected], h.Steering)
				}
				if h.Steering[events.SteeringKindNotification] != 1 {
					t.Errorf("Steering[notification] = %d, want 1: %+v", h.Steering[events.SteeringKindNotification], h.Steering)
				}
			},
		},
		{
			name: "jobs",
			check: func(t *testing.T) {
				if h.Jobs.ByTerminalReason["run_timeout"] != 1 {
					t.Errorf("Jobs.ByTerminalReason[run_timeout] = %d, want 1: %+v", h.Jobs.ByTerminalReason["run_timeout"], h.Jobs.ByTerminalReason)
				}
				if h.Jobs.ZeroOutputTerminal != 1 {
					t.Errorf("Jobs.ZeroOutputTerminal = %d, want 1 (only the run_timeout job has zero output)", h.Jobs.ZeroOutputTerminal)
				}
			},
		},
		{
			name: "stale notifications and user corrections",
			check: func(t *testing.T) {
				if h.StaleNotifications != 1 {
					t.Errorf("StaleNotifications = %d, want 1", h.StaleNotifications)
				}
				// user_corrections is the proxy count: the stale notification steering
				// turn AND the post-done USER_INPUT turn, both after the final
				// end_turn=true communicate. The mid-session loop-detected steering turn
				// (before the final communicate) must NOT count.
				if h.UserCorrections != 2 {
					t.Errorf("UserCorrections = %d, want 2", h.UserCorrections)
				}
			},
		},
		{
			name: "JSON fields",
			check: func(t *testing.T) {
				b, err := json.Marshal(h)
				if err != nil {
					t.Fatal(err)
				}
				var m map[string]any
				if err := json.Unmarshal(b, &m); err != nil {
					t.Fatal(err)
				}
				for _, key := range []string{
					"session_id", "tool_calls", "tool_errors", "longest_identical_run",
					"truncation_warnings", "steering", "jobs", "stale_notifications", "user_corrections",
					"assistant_fabrications",
				} {
					if _, ok := m[key]; !ok {
						t.Errorf("HealthResult JSON missing field %q: %s", key, string(b))
					}
				}
			},
		},
		{
			name: "compact table render",
			check: func(t *testing.T) {
				out := RenderHealth(h)
				for _, want := range []string{
					sid, "shell", "denied=4", "timeout=1", "longest_identical_run: tool=shell length=4 all_errors=true",
					"truncation_warnings: 1", "loop-detected=1", "notification=1",
					"run_timeout=1", "zero_output_terminal=1", "stale_notifications: 1", "user_corrections (proxy): 2",
					"assistant_fabrications: 0 (-)",
				} {
					if !strings.Contains(out, want) {
						t.Errorf("rendered health missing %q:\n%s", want, out)
					}
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t)
		})
	}
}

func TestTranscriptHealth_ToolCallsAndErrorClasses(t *testing.T) {
	base, sid := healthFixture(t)
	h, err := TranscriptHealth(context.Background(), base, sid)
	if err != nil {
		t.Fatal(err)
	}
	wantCalls := map[string]int{"read_file": 2, "shell": 5, "grep": 2, "some_tool": 2, "communicate": 1}
	for name, want := range wantCalls {
		if got := h.ToolCalls[name]; got != want {
			t.Errorf("ToolCalls[%q] = %d, want %d (all: %+v)", name, got, want, h.ToolCalls)
		}
	}

	shellErrs := h.ToolErrors["shell"]
	if shellErrs["denied"] != 4 {
		t.Errorf("shell denied errors = %d, want 4: %+v", shellErrs["denied"], shellErrs)
	}
	if shellErrs["timeout"] != 1 {
		t.Errorf("shell timeout errors = %d, want 1: %+v", shellErrs["timeout"], shellErrs)
	}

	someErrs := h.ToolErrors["some_tool"]
	if someErrs["schema-rejection"] != 1 {
		t.Errorf("some_tool schema-rejection errors = %d, want 1: %+v", someErrs["schema-rejection"], someErrs)
	}
	if someErrs["other"] != 1 {
		t.Errorf("some_tool other errors = %d, want 1: %+v", someErrs["other"], someErrs)
	}

	if _, ok := h.ToolErrors["read_file"]; ok {
		t.Errorf("read_file should have no errors, got: %+v", h.ToolErrors["read_file"])
	}
}

func TestTranscriptHealth_LongestIdenticalRun(t *testing.T) {
	base, sid := healthFixture(t)
	h, err := TranscriptHealth(context.Background(), base, sid)
	if err != nil {
		t.Fatal(err)
	}
	run := h.LongestIdenticalRun
	if run.Tool != "shell" {
		t.Errorf("LongestIdenticalRun.Tool = %q, want shell", run.Tool)
	}
	if run.Length != 4 {
		t.Errorf("LongestIdenticalRun.Length = %d, want 4", run.Length)
	}
	if !run.AllErrors {
		t.Error("LongestIdenticalRun.AllErrors = false, want true (all 4 shell calls errored)")
	}
}

func TestTranscriptHealth_TruncationWarnings(t *testing.T) {
	base, sid := healthFixture(t)
	h, err := TranscriptHealth(context.Background(), base, sid)
	if err != nil {
		t.Fatal(err)
	}
	if h.TruncationWarnings != 1 {
		t.Errorf("TruncationWarnings = %d, want 1", h.TruncationWarnings)
	}
}

// registryTruncatedOutput runs one real tool.Registry dispatch whose output
// limit truncates a long body and returns the model-facing text the registry
// produced. Health's count must come from this text, not a copy of a marker
// held by the test, so a wording change on the registry side is visible here.
func registryTruncatedOutput(t *testing.T, limit schema.ToolOutputLimit) string {
	t.Helper()
	reg := tool.NewRegistry()
	err := reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: "big_output", Description: "emits a long body for truncation tests"},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return tool.TextResult{Output: strings.Repeat("line of body\n", 400)}, nil
		},
		Limit: limit,
	})
	if err != nil {
		t.Fatalf("register big_output: %v", err)
	}
	res := reg.ExecuteCall(context.Background(), execenv.NewLocalExecutionEnvironment(t.TempDir()), llm.ToolCallData{
		ID: "tc-big", Name: "big_output", Arguments: json.RawMessage(`{}`),
	})
	if res.IsError || !res.Truncated {
		t.Fatalf("registry dispatch: IsError=%v Truncated=%v output=%q", res.IsError, res.Truncated, res.Output)
	}
	return res.Output
}

// healthSessionWithToolResult writes a one-call session whose single tool
// result carries content, and returns its state base and session id.
func healthSessionWithToolResult(t *testing.T, name, content string) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	sid = sidA
	writeRichSession(t, stateHomeBucket(base, hash1), sid, []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c1", name, `{}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c1", name, content, false),
		}}),
	}, nil, schema.SessionMeta{})
	return base, sid
}

// TestTranscriptHealth_CountsRealRegistryTruncation covers every current
// registry truncation shape: tail, head/tail and line-limit cuts. Each output
// is produced by a real Registry dispatch, so the doctor's count is pinned to
// the text the registry emits.
func TestTranscriptHealth_CountsRealRegistryTruncation(t *testing.T) {
	cases := []struct {
		name  string
		limit schema.ToolOutputLimit
	}{
		{"tail_chars", schema.ToolOutputLimit{MaxChars: 200, Strategy: schema.TruncTail}},
		{"head_tail_chars", schema.ToolOutputLimit{MaxChars: 200, Strategy: schema.TruncHeadTail}},
		{"head_tail_lines", schema.ToolOutputLimit{MaxChars: 100_000, MaxLines: 10, Strategy: schema.TruncHeadTail}},
		{"head_count_lines", schema.ToolOutputLimit{MaxChars: 20_000, MaxLines: 10, Strategy: schema.TruncHeadCount}},
		{"head_count_chars", schema.ToolOutputLimit{MaxChars: 200, MaxLines: 20, Strategy: schema.TruncHeadCount}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			output := registryTruncatedOutput(t, tc.limit)
			base, sid := healthSessionWithToolResult(t, "big_output", output)
			h, err := TranscriptHealth(context.Background(), base, sid)
			if err != nil {
				t.Fatalf("TranscriptHealth: %v", err)
			}
			if h.TruncationWarnings != 1 {
				t.Errorf("TruncationWarnings = %d, want 1; registry output was %q", h.TruncationWarnings, output)
			}
		})
	}
}

// TestTranscriptHealth_UntruncatedToolResultIsNotCounted is the negative
// case: an ordinary result, and apply_patch's own compacted-diff note (not a
// registry output-limit truncation), must not count.
func TestTranscriptHealth_UntruncatedToolResultIsNotCounted(t *testing.T) {
	for _, content := range []string{"file a contents", "  ... 3 more lines omitted\n"} {
		base, sid := healthSessionWithToolResult(t, "read_file", content)
		h, err := TranscriptHealth(context.Background(), base, sid)
		if err != nil {
			t.Fatalf("TranscriptHealth: %v", err)
		}
		if h.TruncationWarnings != 0 {
			t.Errorf("TruncationWarnings = %d, want 0 for %q", h.TruncationWarnings, content)
		}
	}
}

func TestTranscriptHealth_SteeringByKind(t *testing.T) {
	base, sid := healthFixture(t)
	h, err := TranscriptHealth(context.Background(), base, sid)
	if err != nil {
		t.Fatal(err)
	}
	if h.Steering[events.SteeringKindLoopDetected] != 1 {
		t.Errorf("Steering[loop-detected] = %d, want 1: %+v", h.Steering[events.SteeringKindLoopDetected], h.Steering)
	}
	if h.Steering[events.SteeringKindNotification] != 1 {
		t.Errorf("Steering[notification] = %d, want 1: %+v", h.Steering[events.SteeringKindNotification], h.Steering)
	}
}

func TestTranscriptHealth_Jobs(t *testing.T) {
	base, sid := healthFixture(t)
	h, err := TranscriptHealth(context.Background(), base, sid)
	if err != nil {
		t.Fatal(err)
	}
	if h.Jobs.ByTerminalReason["run_timeout"] != 1 {
		t.Errorf("Jobs.ByTerminalReason[run_timeout] = %d, want 1: %+v", h.Jobs.ByTerminalReason["run_timeout"], h.Jobs.ByTerminalReason)
	}
	if h.Jobs.ZeroOutputTerminal != 1 {
		t.Errorf("Jobs.ZeroOutputTerminal = %d, want 1 (only the run_timeout job has zero output)", h.Jobs.ZeroOutputTerminal)
	}
}

func TestTranscriptHealth_StaleNotificationsAndUserCorrections(t *testing.T) {
	base, sid := healthFixture(t)
	h, err := TranscriptHealth(context.Background(), base, sid)
	if err != nil {
		t.Fatal(err)
	}
	if h.StaleNotifications != 1 {
		t.Errorf("StaleNotifications = %d, want 1", h.StaleNotifications)
	}
	// user_corrections is the proxy count: the stale notification steering
	// turn AND the post-done USER_INPUT turn, both after the final
	// end_turn=true communicate. The mid-session loop-detected steering turn
	// (before the final communicate) must NOT count.
	if h.UserCorrections != 2 {
		t.Errorf("UserCorrections = %d, want 2", h.UserCorrections)
	}
}

func TestTranscriptHealth_JSONFields(t *testing.T) {
	base, sid := healthFixture(t)
	h, err := TranscriptHealth(context.Background(), base, sid)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{
		"session_id", "tool_calls", "tool_errors", "longest_identical_run",
		"truncation_warnings", "steering", "jobs", "stale_notifications", "user_corrections",
		"assistant_fabrications",
	} {
		if _, ok := m[key]; !ok {
			t.Errorf("HealthResult JSON missing field %q: %s", key, string(b))
		}
	}
}

func TestRenderHealth_CompactTable(t *testing.T) {
	base, sid := healthFixture(t)
	h, err := TranscriptHealth(context.Background(), base, sid)
	if err != nil {
		t.Fatal(err)
	}
	out := RenderHealth(h)
	for _, want := range []string{
		sid, "shell", "denied=4", "timeout=1", "longest_identical_run: tool=shell length=4 all_errors=true",
		"truncation_warnings: 1", "loop-detected=1", "notification=1",
		"run_timeout=1", "zero_output_terminal=1", "stale_notifications: 1", "user_corrections (proxy): 2",
		"assistant_fabrications: 0 (-)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered health missing %q:\n%s", want, out)
		}
	}
}

func TestTranscriptHealth_AssistantFabrications(t *testing.T) {
	t.Parallel()

	// 1. Clean + fenced-code discussion reports 0 and nil map.
	fencedTurns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("explain tags")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("In fenced code:\n```xml\n<delegate-notification delegate_id=\"dlg_1\">ok</delegate-notification>\n<｜DSML｜ parameter name=\"x\">\n```\nInline `<job-notification>` too.")),
	}
	cleanBase, cleanSID := rejectedSignatureFixture(t, fencedTurns)
	cleanHealth, err := TranscriptHealth(context.Background(), cleanBase, cleanSID)
	if err != nil {
		t.Fatalf("TranscriptHealth(clean): %v", err)
	}
	if cleanHealth.AssistantFabrications != 0 || cleanHealth.AssistantFabricationsByKind != nil {
		t.Fatalf("clean health = (%d, %v), want (0, nil)", cleanHealth.AssistantFabrications, cleanHealth.AssistantFabricationsByKind)
	}
	if rendered := RenderHealth(cleanHealth); !strings.Contains(rendered, "assistant_fabrications: 0 (-)") {
		t.Fatalf("clean RenderHealth missing 0 (-):\n%s", rendered)
	}

	// 2. 1 multi-tag harness_envelope turn + 1 tool_markup turn + 1 compaction fold copy of the envelope turn -> total 2 (1 each).
	envelopeTurn := schema.NewTurn(schema.TurnAssistant, llm.Assistant("Status.\n\n<delegate-notification delegate_id=\"dlg_1\">merged</delegate-notification>\n[answers]\n1. [q] -> \"yes\""))
	markupTurn := schema.NewTurn(schema.TurnAssistant, llm.Assistant("Sending.\n<delegate_send>\n<｜DSML｜ parameter name=\"message\">hi"))
	fabTurns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("go")),
		envelopeTurn,
		markupTurn,
		schema.NewTurn(schema.TurnCheckpoint, llm.User("checkpoint")),
		foldCopy(envelopeTurn, 1),
	}
	fabBase, fabSID := rejectedSignatureFixture(t, fabTurns)
	fabHealth, err := TranscriptHealth(context.Background(), fabBase, fabSID)
	if err != nil {
		t.Fatalf("TranscriptHealth(fab): %v", err)
	}
	if fabHealth.AssistantFabrications != 2 ||
		fabHealth.AssistantFabricationsByKind[fabricationKindHarnessEnvelope] != 1 ||
		fabHealth.AssistantFabricationsByKind[fabricationKindToolMarkup] != 1 {
		t.Fatalf("fab health = (%d, %v), want (2, harness_envelope=1 tool_markup=1)", fabHealth.AssistantFabrications, fabHealth.AssistantFabricationsByKind)
	}
	if rendered := RenderHealth(fabHealth); !strings.Contains(rendered, "assistant_fabrications: 2 (harness_envelope=1 tool_markup=1)") {
		t.Fatalf("fab RenderHealth missing expected counts:\n%s", rendered)
	}
}

// TestTranscriptHealth_NoResultToolCall covers the healthy-empty shape: a
// session with no result-tool call at all has no "final end_turn=true" anchor,
// so stale_notifications/user_corrections must both read zero, not guess.
func TestTranscriptHealth_NoResultToolCall(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := sidB
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("hi")}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{assistantText("hello")}}),
		steeringTurn("a notification with no anchor", events.SteeringKindNotification),
	}
	writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{})
	jobsPath := filepath.Join(bucket, "sessions", sid, "jobs.jsonl")
	writeFile(t, jobsPath, "")

	h, err := TranscriptHealth(context.Background(), base, sid)
	if err != nil {
		t.Fatal(err)
	}
	if h.StaleNotifications != 0 {
		t.Errorf("StaleNotifications = %d, want 0 (no end_turn=true anchor)", h.StaleNotifications)
	}
	if h.UserCorrections != 0 {
		t.Errorf("UserCorrections = %d, want 0 (no end_turn=true anchor)", h.UserCorrections)
	}
	if h.LongestIdenticalRun.Length != 0 {
		t.Errorf("LongestIdenticalRun.Length = %d, want 0 (no tool calls)", h.LongestIdenticalRun.Length)
	}
}

func TestTranscriptHealth_UnreadableTranscriptIsLoudError(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeFile(t, filepath.Join(bucket, "sessions", sidA+".transcript.jsonl"), "not valid json\n")
	_, err := TranscriptHealth(context.Background(), base, sidA)
	if err == nil {
		t.Fatal("want error for unparseable transcript, got nil")
	}
}

// TestTranscriptHealth_RejectedCallsDistinctSignatures verifies that two
// rejected tool calls with DISTINCT raw (malformed) argument bytes produce
// DISTINCT signatures, so they do not collapse into one identical run. Before
// FU5, toolCallSignature hashed part.ToolCall.Arguments, which the durable
// transcript records as {} for every rejected call regardless of what the
// model actually sent — so two malformed calls with different raw bytes hashed
// identically and merged into a single identical run, hiding the real repeat
// shape. The fix mirrors doctor/transcript.go's SentArguments treatment
// (#2162): the signature must hash the model's raw bytes (SentArguments) when
// RawArguments is set, matching the runtime loop detector's own signature
// (session_tool_round.go, which hashes resp.ToolCalls() — the original raw
// args — not the persisted {} form).
func TestTranscriptHealth_RejectedCallsDistinctSignatures(t *testing.T) {
	t.Parallel()
	// Two distinct malformed argument bodies. Both reject to Arguments={} in
	// the durable transcript, but the model sent different bytes.
	const rawA = `{command: "ls", }`
	const rawB = `{command: "rm -rf /", }`
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("go")}}),
		// Two rejected calls with distinct raw bytes, each paired with an error
		// result. With the {} placeholder they would share a signature and form a
		// 2-call identical run; with the raw bytes they must be distinct, so the
		// longest identical run is length 1.
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			rejectedToolCallWithID("ra", "shell", rawA),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("ra", "shell", "arguments not valid JSON", true),
		}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			rejectedToolCallWithID("rb", "shell", rawB),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("rb", "shell", "arguments not valid JSON", true),
		}}),
	}
	base, sid := rejectedSignatureFixture(t, turns)
	h, err := TranscriptHealth(context.Background(), base, sid)
	if err != nil {
		t.Fatalf("TranscriptHealth: %v", err)
	}
	if h.LongestIdenticalRun.Length != 1 {
		t.Errorf("LongestIdenticalRun.Length = %d, want 1 (two distinct malformed calls must not collapse to one identical run); Tool=%q AllErrors=%v",
			h.LongestIdenticalRun.Length, h.LongestIdenticalRun.Tool, h.LongestIdenticalRun.AllErrors)
	}
}

// rejectedSignatureFixture writes a session's turns to a real transcript on
// disk and returns the state base and session id for TranscriptHealth.
func rejectedSignatureFixture(t *testing.T, turns []schema.Turn) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid = sidA
	writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{})
	return base, sid
}

func TestTranscriptHealth_SkipsCompactionFoldCopies(t *testing.T) {
	t.Parallel()

	t.Run("retained_tail_metrics", func(t *testing.T) {
		t.Parallel()
		truncatedBody := registryTruncatedOutput(t, schema.ToolOutputLimit{MaxChars: 100, Strategy: schema.TruncTail})
		readCall := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c1", "read_file", `{"path":"huge.log"}`),
		}})
		readRes := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c1", "read_file", truncatedBody, false),
		}})
		loopSteer := steeringTurn("loop warning", events.SteeringKindLoopDetected)
		doneCall := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			communicateCall(true, ""),
		}})
		staleNotif := steeringTurn("job finished", events.SteeringKindNotification)
		postDoneUser := schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
			assistantText("one more check"),
		}})
		shellCall := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c2", "shell", `{"cmd":"cat /root/secret"}`),
		}})
		shellRes := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c2", "shell", "permission denied: /root/secret", true),
		}})

		turns := []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("start")}}),
			readCall,     // 1
			readRes,      // 2
			loopSteer,    // 3
			doneCall,     // 4
			staleNotif,   // 5
			postDoneUser, // 6
			shellCall,    // 7
			shellRes,     // 8
			schema.NewTurn(schema.TurnCheckpoint, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("checkpoint")}}),
			schema.NewTurn(schema.TurnSummary, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("summary")}}),
			foldCopy(readCall, 1),
			foldCopy(readRes, 2),
			foldCopy(loopSteer, 3),
			foldCopy(staleNotif, 5),
			foldCopy(postDoneUser, 6),
			foldCopy(shellCall, 7),
			foldCopy(shellRes, 8),
		}
		base, sid := rejectedSignatureFixture(t, turns)
		h, err := TranscriptHealth(context.Background(), base, sid)
		if err != nil {
			t.Fatalf("TranscriptHealth: %v", err)
		}
		if got := h.ToolCalls["read_file"]; got != 1 {
			t.Errorf("ToolCalls[read_file] = %d, want 1", got)
		}
		if got := h.ToolCalls["shell"]; got != 1 {
			t.Errorf("ToolCalls[shell] = %d, want 1", got)
		}
		if got := h.ToolErrors["shell"]["denied"]; got != 1 {
			t.Errorf("ToolErrors[shell][denied] = %d, want 1", got)
		}
		if h.LongestIdenticalRun.Length != 1 {
			t.Errorf("LongestIdenticalRun = %+v, want Length 1", h.LongestIdenticalRun)
		}
		if h.TruncationWarnings != 1 {
			t.Errorf("TruncationWarnings = %d, want 1", h.TruncationWarnings)
		}
		if got := h.Steering[events.SteeringKindLoopDetected]; got != 1 {
			t.Errorf("Steering[loop-detected] = %d, want 1", got)
		}
		if got := h.Steering[events.SteeringKindNotification]; got != 1 {
			t.Errorf("Steering[notification] = %d, want 1", got)
		}
		if h.StaleNotifications != 1 {
			t.Errorf("StaleNotifications = %d, want 1", h.StaleNotifications)
		}
		if h.UserCorrections != 2 {
			t.Errorf("UserCorrections = %d, want 2", h.UserCorrections)
		}
	})

	t.Run("pre_done_copy_after_done_not_counted_as_post_done", func(t *testing.T) {
		t.Parallel()
		userBeforeDone := schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
			assistantText("initial task"),
		}})
		notifBeforeDone := steeringTurn("delegate finished", events.SteeringKindNotification)
		doneCall := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			communicateCall(true, ""),
		}})

		turns := []schema.Turn{
			userBeforeDone,
			notifBeforeDone,
			doneCall,
			schema.NewTurn(schema.TurnCheckpoint, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("checkpoint")}}),
			foldCopy(userBeforeDone, 0),
			foldCopy(notifBeforeDone, 1),
		}
		base, sid := rejectedSignatureFixture(t, turns)
		h, err := TranscriptHealth(context.Background(), base, sid)
		if err != nil {
			t.Fatalf("TranscriptHealth: %v", err)
		}
		if h.StaleNotifications != 0 {
			t.Errorf("StaleNotifications = %d, want 0", h.StaleNotifications)
		}
		if h.UserCorrections != 0 {
			t.Errorf("UserCorrections = %d, want 0", h.UserCorrections)
		}
	})

	t.Run("single_replayed_call_is_not_identical_run_of_two", func(t *testing.T) {
		t.Parallel()
		shellCall := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c1", "shell", `{"cmd":"false"}`),
		}})
		shellRes := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c1", "shell", "exit 1", true),
		}})

		turns := []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("run")}}),
			shellCall,
			shellRes,
			schema.NewTurn(schema.TurnCheckpoint, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("checkpoint")}}),
			foldCopy(shellCall, 1),
			foldCopy(shellRes, 2),
		}
		base, sid := rejectedSignatureFixture(t, turns)
		h, err := TranscriptHealth(context.Background(), base, sid)
		if err != nil {
			t.Fatalf("TranscriptHealth: %v", err)
		}
		if h.LongestIdenticalRun.Length != 1 {
			t.Errorf("LongestIdenticalRun = %+v, want Length 1", h.LongestIdenticalRun)
		}
	})
}

// A result call's end_turn counts only when its arguments parse and say so.
func TestCallArgsEndTurn(t *testing.T) {
	if callArgsEndTurn(json.RawMessage(`{not json`)) {
		t.Error("callArgsEndTurn(malformed) = true, want false")
	}
	if !callArgsEndTurn(json.RawMessage(`{"end_turn":true}`)) {
		t.Error("callArgsEndTurn(true) = false, want true")
	}
	if callArgsEndTurn(json.RawMessage(`{"end_turn":false}`)) {
		t.Error("callArgsEndTurn(false) = true, want false")
	}
	if !callArgsEndTurn(json.RawMessage(`{"content":"done","next":"send_and_end_turn"}`)) {
		t.Error("callArgsEndTurn(next=send_and_end_turn) = false, want true")
	}
	if callArgsEndTurn(json.RawMessage(`{"content":"working","next":"send_and_continue"}`)) {
		t.Error("callArgsEndTurn(next=send_and_continue) = true, want false")
	}
	if callArgsEndTurn(json.RawMessage(`{"content":"waiting on job","next":"log_quietly_and_end_turn"}`)) {
		t.Error("callArgsEndTurn(next=log_quietly_and_end_turn) = true, want false")
	}
	if callArgsEndTurn(json.RawMessage(`{"content":"Which db?","next":"send_and_await_answer"}`)) {
		t.Error("callArgsEndTurn(next=send_and_await_answer) = true, want false")
	}
}

func TestTranscriptHealth_AwaitAnswerNotificationWakeNotStale(t *testing.T) {
	t.Parallel()
	awaitState := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true,"communicate_await_answer":true}`)
	quietState := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true,"communicate_quiet":true}`)

	awaitRes := healthToolResult("c-await", "communicate", `{"accepted":true,"await_answer":true,"next":"send_and_await_answer"}`, false)
	awaitRes.ToolResult.ToolState = awaitState
	quietRes := healthToolResult("c-quiet", "communicate", `{"accepted":true,"quiet":true,"next":"log_quietly_and_end_turn"}`, false)
	quietRes.ToolResult.ToolState = quietState

	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("deploy")}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c-await", "communicate", `{"content":"Which region?","next":"send_and_await_answer"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{awaitRes}}),
		steeringTurn("background job finished", events.SteeringKindNotification),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c-quiet", "communicate", `{"content":"still waiting on region","next":"log_quietly_and_end_turn"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{quietRes}}),
	}

	base := t.TempDir()
	bucket := stateHomeBucket(base, "proj-await-health")
	sid := "0351uS7IJIgwIWumd4RtmX"
	writeSessionsFixtureSession(t, bucket, sid,
		transcript.Header{CreatedAt: time.Unix(1, 0).UTC()},
		turns,
		schema.SessionMeta{TurnCount: len(turns)},
		nil,
		time.Unix(2, 0).UTC(),
	)

	h, err := TranscriptHealth(t.Context(), base, sid)
	if err != nil {
		t.Fatalf("TranscriptHealth: %v", err)
	}
	if h.StaleNotifications != 0 || h.UserCorrections != 0 {
		t.Fatalf("post-await wake counted StaleNotifications=%d UserCorrections=%d, want 0, 0", h.StaleNotifications, h.UserCorrections)
	}

	// Unrecorded send_and_await_answer (argument fallback) is also unfinished work.
	unrecorded := []transcript.Entry{
		{Turn: schema.NewTurn(schema.TurnAssistant, llm.Message{Content: []llm.ContentPart{
			healthToolCall("c-await", "communicate", `{"content":"Which region?","next":"send_and_await_answer"}`),
		}})},
	}
	if got := finalEndTurnIndex(unrecorded, "communicate", pairToolResults(unrecorded)); got != -1 {
		t.Fatalf("finalEndTurnIndex(unrecorded send_and_await_answer) = %d, want -1", got)
	}
}

// A steering turn with no recorded kind is counted under the unknown kind.
func TestTranscriptHealth_SteeringKindUnknown(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSessionsFixtureSession(t, bucket, sidA,
		transcript.Header{CreatedAt: time.Unix(1, 0).UTC()},
		[]schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("hi")}}),
			schema.NewTurn(schema.TurnSteering, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("steer")}}),
		},
		schema.SessionMeta{TurnCount: 2},
		nil,
		time.Unix(2, 0).UTC(),
	)
	r, err := TranscriptHealth(context.Background(), base, sidA)
	if err != nil {
		t.Fatalf("TranscriptHealth: %v", err)
	}
	if r.Steering["unknown"] != 1 {
		t.Errorf("Steering = %v, want one unknown-kind turn", r.Steering)
	}
}

// Tool-call and tool-result parts with no payload are skipped, not counted.
func TestTranscriptHealth_NilToolCallAndResult(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSessionsFixtureSession(t, bucket, sidA,
		transcript.Header{CreatedAt: time.Unix(1, 0).UTC()},
		[]schema.Turn{
			schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: nil},
				{Kind: llm.ContentToolResult, ToolResult: nil},
			}}),
		},
		schema.SessionMeta{TurnCount: 1},
		nil,
		time.Unix(2, 0).UTC(),
	)
	r, err := TranscriptHealth(context.Background(), base, sidA)
	if err != nil {
		t.Fatalf("TranscriptHealth: %v", err)
	}
	if len(r.ToolCalls) != 0 {
		t.Errorf("expected 0 tool calls, got %v", r.ToolCalls)
	}
}

// The jobs summary counts terminal jobs only: each terminal reason, and the
// terminal jobs that produced no output. A job still running is neither.
func TestTranscriptHealth_JobsTerminalReasons(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	exitOK := 0
	ended := time.Unix(10, 0).UTC()
	writeSessionsFixtureSession(t, bucket, sidA,
		transcript.Header{CreatedAt: time.Unix(1, 0).UTC()},
		[]schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("hi")}}),
		},
		schema.SessionMeta{TurnCount: 1},
		[]jobstore.Event{
			{Kind: jobstore.EventJobStarted, JobID: "job_h1", Type: jobstore.JobShell, Command: "true"},
			{Kind: jobstore.EventJobFinished, JobID: "job_h1", Status: jobstore.StatusCompleted,
				ExitCode: &exitOK, EndedAt: &ended, OutputBytes: 0, Reason: ""},
			{Kind: jobstore.EventJobStarted, JobID: "job_h2", Type: jobstore.JobShell, Command: "false"},
			{Kind: jobstore.EventJobFinished, JobID: "job_h2", Status: jobstore.StatusStopped,
				ExitCode: &exitOK, EndedAt: &ended, OutputBytes: 10, Reason: "run_timeout"},
			{Kind: jobstore.EventJobStarted, JobID: "job_h3", Type: jobstore.JobShell, Command: "sleep 100"},
		},
		time.Unix(2, 0).UTC(),
	)
	r, err := TranscriptHealth(context.Background(), base, sidA)
	if err != nil {
		t.Fatalf("TranscriptHealth: %v", err)
	}
	if r.Jobs.ByTerminalReason["run_timeout"] != 1 || len(r.Jobs.ByTerminalReason) != 1 {
		t.Errorf("ByTerminalReason = %v, want one run_timeout", r.Jobs.ByTerminalReason)
	}
	if r.Jobs.ZeroOutputTerminal != 1 {
		t.Errorf("ZeroOutputTerminal = %d, want 1 (the running job is not terminal)", r.Jobs.ZeroOutputTerminal)
	}
}

func TestTranscriptHealth_UnifiesProviderWireAndCanonicalToolNames(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("check")}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("g1", "grep_search", `{"pattern":"x"}`),
			healthToolCall("s1", "run_shell_command", `{"command":"rm /etc/hosts"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("g1", "grep", "no matches", false),
			healthToolResult("s1", "shell", "permission denied", true),
		}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("s2", "run_shell_command", `{"command":"rm /etc/hosts"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("s2", "shell", "permission denied", true),
			healthToolResult("l1", "list_dir", "permission denied", true),
		}}),
	}
	writeSessionsFixtureSession(t, bucket, sidA,
		transcript.Header{CreatedAt: time.Unix(1, 0).UTC()},
		turns,
		schema.SessionMeta{TurnCount: len(turns)},
		nil,
		time.Unix(2, 0).UTC(),
	)

	h, err := TranscriptHealth(context.Background(), base, sidA)
	if err != nil {
		t.Fatalf("TranscriptHealth: %v", err)
	}
	if h.ToolCalls["grep"] != 1 {
		t.Errorf("ToolCalls[grep] = %d, want 1 (all: %+v)", h.ToolCalls["grep"], h.ToolCalls)
	}
	if _, split := h.ToolCalls["grep_search"]; split {
		t.Errorf("ToolCalls retained wire alias grep_search separately: %+v", h.ToolCalls)
	}
	if h.ToolCalls["shell"] != 2 || h.ToolErrors["shell"]["denied"] != 2 {
		t.Errorf("shell calls=%d denied=%d, want 2 and 2 (calls=%+v errors=%+v)",
			h.ToolCalls["shell"], h.ToolErrors["shell"]["denied"], h.ToolCalls, h.ToolErrors)
	}
	if h.LongestIdenticalRun.Tool != "shell" || h.LongestIdenticalRun.Length != 2 {
		t.Errorf("LongestIdenticalRun = %+v, want {Tool:shell Length:2}", h.LongestIdenticalRun)
	}
	rendered := RenderHealth(h)
	if !strings.Contains(rendered, "denied=2") || !strings.Contains(rendered, "list_dir") {
		t.Errorf("RenderHealth omitted unified shell error counts or orphaned list_dir error:\n%s", rendered)
	}

	m := metricSource{health: h}
	for _, metric := range []struct {
		path string
		want int
	}{
		{"tool_calls.shell", 2},
		{"tool_calls.run_shell_command", 2},
		{"tool_errors.shell.denied", 2},
		{"tool_errors.run_shell_command.denied", 2},
	} {
		val, err := m.resolve(metric.path)
		if err != nil {
			t.Fatalf("resolve(%q): %v", metric.path, err)
		}
		if val != metric.want {
			t.Errorf("resolve(%q) = %v, want %d", metric.path, val, metric.want)
		}
	}

	chk := AuditCheck{Conditions: []auditCondition{{Metric: "longest_identical_run.tool", Op: "==", Value: "run_shell_command"}}}
	if matched, err := chk.evaluate(m); err != nil || !matched {
		t.Errorf("AuditCheck(longest_identical_run.tool == run_shell_command) = (%t, %v), want (true, nil)", matched, err)
	}

	customTurns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("custom")}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("c1", "exec_command", `{"command":"pwd"}`),
			healthToolCall("c2", "grep_search", `{"query":"custom"}`),
			healthToolCall("c2b", "grep_search", `{"query":"custom"}`),
			healthToolCall("c3", "run_shell_command", `{"message":"done","end_turn":true}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("c1", "shell", "permission denied", true),
			healthToolResult("c2", "grep_search", "bad query", true),
			healthToolResult("c2b", "grep_search", "bad query", true),
			healthToolResult("c3", "run_shell_command", `{"accepted":true}`, false),
		}}),
	}
	writeSessionsFixtureSession(t, bucket, sidB,
		transcript.Header{CreatedAt: time.Unix(1, 0).UTC()},
		customTurns,
		schema.SessionMeta{
			TurnCount: len(customTurns),
			Config:    schema.ConfigSnapshot{ResultToolName: "run_shell_command"},
		},
		nil,
		time.Unix(2, 0).UTC(),
	)
	hc, err := TranscriptHealth(context.Background(), base, sidB)
	if err != nil {
		t.Fatalf("TranscriptHealth(custom): %v", err)
	}
	if hc.ToolCalls["shell"] != 1 || hc.ToolCalls["run_shell_command"] != 1 || hc.ToolCalls["grep_search"] != 2 || hc.ToolCalls["grep"] != 0 {
		t.Errorf("custom session ToolCalls = %+v, want shell=1 run_shell_command=1 grep_search=2 grep=0", hc.ToolCalls)
	}
	if hc.ToolErrors["grep_search"]["other"] != 2 || len(hc.ToolErrors["grep"]) != 0 {
		t.Errorf("custom session ToolErrors = %+v, want grep_search[other]=2 and grep empty", hc.ToolErrors)
	}
	mc := metricSource{health: hc}
	if got, err := mc.resolve("tool_errors.run_shell_command.denied"); err != nil || got != 0 {
		t.Errorf("resolve(tool_errors.run_shell_command.denied) = (%v, %v), want (0, nil)", got, err)
	}
	grepRunChk := AuditCheck{Conditions: []auditCondition{{Metric: "longest_identical_run.tool", Op: "==", Value: "grep"}}}
	if matched, err := grepRunChk.evaluate(mc); err != nil || matched {
		t.Errorf("custom grep_search run matched canonical grep = (%t, %v), want (false, nil)", matched, err)
	}
}

func finalReplyThenQuietEntries() []transcript.Entry {
	return []transcript.Entry{
		{Turn: schema.NewTurn(schema.TurnAssistant, llm.Message{Content: []llm.ContentPart{healthToolCall("answer", "communicate", `{"message":"Server up","end_turn":true,"output":{"decision":"approve"}}`)}})},
		{Turn: schema.NewTurn(schema.TurnAssistant, llm.Message{Content: []llm.ContentPart{
			healthToolCall("quiet", "communicate", `{}`),
			healthToolCall("quiet-explicit", "communicate", `{"end_turn":true}`),
			healthToolCall("quiet-next", "communicate", `{"content":"waiting on build","next":"log_quietly_and_end_turn"}`),
		}})},
	}
}

func acceptedBareTextEntry(t *testing.T) transcript.Entry {
	t.Helper()
	var turn schema.Turn
	if err := json.Unmarshal([]byte(`{"accepted_reply":true}`), &turn); err != nil {
		t.Fatal(err)
	}
	turn.Kind, turn.Message = schema.TurnAssistant, llm.Assistant("Root answer")
	return transcript.Entry{Turn: turn}
}

func TestRootBareTextFallbackFinalEndTurnIndex(t *testing.T) {
	entries := finalReplyThenQuietEntries()
	if got := finalEndTurnIndex(entries, "communicate", pairToolResults(entries)); got != 0 {
		t.Errorf("final index after quiet yield = %d, want 0", got)
	}
	entries[0] = acceptedBareTextEntry(t)
	if got := finalEndTurnIndex(entries, "communicate", pairToolResults(entries)); got != 0 {
		t.Errorf("bare-text final index = %d, want 0", got)
	}
}

func TestTranscriptHealth_QuietYieldsExcludedFromLongestIdenticalRun(t *testing.T) {
	quietState := json.RawMessage(`{"communicate_accepted":true,"communicate_end_turn":true,"communicate_quiet":true}`)
	appendQuiet := func(turns []schema.Turn, id string) []schema.Turn {
		res := healthToolResult(id, "communicate", `{"accepted":true,"end_turn":true,"inbox":[],"quiet":true}`, false)
		res.ToolResult.ToolState = quietState
		return append(turns,
			schema.NewTurn(schema.TurnAssistant, llm.Message{Content: []llm.ContentPart{healthToolCall(id, "communicate", `{}`)}}),
			schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{res}}),
		)
	}
	appendInspect := func(turns []schema.Turn, id string) []schema.Turn {
		return append(turns,
			schema.NewTurn(schema.TurnAssistant, llm.Message{Content: []llm.ContentPart{healthToolCall(id, "shell", `{"command":"gh pr checks 7501"}`)}}),
			schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{healthToolResult(id, "shell", "pending", false)}}),
		)
	}

	for _, tc := range []struct {
		name           string
		sid            string
		buildTurns     func() []schema.Turn
		wantCommCalls  int
		wantShellCalls int
		wantRunLength  int
	}{
		{
			name: "only_quiet_yields",
			sid:  "0351uS7IJIgwIWumd4RtmZ",
			buildTurns: func() []schema.Turn {
				var turns []schema.Turn
				for _, id := range []string{"q0", "q1", "q2", "q3"} {
					turns = appendQuiet(turns, id)
				}
				return turns
			},
			wantCommCalls: 4,
			wantRunLength: 0,
		},
		{
			name: "quiet_yield_breaks_identical_inspections_across_wakes",
			sid:  "0351uS7IJIgwIWumd4RtmY",
			buildTurns: func() []schema.Turn {
				var turns []schema.Turn
				for _, suffix := range []string{"1", "2", "3"} {
					turns = appendInspect(turns, "inspect-"+suffix)
					turns = appendQuiet(turns, "quiet-"+suffix)
				}
				return turns
			},
			wantCommCalls:  3,
			wantShellCalls: 3,
			wantRunLength:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			bucket := stateHomeBucket(base, "proj-quiet-run")
			turns := tc.buildTurns()
			writeSessionsFixtureSession(t, bucket, tc.sid,
				transcript.Header{CreatedAt: time.Unix(1, 0).UTC()},
				turns,
				schema.SessionMeta{TurnCount: len(turns)},
				nil,
				time.Unix(2, 0).UTC(),
			)
			h, err := TranscriptHealth(t.Context(), base, tc.sid)
			if err != nil {
				t.Fatalf("TranscriptHealth: %v", err)
			}
			if h.ToolCalls["communicate"] != tc.wantCommCalls {
				t.Errorf("ToolCalls[communicate] = %d, want %d", h.ToolCalls["communicate"], tc.wantCommCalls)
			}
			if h.ToolCalls["shell"] != tc.wantShellCalls {
				t.Errorf("ToolCalls[shell] = %d, want %d", h.ToolCalls["shell"], tc.wantShellCalls)
			}
			if h.LongestIdenticalRun.Length != tc.wantRunLength {
				t.Errorf("LongestIdenticalRun = %+v, want Length=%d", h.LongestIdenticalRun, tc.wantRunLength)
			}
		})
	}
}

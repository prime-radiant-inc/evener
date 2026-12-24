package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func seedFoldableTurns(t *testing.T, s *Session, n int) {
	t.Helper()
	hist := make([]schema.Turn, 0, n)
	for range n {
		hist = append(hist, schema.NewTurn(schema.TurnUserInput, llm.User("work step")))
	}
	s.mu.Lock()
	s.history = hist
	s.mu.Unlock()
}

func recordUsedTokens(t *testing.T, s *Session, tokens int) {
	t.Helper()
	s.mu.Lock()
	n := len(s.history)
	s.mu.Unlock()
	s.contextMgr.RecordInputTokens(tokens, n, "")
}

func newEarlyCompactTestSession(t *testing.T, model string, window int, extraOpts ...sessionOpt) *Session {
	t.Helper()
	prof := withContextWindow(newOpenAICompatProfile("gw", model, 0), window)
	opts := append([]sessionOpt{withProfile(prof)}, extraOpts...)
	s := newSession(t, opts...)
	drainSessionEvents(s)
	return s
}

func TestEarlyCompactDisclosure_SuppressedByExplicitConfig(t *testing.T) {
	t.Parallel()
	const (
		window = 1_000_000
		used   = 250_000
	)

	cases := []struct {
		name string
		opts []sessionOpt
	}{
		{
			name: "compact_at_percent",
			opts: []sessionOpt{withConfig(SessionConfig{
				StateDir:         t.TempDir(),
				NonInteractive:   true,
				CompactAtPercent: 70,
			})},
		},
		{
			name: "model_compaction_threshold",
			opts: []sessionOpt{withProfile(withModelCompactionThreshold(
				withContextWindow(newOpenAICompatProfile("gw", "deepseek-4.1-flash", 0), window),
				window, 900_000,
			))},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newEarlyCompactTestSession(t, "deepseek-4.1-flash", window, tc.opts...)
			seedFoldableTurns(t, s, 10)
			recordUsedTokens(t, s, used)
			if s.maybeSteerCompact(0, compactSteerOptions{allowEarly: true}) {
				t.Fatal("early disclosure fired despite explicit compaction config")
			}
		})
	}
}

func TestEarlyCompactDisclosure_ThresholdAndLatch(t *testing.T) {
	t.Parallel()
	const millionWindow = 1_000_000
	s := newEarlyCompactTestSession(t, "deepseek-4.1-flash", millionWindow)

	earlyOpts := compactSteerOptions{allowEarly: true}

	// Unfoldable short history never triggers even above the 250k threshold.
	seedFoldableTurns(t, s, 2)
	recordUsedTokens(t, s, 250_000)
	if s.maybeSteerCompact(0, earlyOpts) {
		t.Fatal("fired on unfoldable short history")
	}

	// Foldable history below 25% of a 1M window does not fire.
	seedFoldableTurns(t, s, 10)
	recordUsedTokens(t, s, 249_999)
	if s.maybeSteerCompact(0, earlyOpts) {
		t.Fatal("fired below 250k (25% of 1M) threshold")
	}

	// Crossing 250k fires once, discloses deferred compact_context schema, and latches.
	recordUsedTokens(t, s, 250_000)
	if !s.maybeSteerCompact(0, earlyOpts) {
		t.Fatal("did not fire at 250k (25% of 1M) threshold")
	}
	if s.maybeSteerCompact(0, earlyOpts) {
		t.Fatal("fired a second time despite per-compaction latch")
	}

	recordUsedTokens(t, s, 800_000)
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("missing warning after early disclosure")
	}
	steered := s.drainSteering()
	if len(steered) != 2 || steered[0].Kind != events.SteeringKindCompactNudge || steered[1].Kind != events.SteeringKindCompactNudge {
		t.Fatalf("expected both early and warning reminders, got %+v", steered)
	}
	if items := schemaItemsInText(steered[0].Text, "compact_context"); len(items) != 1 || !strings.Contains(string(items[0]), `"note_to_self"`) {
		t.Fatalf("early compact_context definitions: %s", items)
	}
	if items := schemaItemsInText(steered[1].Text, "compact_context"); len(items) != 0 {
		t.Fatalf("warning repeated the pending compact_context definition: %s", items)
	}
}

func TestEarlyCompactDisclosure_WindowScalingAndWarnDeferral(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		window      int
		belowTokens int
		atTokens    int
	}{
		{name: "200k_uses_25pct", window: 200_000, belowTokens: 49_999, atTokens: 50_000},
		{name: "128k_uses_25pct", window: 128_000, belowTokens: 31_999, atTokens: 32_000},
		{name: "400k_uses_25pct", window: 400_000, belowTokens: 99_999, atTokens: 100_000},
		{name: "1M_uses_25pct", window: 1_048_576, belowTokens: 262_143, atTokens: 262_144},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newEarlyCompactTestSession(t, "model-x", tc.window)
			seedFoldableTurns(t, s, 10)

			earlyOpts := compactSteerOptions{allowEarly: true}
			recordUsedTokens(t, s, tc.belowTokens)
			if s.maybeSteerCompact(0, earlyOpts) {
				t.Fatalf("fired at %d tokens (below %d)", tc.belowTokens, tc.atTokens)
			}
			recordUsedTokens(t, s, tc.atTokens)
			if !s.maybeSteerCompact(0, earlyOpts) {
				t.Fatalf("did not fire at %d tokens", tc.atTokens)
			}
		})
	}

	// Above WarnThreshold defers to maybeNudgeSelfCompact instead of early disclosure.
	s := newEarlyCompactTestSession(t, "model-warn", 200_000)
	seedFoldableTurns(t, s, 10)
	recordUsedTokens(t, s, 160_000) // 0.80 >= default 0.75 WarnThreshold
	if s.maybeSteerCompact(0, compactSteerOptions{allowEarly: true, taskSeam: true}) {
		t.Fatal("early disclosure fired at or above WarnThreshold on task seam")
	}
	if s.maybeSteerCompact(0, compactSteerOptions{allowEarly: true}) {
		t.Fatal("early disclosure fired at or above WarnThreshold on ordinary round")
	}
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("expected warn nudge to fire at or above WarnThreshold")
	}
	s.mu.Lock()
	earlyLatched, warnLatched := s.earlyCompactDisclosedSinceCompact, s.nudgedSinceCompact
	s.mu.Unlock()
	if earlyLatched || !warnLatched {
		t.Fatalf("at WarnThreshold latches = (early=%v, warn=%v), want (false, true)", earlyLatched, warnLatched)
	}
}

func TestEarlyCompactDisclosure_TaskCompletionSeam(t *testing.T) {
	t.Parallel()
	s := newEarlyCompactTestSession(t, "deepseek-4.1-flash", 1_000_000, withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		NonInteractive: true,
	}))
	seedFoldableTurns(t, s, 10)

	// Add 3 tasks so completing task 1 leaves actionable work, and completing
	// the last task leaves none.
	addRes := s.execTool(context.Background(), llm.ToolCallData{
		ID:   "t-add",
		Name: "task_list",
		Arguments: json.RawMessage(`{"add":[
			{"description":"step 1","prompt":"do step 1"},
			{"description":"step 2","prompt":"do step 2"},
			{"description":"step 3","prompt":"do step 3"}
		]}`),
	}, "")
	if addRes.IsError {
		t.Fatalf("task_list add failed: %s", addRes.Output)
	}
	_ = s.drainSteering()

	// Completing task 1 below the 12.5%-of-1M (125k) seam must NOT trigger early compact disclosure.
	recordUsedTokens(t, s, 124_999)
	res1 := s.execTool(context.Background(), llm.ToolCallData{
		ID:        "t-done-1",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id":1,"status":"done"}]}`),
	}, "")
	if res1.IsError {
		t.Fatalf("task_list update 1 failed: %s", res1.Output)
	}
	if !taskResultsCompletedWithRemaining([]tool.ExecResult{res1}) {
		t.Fatal("expected taskResultsCompletedWithRemaining=true when task 1 finished with tasks remaining")
	}
	if s.maybeSteerCompact(0, compactSteerOptions{allowEarly: true, taskSeam: taskResultsCompletedWithRemaining([]tool.ExecResult{res1})}) {
		t.Fatal("unexpected compact disclosure at 124,999 tokens")
	}

	// Completing task 2 at 125k tokens with task 3 remaining MUST trigger early disclosure once.
	recordUsedTokens(t, s, 125_000)
	res2 := s.execTool(context.Background(), llm.ToolCallData{
		ID:        "t-done-2",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id":2,"status":"done"}]}`),
	}, "")
	if res2.IsError {
		t.Fatalf("task_list update 2 failed: %s", res2.Output)
	}
	if !s.maybeSteerCompact(0, compactSteerOptions{allowEarly: true, taskSeam: taskResultsCompletedWithRemaining([]tool.ExecResult{res2})}) {
		t.Fatal("expected compact disclosure at 125k task seam with task 3 remaining")
	}
	var compactSteers []steeringMessage
	for _, st := range s.drainSteering() {
		if st.Kind == events.SteeringKindCompactNudge {
			compactSteers = append(compactSteers, st)
		}
	}
	if len(compactSteers) != 1 {
		t.Fatalf("compact steering count at 125k task seam = %d, want 1", len(compactSteers))
	}
	if !strings.Contains(compactSteers[0].Text, "compact_context") || !strings.Contains(compactSteers[0].Text, "note_to_self") {
		t.Fatalf("task seam disclosure missing compact_context schema: %q", compactSteers[0].Text)
	}

	// Completing the final task (no actionable tasks remain) must NOT select the task seam even if latch is reset.
	recordUsedTokens(t, s, 130_000) // above the 125k seam, so only the seam check can suppress
	s.mu.Lock()
	s.earlyCompactDisclosedSinceCompact = false
	s.mu.Unlock()
	res3 := s.execTool(context.Background(), llm.ToolCallData{
		ID:        "t-done-3",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id":3,"status":"done"}]}`),
	}, "")
	if res3.IsError {
		t.Fatalf("task_list update 3 failed: %s", res3.Output)
	}
	if taskResultsCompletedWithRemaining([]tool.ExecResult{res3}) {
		t.Fatal("expected taskResultsCompletedWithRemaining=false when all tasks completed")
	}
	if s.maybeSteerCompact(0, compactSteerOptions{allowEarly: true, taskSeam: taskResultsCompletedWithRemaining([]tool.ExecResult{res3})}) {
		t.Fatal("unexpected compact disclosure at 130k when all tasks completed")
	}
}

func TestEarlyCompactDisclosure_ResetsAfterCompaction(t *testing.T) {
	t.Parallel()
	s := newEarlyCompactTestSession(t, "deepseek-4.1-flash", 1_000_000, withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		NonInteractive: true,
	}))
	earlyOpts := compactSteerOptions{allowEarly: true}
	seedFoldableTurns(t, s, 10)
	recordUsedTokens(t, s, 250_000)
	if !s.maybeSteerCompact(0, earlyOpts) {
		t.Fatal("initial early disclosure did not fire")
	}
	_ = s.drainSteering()

	// The fold resets the early reminder. The drained notice never reached history.
	if ok, refusal := s.foldWithForceCompact(context.Background(), "", nil, triggerAuto, false); !ok {
		t.Fatalf("foldWithForceCompact failed: %v", refusal)
	}
	_ = s.drainSteering()

	seedFoldableTurns(t, s, 10)
	recordUsedTokens(t, s, 250_000)
	if !s.maybeSteerCompact(0, earlyOpts) {
		t.Fatal("early disclosure did not re-fire after compaction reset")
	}
	steered := s.drainSteering()
	if len(steered) != 1 || !strings.Contains(steered[0].Text, "compact_context") || !strings.Contains(steered[0].Text, "note_to_self") {
		t.Fatalf("post-compaction early disclosure missing schema: %+v", steered)
	}
}

func TestEarlyCompactDisclosure_TaskSeamCountsSystemPrompt(t *testing.T) {
	t.Parallel()
	// 128k window -> task seam threshold is 12.5% of the window = 16,000 tokens (~64,000 chars).
	s := newEarlyCompactTestSession(t, "model-sysprompt", 128_000)
	seedFoldableTurns(t, s, 10)

	seamOpts := compactSteerOptions{allowEarly: true, taskSeam: true}
	if s.maybeSteerCompact(0, seamOpts) {
		t.Fatal("fired on tiny history with zero system prompt size")
	}
	if !s.maybeSteerCompact(70_000, seamOpts) {
		t.Fatal("expected passed sysPromptChars to count toward 16k task-seam threshold")
	}
}

func TestMaybeSteerCompact_Precedence(t *testing.T) {
	t.Parallel()
	// Below WarnThreshold (>= 25% of 200k = 50k): fires early disclosure, leaving warn latch open.
	s := newEarlyCompactTestSession(t, "model-roundtail", 200_000)
	seedFoldableTurns(t, s, 10)
	recordUsedTokens(t, s, 55_000)
	if !s.maybeSteerCompact(0, compactSteerOptions{allowEarly: true}) {
		t.Fatal("expected early disclosure below WarnThreshold")
	}
	steered := s.drainSteering()
	if len(steered) != 1 || steered[0].Kind != events.SteeringKindCompactNudge {
		t.Fatalf("below WarnThreshold steered = %+v, want 1 early disclosure", steered)
	}
	s.mu.Lock()
	earlyLatched, warnLatched := s.earlyCompactDisclosedSinceCompact, s.nudgedSinceCompact
	s.mu.Unlock()
	if !earlyLatched || warnLatched {
		t.Fatalf("after early disclosure latches = (early=%v, warn=%v), want (true, false)", earlyLatched, warnLatched)
	}

	// Crossing WarnThreshold (80% >= 75%) still fires the low-headroom warn nudge once.
	recordUsedTokens(t, s, 160_000)
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("expected warn nudge at WarnThreshold")
	}
	steered = s.drainSteering()
	if len(steered) != 1 || steered[0].Kind != events.SteeringKindCompactNudge {
		t.Fatalf("at WarnThreshold steered = %+v, want 1 warn nudge", steered)
	}
	s.mu.Lock()
	warnLatched = s.nudgedSinceCompact
	s.mu.Unlock()
	if !warnLatched {
		t.Fatal("expected nudgedSinceCompact latch to be set after crossing WarnThreshold")
	}
}

func TestEarlyCompactDisclosure_ThresholdCrossingToolResultDeliveredNextRequest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bigFile := filepath.Join(dir, "large.txt")
	if err := os.WriteFile(bigFile, []byte(strings.Repeat("diagnostic line payload!\n", 1800)), 0o600); err != nil {
		t.Fatal(err)
	}

	var reqs []llm.Request
	adapter := newFakeAdapter("gw",
		func(req llm.Request) llm.Response {
			reqs = append(reqs, req)
			resp := agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "read-big",
				Name:      "read_file",
				Type:      "function",
				Arguments: []byte(`{"file_path":"large.txt","intent":"Inspect diagnostic file"}`),
			})
			resp.Usage = llm.Usage{InputTokens: 25_000} // below 32k (25% of 128k)
			return resp
		},
		func(req llm.Request) llm.Response {
			reqs = append(reqs, req)
			resp := agenttest.FinalResponse("inspected")
			resp.Usage = llm.Usage{InputTokens: 36_000}
			return resp
		},
	)
	client := llm.NewClient()
	client.Register(adapter)

	prof := withContextWindow(newOpenAICompatProfile("gw", "deepseek-4.1-flash", 0), 128_000)
	s, err := NewSession(client, prof, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:        t.TempDir(),
		NonInteractive:  true,
		TurnEndsProcess: true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	drainSessionEvents(s)
	seedFoldableTurns(t, s, 10)

	if _, err := s.ProcessInput(context.Background(), "inspect large.txt", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if len(reqs) != 2 {
		t.Fatalf("model request count = %d, want 2", len(reqs))
	}

	reqMessagesText := func(req llm.Request) string {
		var b strings.Builder
		for _, m := range req.Messages {
			if m.Role == llm.RoleSystem {
				continue
			}
			b.WriteString(m.Text())
			b.WriteByte('\n')
		}
		return b.String()
	}
	if strings.Contains(reqMessagesText(reqs[0]), `"name":"compact_context"`) {
		t.Fatalf("first request unexpectedly carried early compact_context disclosure")
	}
	req2Text := reqMessagesText(reqs[1])
	if !strings.Contains(req2Text, `"name":"compact_context"`) || !strings.Contains(req2Text, "note_to_self") {
		t.Fatalf("second request carrying threshold-crossing read_file result missed early compact_context disclosure:\n%s", req2Text)
	}
}

func TestEarlyCompactDisclosure_ToolFreeReplyQueuesForNextTurn(t *testing.T) {
	t.Parallel()
	var reqs []llm.Request
	adapter := newFakeAdapter("gw",
		func(req llm.Request) llm.Response {
			reqs = append(reqs, req)
			return llm.Response{
				Message: llm.Assistant("detailed analysis without tools"),
				Finish:  llm.FinishReason{Reason: llm.FinishReasonStop},
				Usage:   llm.Usage{InputTokens: 34_000}, // above 32k (25% of 128k), below 96k WarnThreshold
			}
		},
		func(req llm.Request) llm.Response {
			reqs = append(reqs, req)
			return llm.Response{
				Message: llm.Assistant("follow-up reply"),
				Finish:  llm.FinishReason{Reason: llm.FinishReasonStop},
				Usage:   llm.Usage{InputTokens: 36_000},
			}
		},
	)
	client := llm.NewClient()
	client.Register(adapter)

	s := newEarlyCompactTestSession(t, "deepseek-4.1-flash", 128_000, withClient(client), withConfig(SessionConfig{
		StateDir:       t.TempDir(),
		NonInteractive: true,
	}))
	seedFoldableTurns(t, s, 10)

	if _, err := s.ProcessInput(context.Background(), "analyze without tools", nil); err != nil {
		t.Fatalf("ProcessInput turn 1: %v", err)
	}
	if len(reqs) != 1 {
		t.Fatalf("turn 1 model requests = %d, want 1 (must not trigger extra model call)", len(reqs))
	}
	if _, err := s.ProcessInput(context.Background(), "next question", nil); err != nil {
		t.Fatalf("ProcessInput turn 2: %v", err)
	}
	if len(reqs) != 2 {
		t.Fatalf("total model requests = %d, want 2", len(reqs))
	}

	var b strings.Builder
	for _, m := range reqs[1].Messages {
		if m.Role != llm.RoleSystem {
			b.WriteString(m.Text())
			b.WriteByte('\n')
		}
	}
	if !strings.Contains(b.String(), `"name":"compact_context"`) || !strings.Contains(b.String(), "note_to_self") {
		t.Fatalf("next-turn request after tool-free threshold crossing missed early compact_context disclosure:\n%s", b.String())
	}
}

func TestEarlyCompactDisclosure_BatchedTaskCompletionWithReadFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// ~36 KB file (~9k tokens) pushes 10k -> ~19k: above 16k task seam (12.5% of 128k), below 32k ordinary threshold.
	if err := os.WriteFile(filepath.Join(dir, "batch.txt"), []byte(strings.Repeat("batched context line!\n", 1650)), 0o600); err != nil {
		t.Fatal(err)
	}

	var reqs []llm.Request
	adapter := newFakeAdapter("gw",
		func(req llm.Request) llm.Response {
			reqs = append(reqs, req)
			resp := agenttest.ToolCallResponse(
				llm.ToolCallData{
					ID:        "done-1",
					Name:      "task_list",
					Type:      "function",
					Arguments: []byte(`{"update":[{"id":1,"status":"done"}]}`),
				},
				llm.ToolCallData{
					ID:        "read-batch",
					Name:      "read_file",
					Type:      "function",
					Arguments: []byte(`{"file_path":"batch.txt","intent":"Read file for next task"}`),
				},
			)
			resp.Usage = llm.Usage{InputTokens: 10_000}
			return resp
		},
		func(req llm.Request) llm.Response {
			reqs = append(reqs, req)
			resp := agenttest.FinalResponse("all set")
			resp.Usage = llm.Usage{InputTokens: 20_000}
			return resp
		},
	)
	client := llm.NewClient()
	client.Register(adapter)

	prof := withContextWindow(newOpenAICompatProfile("gw", "deepseek-4.1-flash", 0), 128_000)
	s, err := NewSession(client, prof, execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:        t.TempDir(),
		NonInteractive:  true,
		TurnEndsProcess: true,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	drainSessionEvents(s)
	seedFoldableTurns(t, s, 10)

	// Seed 2 tasks so completing task 1 leaves actionable task 2 remaining.
	addRes := s.execTool(context.Background(), llm.ToolCallData{
		ID:   "seed-tasks",
		Name: "task_list",
		Arguments: json.RawMessage(`{"add":[
			{"description":"step 1","prompt":"do step 1"},
			{"description":"step 2","prompt":"do step 2"}
		]}`),
	}, "")
	if addRes.IsError {
		t.Fatalf("task_list add failed: %s", addRes.Output)
	}
	_ = s.drainSteering()

	if _, err := s.ProcessInput(context.Background(), "finish step 1 and read batch.txt", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if len(reqs) != 2 {
		t.Fatalf("model request count = %d, want 2", len(reqs))
	}
	var b strings.Builder
	for _, m := range reqs[1].Messages {
		if m.Role != llm.RoleSystem {
			b.WriteString(m.Text())
			b.WriteByte('\n')
		}
	}
	if !strings.Contains(b.String(), `"name":"compact_context"`) || !strings.Contains(b.String(), "note_to_self") {
		t.Fatalf("second request after batched task_list+read_file crossing 16k seam missed early disclosure:\n%s", b.String())
	}
}

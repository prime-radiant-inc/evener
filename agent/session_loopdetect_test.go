package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

type countingReadEnv struct {
	execenv.ExecutionEnvironment
	mu    sync.Mutex
	reads map[string]int
}

func (e *countingReadEnv) countRead(path string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.reads == nil {
		e.reads = map[string]int{}
	}
	e.reads[filepath.ToSlash(path)]++
}

func (e *countingReadEnv) totalReads() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	total := 0
	for _, n := range e.reads {
		total += n
	}
	return total
}

func (e *countingReadEnv) ReadFile(path string, offsetLine, limitLines *int) (string, error) {
	e.countRead(path)
	return e.ExecutionEnvironment.ReadFile(path, offsetLine, limitLines)
}

func (e *countingReadEnv) ReadFileCtx(ctx context.Context, path string, offsetLine, limitLines *int) (string, error) {
	e.countRead(path)
	if ce, ok := e.ExecutionEnvironment.(execenv.ContextualFileReader); ok {
		return ce.ReadFileCtx(ctx, path, offsetLine, limitLines)
	}
	return e.ExecutionEnvironment.ReadFile(path, offsetLine, limitLines)
}

func (e *countingReadEnv) ReadFileRichCtx(ctx context.Context, path string, offsetLine, limitLines *int) (string, execenv.ReadFileMeta, error) {
	e.countRead(path)
	if rr, ok := e.ExecutionEnvironment.(execenv.RichFileReader); ok {
		return rr.ReadFileRichCtx(ctx, path, offsetLine, limitLines)
	}
	out, err := e.ReadFileCtx(ctx, path, offsetLine, limitLines)
	return out, execenv.ReadFileMeta{}, err
}

func TestSession_ReadMissParallelBatchStopsAtMissLimit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := &countingReadEnv{ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(dir)}

	calls := make([]llm.ToolCallData, 0, 15)
	for i := 1; i <= 15; i++ {
		args, _ := json.Marshal(map[string]any{
			"file_path": filepath.Join("docs", "adr", fmt.Sprintf("%04d-%c.md", 400+i, rune('a'+i-1))),
		})
		calls = append(calls, llm.ToolCallData{
			ID:        fmt.Sprintf("call_%d", i),
			Name:      "read_file",
			Arguments: args,
			Type:      "function",
		})
	}

	s := newTestSession(t)
	s.mu.Lock()
	s.env = env
	s.mu.Unlock()

	results, err := s.execToolBatch(context.Background(), calls, s.currentProfile(), "")
	if err != nil {
		t.Fatalf("execToolBatch: %v", err)
	}
	if len(results) != 15 {
		t.Fatalf("len(results) = %d, want 15", len(results))
	}
	if got := env.totalReads(); got > 3 {
		t.Fatalf("filesystem ReadFile calls = %d, want <= 3", got)
	}

	rejectedCount := 0
	for i, res := range results {
		if !res.IsError {
			t.Fatalf("result[%d] IsError = false, want true", i)
		}
		if res.Rejected {
			rejectedCount++
		}
	}
	if rejectedCount != 12 {
		t.Fatalf("rejectedCount = %d, want 12", rejectedCount)
	}

	// Round 3 Finding 3: a batch pairing list_dir with 9 guesses in the latched dir
	// runs list_dir first, re-budgets from settled state (3), and rejects the rest.
	beforeReads := env.totalReads()
	mixedCalls := make([]llm.ToolCallData, 0, 10)
	listArgs, _ := json.Marshal(map[string]any{"path": filepath.Join("docs", "adr")})
	if err := os.MkdirAll(filepath.Join(dir, "docs", "adr"), 0o755); err != nil {
		t.Fatal(err)
	}
	mixedCalls = append(mixedCalls, llm.ToolCallData{ID: "ld0", Name: "list_dir", Arguments: listArgs, Type: "function"})
	for i := 1; i <= 9; i++ {
		args, _ := json.Marshal(map[string]any{
			"file_path": filepath.Join("docs", "adr", fmt.Sprintf("guess_%d.md", i)),
		})
		mixedCalls = append(mixedCalls, llm.ToolCallData{
			ID:        fmt.Sprintf("g_%d", i),
			Name:      "read_file",
			Arguments: args,
			Type:      "function",
		})
	}
	mixedResults, err := s.execToolBatch(context.Background(), mixedCalls, s.currentProfile(), "")
	if err != nil {
		t.Fatalf("execToolBatch mixed: %v", err)
	}
	if gotDelta := env.totalReads() - beforeReads; gotDelta > 3 {
		t.Fatalf("filesystem ReadFile calls after discovery+guesses batch = %d, want <= 3", gotDelta)
	}
	mixedRejected := 0
	for _, res := range mixedResults[1:] {
		if res.Rejected {
			mixedRejected++
		}
	}
	if mixedRejected != 6 {
		t.Fatalf("mixedRejected = %d, want 6", mixedRejected)
	}
}

func TestSession_ReadMissInterleavedHitAndTurnReset(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "pkg", "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "pkg", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "a", "real.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "b", "real.go"), []byte("package b\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	env := &countingReadEnv{ExecutionEnvironment: execenv.NewLocalExecutionEnvironment(dir)}

	mkReadStep := func(id, rel string) func(llm.Request) llm.Response {
		args, _ := json.Marshal(map[string]any{"file_path": rel})
		call := llm.ToolCallData{ID: id, Name: "read_file", Arguments: args, Type: "function"}
		return func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(call)
		}
	}

	c := llm.NewClient()
	c.Register(newFakeAdapter("openai",
		// Turn 1: 2 misses in pkg/a, 1 hit in pkg/a, 2 misses in pkg/a (must NOT latch),
		// then 1 more miss (latches), 1 more guess in pkg/a (must be rejected),
		// then 1 read in pkg/b (must succeed).
		mkReadStep("t1_1", "pkg/a/m1.go"),
		mkReadStep("t1_2", "pkg/a/m2.go"),
		mkReadStep("t1_3", "pkg/a/real.go"),
		mkReadStep("t1_4", "pkg/a/m3.go"),
		mkReadStep("t1_5", "pkg/a/m4.go"),
		mkReadStep("t1_6", "pkg/a/m5.go"),
		mkReadStep("t1_7", "pkg/a/m6.go"),
		mkReadStep("t1_8", "pkg/b/real.go"),
		func(llm.Request) llm.Response { return agenttest.FinalResponse("turn1") },
		// Turn 2: turn boundary resets tracker, so pkg/a/real.go executes and succeeds.
		mkReadStep("t2_1", "pkg/a/real.go"),
		func(llm.Request) llm.Response { return agenttest.FinalResponse("turn2") },
	))

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), env, SessionConfig{MaxToolRoundsPerInput: 20})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "turn 1", nil); err != nil {
		t.Fatalf("ProcessInput turn 1: %v", err)
	}
	if got := env.totalReads(); got != 7 {
		t.Fatalf("turn 1 env.totalReads = %d, want 7 (m6.go must be refused)", got)
	}

	if _, err := sess.ProcessInput(tripwireCtx(t), "turn 2", nil); err != nil {
		t.Fatalf("ProcessInput turn 2: %v", err)
	}
	if got := env.totalReads(); got != 8 {
		t.Fatalf("turn 2 env.totalReads = %d, want 8 (pkg/a must reset on new turn)", got)
	}
}

func TestLoopSignature_NormalizesJitter(t *testing.T) {
	t.Parallel()
	jittered := []string{
		`{"command": "ls   -la", "intent": "try 1"}`,
		`{"command": "ls -la", "intent": "try 2", "timeout": 1000}`,
		`{"timeout_ms": 5001, "command": "  ls\t-la\n", "description": "list files"}`,
		`{"command": "ls    -la", "intent": "try 4", "timeout": 2000}`,
		`{"description": "again", "command": "ls -la", "intent": "try 5"}`,
	}
	sigs := make([]string, 0, len(jittered))
	for _, raw := range jittered {
		sigs = append(sigs, loopToolSignature("shell", json.RawMessage(raw)))
	}
	for i := 1; i < len(sigs); i++ {
		if sigs[i] != sigs[0] {
			t.Fatalf("sig[%d] = %q, want %q", i, sigs[i], sigs[0])
		}
	}
	if !detectLoop(sigs, 5) {
		t.Fatalf("detectLoop(%v, 5) = false, want true", sigs)
	}

	// Non-shell tool strips jitter keys without collapsing semantic whitespace inside file_path.
	a := loopToolSignature("read_file", json.RawMessage(`{"file_path":"a  b.txt","intent":"first","timeout":10}`))
	b := loopToolSignature("read_file", json.RawMessage(`{"file_path":"a  b.txt","intent":"second","timeout_ms":20}`))
	c := loopToolSignature("read_file", json.RawMessage(`{"file_path":"a b.txt","intent":"second"}`))
	if a != b {
		t.Fatalf("read_file jittered sigs differ: %q vs %q", a, b)
	}
	if a == c {
		t.Fatalf("read_file collapsed semantic whitespace in file_path: %q == %q", a, c)
	}

	// Quoted/escaped whitespace inside shell command arguments is semantic and must not collapse.
	q1 := loopToolSignature("shell", json.RawMessage(`{"command":"parser \"  foo\""}`))
	q2 := loopToolSignature("shell", json.RawMessage(`{"command":"parser \"    foo\""}`))
	q3 := loopToolSignature("shell", json.RawMessage(`{"command":"  parser   \"  foo\""}`))
	if q1 == q2 {
		t.Fatalf("shell collapsed quoted whitespace: %q == %q", q1, q2)
	}
	if q1 != q3 {
		t.Fatalf("shell unquoted whitespace did not normalize: %q != %q", q1, q3)
	}

	// Round 3 Finding 1: here-document bodies must keep their indentation distinct.
	h1 := loopToolSignature("shell", json.RawMessage(`{"command":"parser <<'EOF'\n  key: 1\nEOF"}`))
	h2 := loopToolSignature("shell", json.RawMessage(`{"command":"parser <<'EOF'\n    key: 1\nEOF"}`))
	if h1 == h2 {
		t.Fatalf("shell collapsed here-document indentation: %q == %q", h1, h2)
	}

	// Round 3 Finding 2: run_code executes timeout_ms, so differing deadlines stay distinct.
	rc1 := loopToolSignature("run_code", json.RawMessage(`{"code":"return 1","timeout_ms":1000,"intent":"try 1"}`))
	rc2 := loopToolSignature("run_code", json.RawMessage(`{"code":"return 1","timeout_ms":5000,"intent":"try 2"}`))
	if rc1 == rc2 {
		t.Fatalf("run_code stripped semantic timeout_ms: %q == %q", rc1, rc2)
	}

	// Round 4 Finding 1: preserve space separator before escaped arg and quotes inside $(...).
	esc1 := loopToolSignature("shell", json.RawMessage(`{"command":"cat \\ foo"}`))
	esc2 := loopToolSignature("shell", json.RawMessage(`{"command":"cat\\ foo"}`))
	esc3 := loopToolSignature("shell", json.RawMessage(`{"command":"cat  \\ foo"}`))
	if esc1 == esc2 {
		t.Fatalf("dropped space before escaped arg: %q == %q", esc1, esc2)
	}
	if esc1 != esc3 {
		t.Fatalf("unquoted whitespace before escaped arg did not collapse: %q != %q", esc1, esc3)
	}
	sub1 := loopToolSignature("shell", json.RawMessage(`{"command":"echo \"$(printf \"a  b\")\""}`))
	sub2 := loopToolSignature("shell", json.RawMessage(`{"command":"echo \"$(printf \"a    b\")\""}`))
	if sub1 == sub2 {
		t.Fatalf("collapsed whitespace inside command substitution quotes: %q == %q", sub1, sub2)
	}
}

func TestLoopDetection_ShellIdenticalNonEmptyOutputStreak(t *testing.T) {
	t.Parallel()

	t.Run("identical_non_empty_outputs_trip_at_6", func(t *testing.T) {
		t.Parallel()
		s := newTestSession(t)
		enable := true
		s.cfg.EnableLoopDetection = &enable
		s.cfg.LoopDetectionWindow = 10

		var sigs []string
		var failed []bool
		for i := range 5 {
			calls := []llm.ToolCallData{{
				ID:        fmt.Sprintf("c%d", i),
				Name:      "shell",
				Arguments: json.RawMessage(fmt.Sprintf(`{"command":"cmd_%d"}`, i)),
			}}
			results := []tool.ExecResult{{
				ToolName:   "shell",
				CallID:     calls[0].ID,
				Output:     "same output\n[exit 0]",
				FullOutput: "same output\n[exit 0]",
				StructuredValue: map[string]any{
					"output": "same output\n",
				},
			}}
			if _, err := s.injectPostToolSteering(context.Background(), calls, results, &sigs, &failed); err != nil {
				t.Fatalf("round %d: %v", i, err)
			}
		}
		s.mu.Lock()
		beforeCount := s.loopDetectionCount
		s.mu.Unlock()
		if beforeCount != 0 {
			t.Fatalf("loopDetectionCount after 5 calls = %d, want 0", beforeCount)
		}

		// 6th distinct shell command returning the exact same non-empty output triggers loop steering.
		calls := []llm.ToolCallData{{
			ID:        "c5",
			Name:      "run_shell_command",
			Arguments: json.RawMessage(`{"command":"cmd_5"}`),
		}}
		results := []tool.ExecResult{{
			ToolName:   "run_shell_command",
			CallID:     "c5",
			Output:     "same output\n[exit 0]",
			FullOutput: "same output\n[exit 0]",
			StructuredValue: map[string]any{
				"output": "same output\n",
			},
		}}
		if _, err := s.injectPostToolSteering(context.Background(), calls, results, &sigs, &failed); err != nil {
			t.Fatalf("round 5: %v", err)
		}
		s.mu.Lock()
		afterCount := s.loopDetectionCount
		last := s.history[len(s.history)-1]
		s.mu.Unlock()
		if afterCount != 1 {
			t.Fatalf("loopDetectionCount after 6 identical outputs = %d, want 1", afterCount)
		}
		if last.Kind != schema.TurnSteering || last.SteeringKind != events.SteeringKindLoopDetected {
			t.Fatalf("last turn = (%v, %q), want (TurnSteering, %q)", last.Kind, last.SteeringKind, events.SteeringKindLoopDetected)
		}
	})

	t.Run("trailing_non_shell_call_in_batch_does_not_hide_completed_6_streak", func(t *testing.T) {
		t.Parallel()
		s := newTestSession(t)
		enable := true
		s.cfg.EnableLoopDetection = &enable
		s.cfg.LoopDetectionWindow = 10

		var sigs []string
		var failed []bool
		for i := range 5 {
			calls := []llm.ToolCallData{{ID: fmt.Sprintf("s%d", i), Name: "shell", Arguments: json.RawMessage(fmt.Sprintf(`{"command":"cmd_%d"}`, i))}}
			results := []tool.ExecResult{{ToolName: "shell", CallID: calls[0].ID, Output: "same", FullOutput: "same"}}
			if _, err := s.injectPostToolSteering(context.Background(), calls, results, &sigs, &failed); err != nil {
				t.Fatalf("round %d: %v", i, err)
			}
		}
		// Round 6 sends the 6th identical shell output followed by list_dir in the same batch.
		calls := []llm.ToolCallData{
			{ID: "s5", Name: "shell", Arguments: json.RawMessage(`{"command":"cmd_5"}`)},
			{ID: "ld", Name: "list_dir", Arguments: json.RawMessage(`{"path":"."}`)},
		}
		results := []tool.ExecResult{
			{ToolName: "shell", CallID: "s5", Output: "same", FullOutput: "same"},
			{ToolName: "list_dir", CallID: "ld", Output: "a.go", FullOutput: "a.go"},
		}
		if _, err := s.injectPostToolSteering(context.Background(), calls, results, &sigs, &failed); err != nil {
			t.Fatalf("round 6: %v", err)
		}
		s.mu.Lock()
		detections := s.loopDetectionCount
		s.mu.Unlock()
		if detections != 1 {
			t.Fatalf("loopDetectionCount = %d, want 1 when 6th shell result precedes trailing list_dir", detections)
		}
		if detectShellOutputLoop(sigs, shellOutputLoopStreak) {
			t.Fatal("trailing list_dir must break the ongoing streak for subsequent rounds")
		}
	})

	t.Run("empty_shell_outputs_never_trigger", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		c := llm.NewClient()
		cmds := []string{
			"mkdir -p a",
			"mkdir -p b",
			"rm -f c",
			"mkdir -p d",
			"mkdir -p e",
			"mkdir -p f",
			"mkdir -p g",
		}
		steps := make([]func(llm.Request) llm.Response, 0, len(cmds)+1)
		for i, cmd := range cmds {
			args, _ := json.Marshal(map[string]any{"command": cmd})
			call := llm.ToolCallData{
				ID:        fmt.Sprintf("sh_%d", i),
				Name:      "shell",
				Arguments: args,
				Type:      "function",
			}
			steps = append(steps, func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(call)
			})
		}
		steps = append(steps, func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
		c.Register(newFakeAdapter("openai", steps...))

		enable := true
		sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			EnableLoopDetection:   &enable,
			LoopDetectionWindow:   10,
			MaxToolRoundsPerInput: 20,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}

		if _, err := sess.ProcessInput(tripwireCtx(t), "run empty shell cmds", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		sess.mu.Lock()
		detections := sess.loopDetectionCount
		hist := append([]schema.Turn(nil), sess.history...)
		sess.mu.Unlock()
		sess.Close()

		if detections != 0 {
			t.Fatalf("loopDetectionCount for empty shell outputs = %d, want 0", detections)
		}
		for _, tr := range hist {
			if tr.Kind == schema.TurnSteering && tr.SteeringKind == events.SteeringKindLoopDetected {
				t.Fatalf("unexpected SteeringKindLoopDetected for empty shell outputs: %+v", tr)
			}
		}
		for ev := range sess.Events() {
			if ev.Kind == events.EventLoopDetection {
				t.Fatalf("unexpected EventLoopDetection for empty shell outputs: %+v", ev)
			}
		}
	})

	t.Run("identical_windowed_shell_outputs_with_distinct_job_refs", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		bigPayload := strings.Repeat("repeated-line-0123456789\n", 300) // > 6 KiB -> retained job ref per call
		if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(bigPayload), 0o644); err != nil {
			t.Fatal(err)
		}
		cmds := []string{
			"cat big.txt",
			"head -n 500 big.txt",
			"tail -n 500 big.txt",
			"sed -n '1,500p' big.txt",
			"awk '{print}' big.txt",
			"grep -F repeated big.txt",
		}
		steps := make([]func(llm.Request) llm.Response, 0, len(cmds)+1)
		for i, cmd := range cmds {
			args, _ := json.Marshal(map[string]any{"command": cmd})
			call := llm.ToolCallData{
				ID:        fmt.Sprintf("big_%d", i),
				Name:      "shell",
				Arguments: args,
				Type:      "function",
			}
			steps = append(steps, func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(call)
			})
		}
		steps = append(steps, func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })

		c := llm.NewClient()
		c.Register(newFakeAdapter("openai", steps...))
		enable := true
		sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
			EnableLoopDetection:   &enable,
			LoopDetectionWindow:   10,
			MaxToolRoundsPerInput: 20,
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		if _, err := sess.ProcessInput(tripwireCtx(t), "run windowed identical shell cmds", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		sess.mu.Lock()
		detections := sess.loopDetectionCount
		sess.mu.Unlock()
		if detections == 0 {
			t.Fatalf("loopDetectionCount = %d, want >= 1 for 6 windowed shell outputs with identical stdout", detections)
		}
	})

	t.Run("error_or_whitespace_output_resets_streak", func(t *testing.T) {
		t.Parallel()
		s := newTestSession(t)
		enable := true
		s.cfg.EnableLoopDetection = &enable
		s.cfg.LoopDetectionWindow = 10

		var sigs []string
		var failed []bool
		for i := range 8 {
			out := "same output"
			isErr := false
			if i == 3 {
				out = "   \n\t "
			}
			if i == 5 {
				isErr = true
			}
			calls := []llm.ToolCallData{{
				ID:        fmt.Sprintf("c%d", i),
				Name:      "shell",
				Arguments: json.RawMessage(fmt.Sprintf(`{"command":"cmd_%d"}`, i)),
			}}
			results := []tool.ExecResult{{
				ToolName:   "shell",
				CallID:     calls[0].ID,
				Output:     out,
				FullOutput: out,
				IsError:    isErr,
			}}
			if _, err := s.injectPostToolSteering(context.Background(), calls, results, &sigs, &failed); err != nil {
				t.Fatalf("round %d: %v", i, err)
			}
		}
		s.mu.Lock()
		detections := s.loopDetectionCount
		s.mu.Unlock()
		if detections != 0 {
			t.Fatalf("loopDetectionCount = %d, want 0 when streak broken by whitespace/error", detections)
		}
		_ = strings.TrimSpace("")
	})
}

package agent_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/llm"
)

// benchAdapter is a fakeAdapter that sleeps to simulate LLM latency.
type benchAdapter struct {
	name    string
	latency time.Duration

	script agenttest.Script[func(req llm.Request) llm.Response]
}

func (a *benchAdapter) Name() string { return a.name }

func (a *benchAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	time.Sleep(a.latency)
	step, ok := a.script.Next()
	if ok {
		resp := step(req)
		resp.Provider = a.name
		if resp.Model == "" {
			resp.Model = req.Model
		}
		return resp, nil
	}
	return llm.Response{Provider: a.name, Model: req.Model, Message: llm.Assistant("done")}, nil
}

func (a *benchAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return nil, nil
}

func shellToolCall(id string) llm.ToolCallData {
	raw, _ := json.Marshal(map[string]any{
		"command":     "echo ok",
		"description": "test",
	})
	return llm.ToolCallData{ID: id, Name: "exec_command", Arguments: raw, Type: "function"}
}

// steppingClock moves one step on every read, so an interval measured with two
// reads is never empty however little work it holds, and one missing either
// read is. Its waits are the real clock's.
type steppingClock struct {
	clock.Clock
	mu      sync.Mutex
	elapsed time.Duration
}

func (c *steppingClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.elapsed += time.Millisecond
	return time.Unix(1000, 0).Add(c.elapsed)
}

func TestRoundTimings_Emitted(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	clk := &steppingClock{Clock: clock.Real()}
	started := clk.Now()

	c := llm.NewClient()
	comm := agenttest.CommunicateCall("c1", "result")
	f := &agenttest.FakeAdapter{Provider: "openai"}
	f.SetSteps([]func(req llm.Request) llm.Response{
		// Round 0: tool call
		func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(shellToolCall("s1"))
		},
		// Round 1: communicate
		func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(comm)
		},
	})
	c.Register(f)

	sess, err := agent.NewSession(c, agent.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), agent.SessionConfigWithClock(agent.SessionConfig{}, clk))
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	// Drain events and collect timings.
	var timings []events.RoundTimings
	evs := sess.Events()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range evs {
			if ev.Kind == events.EventRoundTimings {
				if rt, ok := ev.Data.(events.RoundTimings); ok {
					timings = append(timings, rt)
				}
			}
		}
	}()

	// TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "hello", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if out != "result" {
		t.Fatalf("expected 'result', got %q", out)
	}
	sess.Close()
	<-done

	if len(timings) != 2 {
		t.Fatalf("expected 2 round timings events, got %d", len(timings))
	}

	var rounds time.Duration
	for i, rt := range timings {
		if rt.Round != i {
			t.Errorf("timing[%d].Round = %d, want %d", i, rt.Round, i)
		}
		if rt.TotalRound <= 0 {
			t.Errorf("timing[%d].TotalRound = %v, expected > 0", i, rt.TotalRound)
		}
		rounds += rt.TotalRound
		if rt.SystemPrompt < 0 {
			t.Errorf("timing[%d].SystemPrompt = %v, expected >= 0", i, rt.SystemPrompt)
		}
		// The session advertises tools, so every round hands a non-empty
		// cached definition list into its request and must report that work.
		if rt.ToolDefs <= 0 {
			t.Errorf("timing[%d].ToolDefs = %v, expected > 0", i, rt.ToolDefs)
		}
		// Assembling the request from the expanded history is a phase of its
		// own; a round that reached the model built one.
		if rt.RequestBuild <= 0 {
			t.Errorf("timing[%d].RequestBuild = %v, expected > 0", i, rt.RequestBuild)
		}
		// LoopOverhead is the residual after every named phase, so the named
		// phases plus it must reconstruct the round exactly. A phase that is
		// measured but not subtracted leaves the sum apart by its own
		// duration, which is what keeps request assembly out of the overhead.
		named := rt.SystemPrompt + rt.ContextMgmt + rt.HistoryExpand + rt.ToolDefs + rt.RequestBuild +
			rt.LLMCall + rt.ToolExec + rt.Persistence + rt.AfterAction
		if got := named + rt.LoopOverhead; got != rt.TotalRound {
			t.Errorf("timing[%d]: named phases %v + LoopOverhead %v = %v, want TotalRound %v (unaccounted %v)",
				i, named, rt.LoopOverhead, got, rt.TotalRound, got-rt.TotalRound)
		}
		if rt.LLMCall <= 0 {
			t.Errorf("timing[%d].LLMCall = %v, expected > 0", i, rt.LLMCall)
		}
		// ToolExec should be > 0 because we executed exec_command or communicate.
		if rt.ToolExec <= 0 {
			t.Errorf("timing[%d].ToolExec = %v, expected > 0", i, rt.ToolExec)
		}
	}
	// Both ends of a phase come from the session's clock, so the rounds cannot
	// outlast it.
	if moved := clk.Now().Sub(started); rounds > moved {
		t.Errorf("rounds took %v while the session's clock moved %v", rounds, moved)
	}
}

func TestRoundTimings_SerializesToJSON(t *testing.T) {
	t.Parallel()
	rt := events.RoundTimings{
		Round:        3,
		SystemPrompt: 5 * time.Millisecond,
		LLMCall:      100 * time.Millisecond,
		TotalRound:   120 * time.Millisecond,
	}
	data, err := json.Marshal(rt)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if m["round"] != float64(3) {
		t.Errorf("round = %v, want 3", m["round"])
	}
	// Durations serialize as nanoseconds (time.Duration is int64).
	if m["system_prompt_ns"] != float64(5*time.Millisecond) {
		t.Errorf("system_prompt_ns = %v, want %v", m["system_prompt_ns"], float64(5*time.Millisecond))
	}
}

func BenchmarkRoundOverhead(b *testing.B) {
	dir := b.TempDir()

	const nToolRounds = 3
	const mockLatency = 10 * time.Millisecond

	c := llm.NewClient()

	// Build steps: nToolRounds-1 shell calls + 1 communicate call per benchmark iteration.
	// The adapter resets via b.N outer loop creating fresh sessions.
	makeSteps := func() []func(req llm.Request) llm.Response {
		steps := make([]func(req llm.Request) llm.Response, 0, nToolRounds)
		for i := range nToolRounds - 1 {
			id := "s" + string(rune('0'+i))
			steps = append(steps, func(req llm.Request) llm.Response {
				return agenttest.ToolCallResponse(shellToolCall(id))
			})
		}
		steps = append(steps, func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(agenttest.CommunicateCall("c1", "done"))
		})
		return steps
	}

	adapter := &benchAdapter{
		name:    "openai",
		latency: mockLatency,
	}
	c.Register(adapter)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Reset adapter for each iteration.
		adapter.script.Reset(makeSteps())

		sess, err := agent.NewSession(c, agent.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), agent.SessionConfig{})
		if err != nil {
			b.Fatalf("NewSession: %v", err)
		}

		// Drain events to prevent blocking.
		go func() {
			for range sess.Events() {
			}
		}()

		ctx := context.Background()
		_, err = sess.ProcessInput(ctx, "benchmark task", nil)
		if err != nil {
			b.Fatalf("ProcessInput: %v", err)
		}
		sess.Close()
	}
	b.StopTimer()

	// Report per-round overhead: (total - mock LLM latency) / rounds.
	totalTime := b.Elapsed()
	totalRounds := int64(b.N) * nToolRounds
	totalMockLatency := time.Duration(totalRounds) * mockLatency
	overhead := max(totalTime-totalMockLatency, 0)
	perRound := overhead / time.Duration(totalRounds)
	b.ReportMetric(float64(perRound.Microseconds()), "us/round-overhead")
}

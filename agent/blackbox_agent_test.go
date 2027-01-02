package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/server"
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
// reads is never empty however little work it holds. Its waits are the real
// clock's.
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
		// Both rounds reached the model and ran a tool, so each measured every
		// phase, those that only hand over cached work included.
		var named time.Duration
		for _, phase := range []struct {
			name string
			took time.Duration
		}{
			{"SystemPrompt", rt.SystemPrompt},
			{"ContextMgmt", rt.ContextMgmt},
			{"HistoryExpand", rt.HistoryExpand},
			{"ToolDefs", rt.ToolDefs},
			{"RequestBuild", rt.RequestBuild},
			{"LLMCall", rt.LLMCall},
			{"ToolExec", rt.ToolExec},
			{"Persistence", rt.Persistence},
			{"AfterAction", rt.AfterAction},
		} {
			// A phase that ends on another clock than it started on does not
			// fit in its round.
			if phase.took <= 0 || phase.took > rt.TotalRound {
				t.Errorf("timing[%d].%s = %v, expected > 0 and at most TotalRound %v", i, phase.name, phase.took, rt.TotalRound)
			}
			named += phase.took
		}
		// LoopOverhead is the residual after every named phase, so the named
		// phases plus it must reconstruct the round exactly. A phase that is
		// measured but not subtracted leaves the sum apart by its own
		// duration, which is what keeps request assembly out of the overhead.
		if got := named + rt.LoopOverhead; got != rt.TotalRound {
			t.Errorf("timing[%d]: named phases %v + LoopOverhead %v = %v, want TotalRound %v (unaccounted %v)",
				i, named, rt.LoopOverhead, got, rt.TotalRound, got-rt.TotalRound)
		}
		// Phases do not overlap, so together they fit in their round.
		if rt.LoopOverhead < 0 {
			t.Errorf("timing[%d].LoopOverhead = %v, expected >= 0", i, rt.LoopOverhead)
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

// NewSession wires together the four things a session needs: an [llm.Client]
// (the transport), a [agent.Profile] (selects the model and its
// provider-specific behavior), an [execenv.ExecutionEnvironment] (where tools
// run), and a [agent.SessionConfig].
//
// This example only builds and tears down the session; driving a real turn with
// [agent.Session.ProcessInput] requires a provider adapter registered on the
// client and a network connection.
func ExampleNewSession() {
	client := llm.NewClient()
	profile := agent.NewOpenAIProfile("gpt-5.2")
	env := execenv.NewLocalExecutionEnvironment("/path/to/project")

	cfg := agent.SessionConfig{
		MaxToolRoundsPerInput: 50,
		ReasoningEffort:       "medium",
	}

	sess, err := agent.NewSession(client, profile, env, cfg)
	if err != nil {
		fmt.Println("error:", err)
		return
	}

	// A real caller would drive the session with sess.ProcessInput (see the doc
	// comment above for why this example stops at construction) and would defer
	// sess.Close() to release resources. Here we close it directly.
	sess.Close()
}

// Session.Events returns a channel of [events.SessionEvent] values reporting a
// turn as it happens. Range over it from a separate goroutine to render
// progress live; each event carries an [events.EventKind] and a typed payload.
// The channel closes when [agent.Session.Close] is called.
func ExampleSession_Events() {
	var sess *agent.Session // obtained from agent.NewSession

	go func() {
		for ev := range sess.Events() {
			switch ev.Kind {
			case events.EventAssistantTextDelta:
				// Incremental assistant text.
				if d, ok := ev.Data.(events.AssistantTextDeltaData); ok {
					fmt.Print(d.Delta)
				}
			case events.EventToolCallStart:
				if d, ok := ev.Data.(events.ToolCallStartData); ok {
					fmt.Printf("\n[tool] %s\n", d.ToolName)
				}
			case events.EventSessionEnd:
				return
			}
		}
	}()
}

// The transcript schema types are plain structs that describe the on-disk
// JSONL transcript. A [transcript.Header] is the first line of the file,
// and each subsequent [schema.Turn] is a typed history item. [schema.NewTurn]
// stamps the current time.
func ExampleNewTurn() {
	header := transcript.Header{
		SessionID: "sess-123",
		ProfileID: "openai/gpt-5.2",
		Model:     "gpt-5.2",
	}

	turn := schema.NewTurn(schema.TurnUserInput, llm.User("Summarize main.go."))

	fmt.Println(header.SessionID, turn.Kind)
	// Output: sess-123 USER_INPUT
}

// Only the execution frontier is under test. Unused display facets are empty,
// while execution, queue, metadata and work values come from the real runtime.
type frontierWireSource struct{ s *agent.Session }

func (s frontierWireSource) LatestExecutionTurnID() string { return s.s.LatestExecutionTurnID() }
func (s frontierWireSource) ContextStatus() (server.ContextMetrics, float64) {
	return server.ContextMetrics{}, 0
}
func (s frontierWireSource) DetailedStatus() server.DetailedStatus { return server.DetailedStatus{} }
func (s frontierWireSource) ClientMutationProjectionSnapshot() (appwire.QueueState, []appwire.PendingMutation, uint64) {
	return s.s.ClientMutationProjectionSnapshot()
}
func (s frontierWireSource) TaskAggregate() *appwire.TaskAggregate { return nil }
func (s frontierWireSource) WorkMetrics() (int64, *appwire.EvenerUsage, int64) {
	return s.s.WorkMillisSnapshot(), nil, s.s.ActiveTurnStartedAtMillis()
}
func (s frontierWireSource) PendingAskSnapshot() (*appwire.PendingQuestion, *appwire.PendingAskState) {
	return s.s.PendingAskSnapshot()
}

func (s frontierWireSource) AwaitingAnswerState() (bool, string)                      { return s.s.AwaitingAnswerState() }
func (s frontierWireSource) FailedToolCalls() (int, bool)                             { return s.s.FailedToolCallsSnapshot() }
func (s frontierWireSource) RestingFailure() *appwire.ThreadFailure                   { return nil }
func (s frontierWireSource) PendingEscalations() []appwire.SandboxEscalationRequested { return nil }
func (s frontierWireSource) ReasoningInfo() (string, []string, bool, string) {
	return "", nil, false, ""
}
func (s frontierWireSource) VisionModel() string             { return s.s.VisionModel() }
func (s frontierWireSource) SessionMeta() schema.SessionMeta { return s.s.Meta() }

func newFrontierWire(t *testing.T, s *agent.Session) (*server.Server, func(bool) appwire.ThreadHistoryReadResponse, func() []events.SessionEvent) {
	t.Helper()
	srv := server.NewServer(server.ServerConfig{})
	t.Cleanup(srv.Close)
	prepared, err := server.PrepareAppIdentityForRef("local", s.ID(), "local:"+s.ID(), s.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	srv.WireTranscriptHistory(s)
	srv.ReplaceAppIdentity(prepared.WithRecordedLength(s.TranscriptRecordedLength()).WithBootGeneration("1"), nil)
	srv.SetThreadEnvelopeSource(frontierWireSource{s: s})
	// While the producer is held, drain every queued real event through Bridge.
	// The first-record backstop is withheld so it cannot mask an early goal row.
	drain := func() []events.SessionEvent {
		var recorded []events.SessionEvent
		if len(s.Events()) == cap(s.Events()) {
			t.Error("fixture filled the event buffer before its controlled drain")
		}
		for {
			select {
			case ev, open := <-s.Events():
				if !open {
					return recorded
				}
				if ev.Kind == events.EventExecutionFirstRecorded {
					recorded = append(recorded, ev)
				} else {
					server.BridgeEvent(srv, ev, nil)
				}
			default:
				return recorded
			}
		}
	}
	s.SetExecutionStartedFunc(func(id string) {
		drain()
		srv.SetProcessingTurn(id)
	})
	conn := srv.AppServer().NewConnection("goal-gap-wire")
	response := conn.HandleMessage(t.Context(), appwire.RequestMessage(appwire.NewIntID(1), appwire.MethodInitialize,
		appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}))
	if response.Kind() != appwire.MessageResponse {
		t.Fatalf("initialization outcome = %v", response.Kind())
	}
	read := func(includeTurns bool) appwire.ThreadHistoryReadResponse {
		t.Helper()
		message := conn.HandleMessage(t.Context(), appwire.RequestMessage(appwire.NewIntID(2), appwire.MethodThreadHistoryRead,
			appwire.ThreadReadParams{Ref: "local:" + s.ID(), IncludeTurns: includeTurns}))
		if message.Kind() != appwire.MessageResponse {
			t.Fatalf("versioned read outcome = %+v", message)
		}
		encoded, err := json.Marshal(message.Response.Result)
		if err != nil {
			t.Fatal(err)
		}
		var result appwire.ThreadHistoryReadResponse
		if err := json.Unmarshal(encoded, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	drain()
	return srv, read, drain
}

func awaitFrontierWireBarrier(t *testing.T, entered <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("frontier producer did not reach its barrier")
	}
}

func TestGoalContinuationFrontierWireAcrossEmitToRecordGap(t *testing.T) {
	t.Parallel()
	h := agent.NewFrontierGoalWireHarness(t)
	s := h.Session
	_, read, drain := newFrontierWire(t, s)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		_, err := s.ProcessInput(t.Context(), "opaque-goal-input", nil)
		done <- err
	}()
	t.Cleanup(func() { h.ResumeRecord(); h.ResumeProvider(); <-done })
	awaitFrontierWireBarrier(t, h.RecordEntered)
	previous := s.LatestExecutionTurnID()
	if previous == "" {
		t.Fatal("goal fixture recorded no previous execution")
	}
	drain()
	if metadata := read(false); metadata.LatestExecutionTurnID != previous {
		t.Fatalf("pre-record metadata frontier = %q, previous = %q", metadata.LatestExecutionTurnID, previous)
	}
	h.ResumeRecord()
	awaitFrontierWireBarrier(t, h.ProviderEntered)
	drain()
	metadata, history := read(false), read(true)
	if history.LatestExecutionTurnID == "" || history.LatestExecutionTurnID == previous {
		t.Fatalf("held goal history did not advance: previous = %q, history = %q", previous, history.LatestExecutionTurnID)
	}
	if metadata.LatestExecutionTurnID != history.LatestExecutionTurnID {
		t.Errorf("held goal metadata = %q, recorded history = %q", metadata.LatestExecutionTurnID, history.LatestExecutionTurnID)
	}
	h.ResumeProvider()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.Close()
	drain()
}

func TestExecutionFrontierFirstPersistWireBeforeAndAfterSignal(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"attention", "failed-read-back", "compaction"} {
		t.Run(mode, func(t *testing.T) {
			h := agent.NewFrontierAttentionWireHarness(t, mode)
			s := h.Session
			srv, read, drain := newFrontierWire(t, s)
			previous := s.LatestExecutionTurnID()
			done := make(chan error, 1)
			go func() {
				defer close(done)
				_, err := s.ProcessInputKind(t.Context(), "", nil, agent.EntryNotification)
				done <- err
			}()
			t.Cleanup(func() { h.ResumeProvider(); <-done })
			awaitFrontierWireBarrier(t, h.ProviderEntered)
			pending := drain()
			if got := read(false).LatestExecutionTurnID; previous == "" || got != previous {
				t.Fatalf("before-signal metadata = %q, previous = %q", got, previous)
			}
			if mode != "compaction" {
				if got := read(true).LatestExecutionTurnID; got != previous {
					t.Fatalf("unrecorded attention execution moved history to %q", got)
				}
				err := h.AppendAttention()
				if mode == "failed-read-back" {
					if err == nil || h.ReadBackReads() != 2 {
						t.Fatalf("read-back fault not reached: reads = %d, error = %v", h.ReadBackReads(), err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				pending = append(pending, drain()...)
			}
			history := read(true)
			current := history.LatestExecutionTurnID
			if current == "" || current == previous || s.LatestExecutionTurnID() != current {
				t.Fatalf("first persisted execution did not advance: previous = %q, runtime = %q, history = %q", previous, s.LatestExecutionTurnID(), current)
			}
			if got := read(false).LatestExecutionTurnID; got != previous {
				t.Fatalf("another event masked the signal: metadata = %q, previous = %q", got, previous)
			}
			var signal *events.SessionEvent
			for _, ev := range pending {
				if data, ok := ev.Data.(events.ExecutionFirstRecordedData); ok && data.TurnID == current {
					snapshot := ev
					signal = &snapshot
				}
			}
			for signal == nil {
				select {
				case ev := <-s.Events():
					if data, ok := ev.Data.(events.ExecutionFirstRecordedData); ok {
						if data.TurnID == current {
							signal = &ev
						}
					} else {
						server.BridgeEvent(srv, ev, nil)
					}
				case <-time.After(30 * time.Second):
					t.Fatalf("recorded history = %q, metadata = %q, first-record signal absent", current, read(false).LatestExecutionTurnID)
				}
			}
			server.BridgeEvent(srv, *signal, nil)
			if got := read(false).LatestExecutionTurnID; got != current {
				t.Errorf("after-signal metadata = %q, history = %q", got, current)
			}
			h.ResumeProvider()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			s.Close()
			drain()
		})
	}
}

func TestExecutionFrontierResolutionProducersWire(t *testing.T) {
	t.Parallel()
	for _, producer := range []struct {
		name      string
		stabilize bool
	}{
		{name: "resolution-helper"},
		{name: "stop-stabilization", stabilize: true},
	} {
		for _, retained := range []bool{false, true} {
			name := producer.name + "/clean"
			if retained {
				name = producer.name + "/retained"
			}
			t.Run(name, func(t *testing.T) {
				h := agent.NewFrontierResolutionWireHarness(t, producer.stabilize, retained)
				s := h.Session
				srv, read, drain := newFrontierWire(t, s)
				previous := s.LatestExecutionTurnID()
				done := make(chan error, 1)
				go func() {
					defer close(done)
					_, err := s.ProcessInputKind(t.Context(), "", nil, agent.EntryNotification)
					done <- err
				}()
				t.Cleanup(func() { h.ResumeProvider(); <-done })
				awaitFrontierWireBarrier(t, h.ProviderEntered)
				pending := drain()
				current := h.RunningExecutionID()
				if previous == "" || current == "" || current == previous {
					t.Fatalf("held attention execution = %q, previous = %q", current, previous)
				}
				if metadata, history := read(false), read(true); metadata.LatestExecutionTurnID != previous || history.LatestExecutionTurnID != previous {
					t.Fatalf("unrecorded wake metadata/history = %q/%q, want previous %q", metadata.LatestExecutionTurnID, history.LatestExecutionTurnID, previous)
				}
				for _, turn := range h.RecordedTurns() {
					if turn.TurnID == current {
						t.Fatalf("wake recorded an entry before the resolution producer: kind=%s, span=%s", turn.Kind, turn.TurnKind)
					}
				}

				err := h.Produce()
				if retained {
					if !errors.Is(err, transcript.ErrRetainedUnsynced) {
						t.Fatalf("retained producer outcome = %v, want ErrRetainedUnsynced", err)
					}
					if syncs, truncate := h.FaultsRemaining(); syncs != 0 || truncate {
						t.Fatalf("fault face did not run: unspent Sync failures=%d, truncate failure=%t", syncs, truncate)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				wantReopens := int32(0)
				if producer.stabilize {
					wantReopens = 1
				}
				if got := h.ReopenCalls(); got != wantReopens {
					t.Fatalf("actual writer reopens = %d, want %d", got, wantReopens)
				}
				var execution []schema.Turn
				for _, turn := range h.RecordedTurns() {
					if turn.TurnID == current {
						execution = append(execution, turn)
					}
				}
				if len(execution) != 1 {
					t.Fatalf("held execution has %d recorded entries, want only the resolution", len(execution))
				}
				first := execution[0]
				if first.Kind != schema.TurnAttentionResolution || first.TurnKind != schema.TurnSpanExecution || first.OriginalOrdinal != nil {
					t.Fatalf("actual first record kind/span/copy = %s/%s/%v", first.Kind, first.TurnKind, first.OriginalOrdinal)
				}
				if resolution := first.AttentionResolution; resolution == nil || resolution.AttentionID != h.TargetAttentionID || resolution.Disposition != "discarded" || resolution.ResumeGeneration != 0 {
					t.Fatalf("actual resolution metadata = %+v", resolution)
				}

				// Observe every real event so retained-write diagnostics are not lost
				// inside the shared harness's convenience drain. First-record events
				// stay withheld until the previous/new wire disagreement is checked.
				seen := append([]events.SessionEvent(nil), pending...)
				observe := func(ev events.SessionEvent) {
					seen = append(seen, ev)
					if ev.Kind == events.EventExecutionFirstRecorded {
						pending = append(pending, ev)
					} else {
						server.BridgeEvent(srv, ev, nil)
					}
				}
				observeAvailable := func() {
					for {
						select {
						case ev, open := <-s.Events():
							if !open {
								return
							}
							observe(ev)
						default:
							return
						}
					}
				}
				observeAvailable()
				if metadata, history := read(false), read(true); metadata.LatestExecutionTurnID != previous || history.LatestExecutionTurnID != current || s.LatestExecutionTurnID() != current {
					t.Fatalf("before typed bridge metadata/history/runtime = %q/%q/%q, want previous/new %q/%q", metadata.LatestExecutionTurnID, history.LatestExecutionTurnID, s.LatestExecutionTurnID(), previous, current)
				}
				var signal *events.SessionEvent
				for signal == nil {
					for _, ev := range pending {
						if data, ok := ev.Data.(events.ExecutionFirstRecordedData); ok && data.TurnID == current {
							snapshot := ev
							signal = &snapshot
							break
						}
					}
					if signal != nil {
						break
					}
					select {
					case ev := <-s.Events():
						observe(ev)
					case <-time.After(30 * time.Second):
						t.Fatal("resolution committed without delivering its first-record event")
					}
				}
				server.BridgeEvent(srv, *signal, nil)
				if metadata, history := read(false), read(true); metadata.LatestExecutionTurnID != current || metadata.Thread.Evener.LatestExecutionTurnID != current || history.LatestExecutionTurnID != current {
					t.Fatalf("after actual typed bridge metadata/row/history = %q/%q/%q, want %q", metadata.LatestExecutionTurnID, metadata.Thread.Evener.LatestExecutionTurnID, history.LatestExecutionTurnID, current)
				}
				h.ResumeProvider()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				s.Close()
				observeAvailable()
				var signals, diagnostics int
				for _, ev := range seen {
					if data, ok := ev.Data.(events.ExecutionFirstRecordedData); ok && data.TurnID == current {
						signals++
					}
					if _, ok := ev.Data.(events.WarningData); ok {
						diagnostics++
					}
				}
				if signals != 1 {
					t.Fatalf("actual first-record events = %d, want one", signals)
				}
				if retained && !producer.stabilize && diagnostics == 0 {
					t.Fatal("retained resident resolution produced no warning event")
				}
				t.Logf("producer=%s retained=%t, first=ATTENTION_RESOLUTION execution, reopens=%d, signals=%d, warningEvents=%d", producer.name, retained, h.ReopenCalls(), signals, diagnostics)
			})
		}
	}
}

func TestExecutionFrontierSequenceNeverEntersEventJSON(t *testing.T) {
	t.Parallel()
	for _, sequence := range []uint64{0, 42} {
		start := events.SessionStartData{LatestExecutionTurnID: "turn_m520", LatestExecutionSequence: sequence}
		encoded, err := json.Marshal(start)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		if len(fields) != 3 || string(fields["latest_execution_turn_id"]) != `"turn_m520"` || string(fields["profile"]) != `""` || string(fields["model"]) != `""` {
			t.Fatalf("sequence=%d changed SessionStart JSON keys: %s", sequence, encoded)
		}
		pair, err := json.Marshal(events.ExecutionFrontier{TurnID: "turn_m520", Sequence: sequence})
		if err != nil || string(pair) != `{"turn_id":"turn_m520"}` {
			t.Fatalf("sequence=%d escaped pair: %s err=%v", sequence, pair, err)
		}
	}
}

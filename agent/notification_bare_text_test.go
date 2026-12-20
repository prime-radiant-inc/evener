package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestNotificationQuietYieldAndBareTextRetry(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := context.Background()

	bareStopResponse := func(text string) llm.Response {
		return llm.Response{
			Provider: "openai",
			Model:    "gpt-5.4",
			Message:  llm.Assistant(text),
			Finish:   llm.FinishReason{Reason: llm.FinishReasonStop},
		}
	}

	// Case 1a: Notification wake with zero prior tool activity yields quietly.
	var case1Step atomic.Int32
	adapter1 := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		case1Step.Add(1)
		return quietYieldResponse("quiet-1", `{"content":"no action needed","next":"log_quietly_and_end_turn"}`)
	})
	sess1 := newSession(t, withProfile(NewOpenAIProfile("gpt-5.4")), withAdapter(adapter1), withDir(dir), withStateDir(t.TempDir()))
	enqueueCompletedJobNotification(t, sess1, "job_notif_1")
	if _, err := sess1.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("Case 1a ProcessInputKind: %v", err)
	}
	if case1Step.Load() != 1 {
		t.Fatalf("Case 1a model calls = %d, want 1 (quiet yield)", case1Step.Load())
	}

	// Case 1b: Round-0 pre-tool context-length recovery advances loop index to round 1
	// while a subsequent quiet call still finishes idle.
	var case1bCalls atomic.Int32
	adapter1b := &scriptedStreamAdapter{
		provider: "openai",
		script: map[string]func(*llm.ChanStream){
			"gpt-5.4": func(st *llm.ChanStream) {
				n := case1bCalls.Add(1)
				if n == 1 {
					st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: llm.ErrorFromHTTPStatus("openai", 413, "context length exceeded", nil, nil)})
					return
				}
				resp := quietYieldResponse("quiet-413", `{"content":"no action needed","next":"log_quietly_and_end_turn"}`)
				st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &resp.Finish, Usage: &resp.Usage, Response: &resp})
			},
		},
	}
	sess1b := newSession(t, withProfile(NewOpenAIProfile("gpt-5.4")), withAdapter(adapter1b), withDir(dir), withStateDir(t.TempDir()))
	enqueueCompletedJobNotification(t, sess1b, "job_notif_1b")
	if _, err := sess1b.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("Case 1b ProcessInputKind: %v", err)
	}
	if case1bCalls.Load() != 2 {
		t.Fatalf("Case 1b model calls = %d, want 2 (1 context-length recovery + 1 quiet yield)", case1bCalls.Load())
	}

	// Interactive root notification bare text steers via no-tool-calls so the model calls communicate explicitly.
	adapterBare := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return bareStopResponse("Final answer after wake.")
		},
		func(llm.Request) llm.Response {
			return agenttest.FinalResponse("Final answer after wake.")
		},
	)
	sessBare := newSession(t, withAdapter(adapterBare), withStateDir(t.TempDir()))
	enqueueCompletedJobNotification(t, sessBare, "job_bare_first")
	if reply, err := sessBare.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil || reply != "Final answer after wake." {
		t.Fatalf("interactive root notification = (%q, %v), want %q", reply, err, "Final answer after wake.")
	}
	if got := len(adapterBare.Requests()); got != 2 || sessBare.quietlyYielded() || !sessBare.communicated() {
		t.Fatalf("requests=%d quiet=%t communicated=%t, want 2/false/true", len(adapterBare.Requests()), sessBare.quietlyYielded(), sessBare.communicated())
	}
	var bareSteers int
	for _, turn := range transcriptTurnsOf(t, sessBare) {
		if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindNoToolCalls {
			bareSteers++
		}
	}
	if bareSteers != 1 {
		t.Fatalf("interactive root notification bareSteers = %d, want 1", bareSteers)
	}

	// Interactive root notification bare text while another background job still runs also steers to explicit communicate.
	envHeld := newHeldJobEnvironment(t.TempDir())
	t.Cleanup(envHeld.releaseJob)
	adapterHeld := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "bg-held", Name: "shell", Arguments: json.RawMessage(`{"command":"go test","mode":"background"}`)})
		},
		func(llm.Request) llm.Response {
			return quietYieldResponse("quiet-held", `{"content":"waiting on held job","next":"log_quietly_and_end_turn"}`)
		},
		func(llm.Request) llm.Response {
			return bareStopResponse("Still waiting on running job.")
		},
		func(llm.Request) llm.Response {
			return quietYieldResponse("quiet-held-2", `{"content":"still waiting on running job","next":"log_quietly_and_end_turn"}`)
		},
	)
	sessHeld := newSession(t, withEnv(envHeld), withAdapter(adapterHeld), withStateDir(t.TempDir()))
	if _, err := sessHeld.ProcessInput(ctx, "start background job", nil); err != nil {
		t.Fatal(err)
	}
	enqueueCompletedJobNotification(t, sessHeld, "job_held_notif")
	if _, err := sessHeld.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	if got := len(adapterHeld.Requests()); got != 4 || !sessHeld.quietlyYielded() || sessHeld.communicated() {
		t.Fatalf("held job requests=%d quiet=%t communicated=%t, want 4/true/false", len(adapterHeld.Requests()), sessHeld.quietlyYielded(), sessHeld.communicated())
	}
	var heldNoToolSteers int
	for _, turn := range transcriptTurnsOf(t, sessHeld) {
		if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindNoToolCalls {
			heldNoToolSteers++
		}
	}
	if heldNoToolSteers != 1 {
		t.Fatalf("notification bare text while live job ran heldNoToolSteers = %d, want 1", heldNoToolSteers)
	}

	// Case 2: Notification wake executes a tool on round 0, then gets cut off with FinishReasonLength
	// on bare text -> must NOT quiet-park; must steer via handleNoToolCalls and complete on communicate.
	var case2Step atomic.Int32
	markerPath := filepath.Join(dir, "step1.txt")
	adapter2 := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		case2Step.Add(1)
		args, _ := json.Marshal(map[string]any{
			"file_path": markerPath,
			"content":   "step1",
			"intent":    "Writing step1",
		})
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: "w1", Name: "write_file", Arguments: args})
	}, func(req llm.Request) llm.Response {
		case2Step.Add(1)
		return llm.Response{
			Provider: "openai",
			Model:    "gpt-5.4",
			Message:  llm.Assistant("Truncated prose after running a tool."),
			Finish:   llm.FinishReason{Reason: llm.FinishReasonLength},
		}
	}, func(req llm.Request) llm.Response {
		case2Step.Add(1)
		return agenttest.FinalResponse("Completed wake work.")
	})
	sess2 := newSession(t, withProfile(NewOpenAIProfile("gpt-5.4")), withAdapter(adapter2), withDir(dir), withStateDir(t.TempDir()))
	enqueueCompletedJobNotification(t, sess2, "job_notif_2")
	if _, err := sess2.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("Case 2 ProcessInputKind: %v", err)
	}
	if case2Step.Load() != 3 {
		t.Fatalf("Case 2 model calls = %d, want 3 (tool -> bare-text steered -> communicate)", case2Step.Load())
	}
	if got, err := os.ReadFile(markerPath); err != nil || string(got) != "step1" {
		t.Fatalf("Case 2 marker file = (%q, %v), want (%q, nil)", string(got), err, "step1")
	}
}

func TestNotificationBareTextRetryAllowsQuietYield(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return bareTextResponse("check passed", llm.FinishReasonStop)
		},
		func(llm.Request) llm.Response {
			return quietYieldResponse("quiet-after-steer", `{"content":"check passed; no action needed","next":"log_quietly_and_end_turn"}`)
		},
	)
	s := newSession(t, withAdapter(adapter), withStateDir(t.TempDir()))
	evs, mu, done := collectEvents(s)
	enqueueCompletedJobNotification(t, s, "successful-check")
	reply, err := s.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification)
	if err != nil || reply != "" {
		t.Fatalf("notification reply = (%q, %v), want quiet yield", reply, err)
	}
	if got := len(adapter.Requests()); got != 2 {
		t.Fatalf("model requests = %d, want 2 (bare text + steered quiet yield)", got)
	}
	if !s.quietlyYielded() || s.communicated() {
		t.Fatalf("quietlyYielded=%v communicated=%v, want quiet yield without report", s.quietlyYielded(), s.communicated())
	}
	var noToolSteers int
	for _, turn := range transcriptTurnsOf(t, s) {
		if turn.Kind == schema.TurnSteering && turn.SteeringKind == events.SteeringKindNoToolCalls {
			noToolSteers++
		}
	}
	if noToolSteers != 1 {
		t.Fatalf("no-tool-call steering turns = %d, want 1", noToolSteers)
	}
	if got := s.State(); got != SessionIdle {
		t.Fatalf("state = %s, want idle", got)
	}
	s.Close()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if got := len(communicateEventsIn(*evs)); got != 0 {
		t.Fatalf("communicate events = %d, want 0 on quiet notification", got)
	}
}

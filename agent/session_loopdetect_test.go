package agent

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestLoopSignature_StripsIntentDescriptionAndCanonicalizesKeyOrder(t *testing.T) {
	t.Parallel()

	jittered := []string{
		`{"command":"ls -la","intent":"first try","description":"list"}`,
		`{"description":"second try","command":"ls -la","intent":"try again"}`,
		`{"intent":"only intent", "command": "ls -la"}`,
		`{"command":"ls -la"}`,
		`{ "description" : "fifth", "command" : "ls -la" }`,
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

	// Semantic argument changes and nested description fields remain distinct.
	diffCmd := loopToolSignature("shell", json.RawMessage(`{"command":"pwd","intent":"first try"}`))
	if diffCmd == sigs[0] {
		t.Fatalf("different command collapsed to %q", sigs[0])
	}
	nestedA := loopToolSignature("task_list", json.RawMessage(`{"add":[{"description":"first","prompt":"p"}]}`))
	nestedB := loopToolSignature("task_list", json.RawMessage(`{"add":[{"description":"second","prompt":"p"}]}`))
	if nestedA == nestedB {
		t.Fatalf("nested description collapsed: %q == %q", nestedA, nestedB)
	}

	// Non-object and malformed JSON fall back without panicking.
	for _, raw := range []string{"", "null", "[]", `{"command":`, `{"command":"ls"}{"x":1}`} {
		if got := loopToolSignature("shell", json.RawMessage(raw)); got == "" {
			t.Fatalf("empty signature for %q", raw)
		}
	}
}

func TestSession_LoopDetection_CatchesIntentAndDescriptionJitter(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	jittered := []string{
		`{"command":"pwd","intent":"check dir 1","description":"run 1"}`,
		`{"description":"run 2","command":"pwd","intent":"check dir 2"}`,
		`{"intent":"check dir 3","command":"pwd"}`,
		`{ "description" : "run 4", "command" : "pwd" }`,
	}
	steps := make([]func(llm.Request) llm.Response, 0, len(jittered)+1)
	for i, raw := range jittered {
		call := llm.ToolCallData{
			ID:        "c" + string(rune('1'+i)),
			Name:      "shell",
			Arguments: json.RawMessage(raw),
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
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		EnableLoopDetection:   &enable,
		LoopDetectionWindow:   4,
		MaxToolRoundsPerInput: 10,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if _, err := sess.ProcessInput(tripwireCtx(t), "loop", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	sess.mu.Lock()
	detections := sess.loopDetectionCount
	hist := append([]schema.Turn(nil), sess.history...)
	sess.mu.Unlock()
	sess.Close()

	if detections != 1 {
		t.Fatalf("loopDetectionCount = %d, want 1", detections)
	}
	foundSteerTurn := false
	for _, tr := range hist {
		if tr.Kind == schema.TurnSteering && tr.SteeringKind == events.SteeringKindLoopDetected {
			foundSteerTurn = true
		}
	}
	if !foundSteerTurn {
		t.Fatal("expected TurnSteering with SteeringKindLoopDetected in session history")
	}
}

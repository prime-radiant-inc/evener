package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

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

	enable := true
	sess := newSession(t, withDir(dir), withSteps(steps...), withConfig(SessionConfig{
		EnableLoopDetection:   &enable,
		LoopDetectionWindow:   4,
		MaxToolRoundsPerInput: 10,
	}))
	if _, err := sess.ProcessInput(tripwireCtx(t), "loop", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.mu.Lock()
	detections := sess.loopDetectionCount
	sess.mu.Unlock()
	if detections != 1 {
		t.Fatalf("loopDetectionCount = %d, want 1", detections)
	}
	for _, tr := range sessionHistory(sess) {
		if tr.Kind == schema.TurnSteering && tr.SteeringKind == events.SteeringKindLoopDetected {
			return
		}
	}
	t.Fatal("missing loop-detected steering turn")
}

// Each input reads one file per round. Only the files in present exist.
func loopDetectionSession(t *testing.T, cfg SessionConfig, present []string, inputs ...[]string) []string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range present {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var steps []func(llm.Request) llm.Response
	for _, reads := range inputs {
		for _, name := range reads {
			response := readFileToolCall(fmt.Sprintf("call%d", len(steps)), filepath.Join(dir, name))
			steps = append(steps, func(llm.Request) llm.Response { return response })
		}
		steps = append(steps, func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	}
	cfg.MaxToolRoundsPerInput = 30
	cfg.ReasoningEffort = "low"
	sess := newSession(t, withDir(dir), withSteps(steps...), withConfig(cfg), withStateDir(t.TempDir()))
	collect := drainEventsLossless(sess)
	for i := range inputs {
		if _, err := sess.ProcessInput(tripwireCtx(t), "read", nil); err != nil {
			t.Fatalf("ProcessInput %d: %v", i, err)
		}
	}
	sess.mu.Lock()
	effort, detections := sess.cfg.ReasoningEffort, sess.loopDetectionCount
	sess.mu.Unlock()
	var steering, messages []string
	for _, tr := range sess.hydrateResidentTurns(func(tr schema.Turn) bool {
		return tr.Kind == schema.TurnSteering && tr.SteeringKind == events.SteeringKindLoopDetected
	}) {
		steering = append(steering, tr.Message.Text())
	}
	sess.Close()
	for _, ev := range collect() {
		if ev.Kind == events.EventLoopDetection {
			messages = append(messages, ev.Data.(events.LoopDetectionData).Message)
		}
	}
	if detections != len(messages) || !slices.Equal(steering, messages) {
		t.Fatalf("detections = %d, history = %q, events = %q", detections, steering, messages)
	}
	if effort != cfg.ReasoningEffort {
		t.Fatalf("reasoning effort = %q, want %q", effort, cfg.ReasoningEffort)
	}
	return messages
}

func TestLoopDetection_MixedWindowKeepsStuckEscalation(t *testing.T) {
	t.Parallel()
	reads := []string{"absent.txt", "present.txt", "absent.txt", "present.txt", "absent.txt", "present.txt"}
	messages := loopDetectionSession(t, SessionConfig{LoopDetectionWindow: 6}, []string{"present.txt"}, reads, reads)
	if len(messages) != 2 || messages[0] == messages[1] || strings.Contains(strings.Join(messages, "\n"), reads[0]) {
		t.Fatalf("expected distinct escalation tiers without a failure excerpt, got %q", messages)
	}
}

func TestLoopDetection_AllFailingWindowGetsStructuralIntervention(t *testing.T) {
	t.Parallel()
	reads := slices.Repeat([]string{"absent.txt"}, 10)
	messages := loopDetectionSession(t, SessionConfig{LoopDetectionWindow: 6}, nil, reads[:6])
	if len(messages) != 1 || !strings.Contains(messages[0], reads[0]) {
		t.Fatalf("expected the failed read in the intervention, got %q", messages)
	}
	t.Run("default window starts fresh on each input", func(t *testing.T) {
		messages := loopDetectionSession(t, SessionConfig{}, nil, reads[:9], reads)
		if len(messages) != 1 || !strings.Contains(messages[0], reads[0]) {
			t.Fatalf("expected one intervention after ten calls in one input, got %q", messages)
		}
	})
	t.Run("disabled", func(t *testing.T) {
		enabled := false
		if got := loopDetectionSession(t, SessionConfig{EnableLoopDetection: &enabled}, nil, reads); len(got) != 0 {
			t.Fatalf("disabled loop warnings = %q", got)
		}
	})
}

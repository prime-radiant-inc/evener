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
	"primeradiant.com/evener/agent/internal/turn"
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
	steps = append(steps, replyStep("done"))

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

// Each input reads one file per round. Only the files in present exist. When
// afterInput is set, it observes the configured effort and detection count
// after each input.
func loopDetectionSession(t *testing.T, cfg SessionConfig, present []string, afterInput func(input int, effort string, detections int), inputs ...[]string) (messages []string, lastReadError string) {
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
			steps = append(steps, fixedStep(response))
		}
		steps = append(steps, replyStep("done"))
	}
	cfg.MaxToolRoundsPerInput = 30
	sess := newSession(t, withDir(dir), withSteps(steps...), withConfig(cfg), withStateDir(t.TempDir()))
	collect := drainEventsLossless(sess)
	for i := range inputs {
		if _, err := sess.ProcessInput(tripwireCtx(t), "read", nil); err != nil {
			t.Fatalf("ProcessInput %d: %v", i, err)
		}
		if afterInput != nil {
			sess.mu.Lock()
			effort, detections := sess.cfg.ReasoningEffort, sess.loopDetectionCount
			sess.mu.Unlock()
			afterInput(i, effort, detections)
		}
	}
	sess.mu.Lock()
	effort, detections := sess.cfg.ReasoningEffort, sess.loopDetectionCount
	sess.mu.Unlock()
	var steering []string
	for _, tr := range sess.hydrateResidentTurns(func(tr schema.Turn) bool {
		return tr.Kind == schema.TurnSteering && tr.SteeringKind == events.SteeringKindLoopDetected
	}) {
		steering = append(steering, tr.Message.Text())
	}
	sess.Close()
	for _, ev := range collect() {
		switch ev.Kind {
		case events.EventToolCallEnd:
			if end := ev.Data.(events.ToolCallEndData); end.ToolName == "read_file" {
				lastReadError = end.Error
			}
		case events.EventLoopDetection:
			messages = append(messages, ev.Data.(events.LoopDetectionData).Message)
		}
	}
	if detections != len(messages) || !slices.Equal(steering, messages) {
		t.Fatalf("detections = %d, history = %q, events = %q", detections, steering, messages)
	}
	if effort != cfg.ReasoningEffort {
		t.Fatalf("reasoning effort = %q, want %q", effort, cfg.ReasoningEffort)
	}
	return messages, lastReadError
}

func TestLoopDetection_MixedWindowKeepsStuckEscalation(t *testing.T) {
	t.Parallel()
	reads := []string{"absent.txt", "present.txt", "absent.txt", "present.txt", "absent.txt", "present.txt"}
	messages, _ := loopDetectionSession(t, SessionConfig{ReasoningEffort: "low", LoopDetectionWindow: 6}, []string{"present.txt"}, nil, reads, reads)
	want := []string{turn.StuckEscalation(1), turn.StuckEscalation(2)}
	if !slices.Equal(messages, want) || messages[0] == messages[1] {
		t.Fatalf("expected escalation tiers one and two in order, got %q", messages)
	}
}

// TestStuckEscalation_DoesNotChangeReasoningEffort: loop detection steers the
// model, but it must not silently raise the session's reasoning effort. The
// configured effort survives every detection tier.
func TestStuckEscalation_DoesNotChangeReasoningEffort(t *testing.T) {
	t.Parallel()
	for _, effort := range []string{"", "low", "medium", "high", "xhigh", "max"} {
		t.Run("effort="+effort, func(t *testing.T) {
			t.Parallel()
			reads := slices.Repeat([]string{"present.txt"}, 4)
			messages, _ := loopDetectionSession(t, SessionConfig{
				ReasoningEffort:     effort,
				LoopDetectionWindow: 4,
			}, []string{"present.txt"}, func(input int, gotEffort string, detections int) {
				if detections != input+1 {
					t.Fatalf("after detection tier %d: loopDetectionCount = %d, want %d", input+1, detections, input+1)
				}
				if gotEffort != effort {
					t.Fatalf("after detection tier %d: ReasoningEffort = %q, want %q (no hidden escalation)", input+1, gotEffort, effort)
				}
			}, reads, reads, reads)
			want := []string{turn.StuckEscalation(1), turn.StuckEscalation(2), turn.StuckEscalation(3)}
			if !slices.Equal(messages, want) {
				t.Fatalf("loop warnings = %q, want three escalation tiers in order", messages)
			}
			for i, message := range messages {
				if strings.TrimSpace(message) == "" {
					t.Fatalf("detection tier %d returned no steering", i+1)
				}
			}
		})
	}
}

func TestLoopDetection_AllFailingWindowGetsStructuralIntervention(t *testing.T) {
	t.Parallel()
	checkIntervention := func(t *testing.T, cfg SessionConfig, inputs ...[]string) {
		t.Helper()
		messages, lastReadError := loopDetectionSession(t, cfg, nil, nil, inputs...)
		window := inputs[len(inputs)-1]
		if !strings.Contains(lastReadError, window[len(window)-1]) {
			t.Fatalf("final read error = %q, want failure for %q", lastReadError, window[len(window)-1])
		}
		want := turn.FailureLoopIntervention(turn.FailureLoop{
			Window:  len(window),
			Tools:   []string{"read_file"},
			Excerpt: lastReadError,
		})
		if len(messages) != 1 || messages[0] != want {
			t.Fatalf("loop warnings = %q, want one intervention for the last %d reads with error %q", messages, len(window), lastReadError)
		}
	}
	checkIntervention(t, SessionConfig{ReasoningEffort: "low", LoopDetectionWindow: 6}, slices.Repeat([]string{"first.txt", "last.txt"}, 3))
	reads := slices.Repeat([]string{"absent.txt"}, 10)
	t.Run("default window starts fresh on each input", func(t *testing.T) {
		checkIntervention(t, SessionConfig{ReasoningEffort: "low"}, reads[:9], reads)
	})
	t.Run("disabled", func(t *testing.T) {
		enabled := false
		if got, _ := loopDetectionSession(t, SessionConfig{ReasoningEffort: "low", EnableLoopDetection: &enabled}, nil, nil, reads); len(got) != 0 {
			t.Fatalf("disabled loop warnings = %q", got)
		}
	})
}

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

// communicate checks for an abort when the call starts and again after it has
// parsed and validated the call, before it delivers anything: a session aborted
// at either point gets the abort back, and the message is neither announced nor
// captured as the terminal result.
func TestCommunicateAbortDeliversNothing(t *testing.T) {
	t.Parallel()
	for _, abortOnCheck := range []int{1, 2} {
		t.Run(fmt.Sprintf("check %d", abortOnCheck), func(t *testing.T) {
			t.Parallel()
			assertCommunicateAbortedOnCheck(t, abortOnCheck)
		})
	}
}

func assertCommunicateAbortedOnCheck(t *testing.T, abortOnCheck int) {
	t.Helper()
	abortErr := errors.New("session aborted")
	checks := 0
	delivered, captured := 0, 0
	deps := &toolDeps{
		emit:               func(events.EventData) {},
		deliverCommunicate: func(events.CommunicateData) error { delivered++; return nil },
		abort: func(context.Context) error {
			checks++
			if checks == abortOnCheck {
				return abortErr
			}
			return nil
		},
		drainSteering:   func() []steeringMessage { return nil },
		prependSteering: func([]steeringMessage) {},
		resultToolName:  func() string { return "communicate" },
		setCommunicateTerminal: func(context.Context, string, string, string, any) bool {
			captured++
			return true
		},
	}
	reg := tool.NewRegistry()
	if err := registerCommunicateTool(reg, deps); err != nil {
		t.Fatalf("registerCommunicateTool: %v", err)
	}
	raw, err := json.Marshal(map[string]any{"content": "all done", "next": tool.CommunicateNextSendAndEndTurn})
	if err != nil {
		t.Fatal(err)
	}

	result := reg.ExecuteCall(context.Background(), &agenttest.DenyEnv{}, llm.ToolCallData{
		ID: "communicate-1", Name: "communicate", Arguments: raw, Type: "function",
	})
	if !result.IsError || !errors.Is(result.Err, abortErr) {
		t.Fatalf("result = %#v, want the abort error", result)
	}
	if checks != abortOnCheck || delivered != 0 || captured != 0 {
		t.Fatalf("abort checks = %d, delivered = %d, captured = %d; want %d, 0, 0", checks, delivered, captured, abortOnCheck)
	}
}

package events

import (
	"reflect"
	"testing"
)

// TestCovNewEventPayloads covers public event payloads not exercised by the
// main event constructor table.
func TestCovNewEventPayloads(t *testing.T) {
	tests := []struct {
		name string
		data EventData
		want EventKind
	}{
		{"SessionNameChanged", SessionNameChangedData{Name: "new name", Source: "user"}, EventSessionNameChanged},
		{"ModelChanged", ModelChangedData{OldProvider: "old-provider", OldModel: "old-model", NewProvider: "new-provider", NewModel: "new-model", ReasoningEffortLevels: []string{"low", "high"}, SupportsReasoning: true, MarkerText: "model changed"}, EventModelChanged},
		{"NextModelChanged", NextModelChangedData{Provider: "openai", Model: "gpt-queued", ReasoningEffortLevels: []string{"low", "high"}, SupportsReasoning: true}, EventNextModelChanged},
		{"ReasoningEffortChanged", ReasoningEffortChangedData{ReasoningEffort: "high"}, EventReasoningEffortChanged},
		{"SandboxEscalationRequested", SandboxEscalationRequestedData{EscalationID: "esc_1", Mode: "workspace-write", Tool: "write_file", Kind: "write", DeniedPath: "/outside/file", Command: "write", OutputSoFar: "partial", PartiallyRan: true}, EventSandboxEscalationRequested},
		{"SandboxEscalationResolved", SandboxEscalationResolvedData{EscalationID: "esc_1"}, EventSandboxEscalationResolved},
		{"RoundStarted", RoundStartedData{RoundID: "r_1"}, EventRoundStarted},
		{"RoundEnded", RoundEndedData{RoundID: "r_1"}, EventRoundEnded},
		{"ExecutionStarted", ExecutionStartedData{TurnID: "t_1"}, EventExecutionStarted},
		{"ExecutionEnded", ExecutionEndedData{TurnID: "t_1", Status: "completed"}, EventExecutionEnded},
		{"SubLMUsage", SubLMUsageData{QueryID: "q_1", RequestedRoute: "fast", ActualRoute: "openai/gpt-mini", Status: "ok"}, EventSubLMUsage},
		{"CodeCallActivity", CodeCallActivityData{OuterCallID: "c_1", CellID: "cell_1", Kind: "phase", Name: "load", Intent: "load", Phase: "load", Status: "started"}, EventCodeCallActivity},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := KindOf(tc.data); got != tc.want {
				t.Fatalf("KindOf(%T) = %v, want %v", tc.data, got, tc.want)
			}
			event := New(tc.data)
			if event.Kind != tc.want {
				t.Fatalf("New(%T).Kind = %v, want %v", tc.data, event.Kind, tc.want)
			}
			if !reflect.DeepEqual(event.Data, tc.data) {
				t.Fatalf("New(%T).Data = %#v, want payload preserved as %#v", tc.data, event.Data, tc.data)
			}
		})
	}
}

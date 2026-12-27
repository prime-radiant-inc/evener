package events_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestSessionEventCarriesCausalProvenanceOnEnvelope(t *testing.T) {
	ev := events.New(events.CommunicateData{EndTurn: false, Message: "actually alpha marker"})
	ev.SessionID = "session_1"
	ev.Provenance = provenance.WithWatch(nil, "watch_A", "wg_1", "wd_1", "session_1", "caller")

	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}

	// Parse the envelope as a flat map to verify structural placement.
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(b, &envelope); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}

	// Provenance must be a non-null top-level key on the envelope.
	provRaw, ok := envelope["provenance"]
	if !ok {
		t.Fatalf("envelope missing top-level \"provenance\" key: %s", b)
	}
	if string(provRaw) == "null" {
		t.Fatalf("envelope \"provenance\" is null: %s", b)
	}

	// Verify the expected provenance fields appear inside the provenance JSON.
	ps := string(provRaw)
	for _, want := range []string{`"watch_id":"watch_A"`, `"watch_generation":"wg_1"`, `"delivery_id":"wd_1"`} {
		if !strings.Contains(ps, want) {
			t.Errorf("provenance JSON missing %s: %s", want, ps)
		}
	}

	// Data must NOT contain a "provenance" sub-key: provenance belongs on the
	// envelope, not the payload.
	dataRaw, ok := envelope["data"]
	if !ok {
		t.Fatalf("envelope missing \"data\" key: %s", b)
	}
	var dataMap map[string]json.RawMessage
	if err := json.Unmarshal(dataRaw, &dataMap); err != nil {
		t.Fatalf("unmarshal data: %v", err)
	}
	if _, hasProv := dataMap["provenance"]; hasProv {
		t.Fatalf("provenance must live on event envelope, not payload: %s", b)
	}
}

func TestNewDerivesCorrectKind(t *testing.T) {
	tests := []struct {
		name     string
		data     events.EventData
		wantKind events.EventKind
	}{
		{"SessionStart", events.SessionStartData{Profile: "test", Model: "m"}, events.EventSessionStart},
		{"SessionEnd", events.SessionEndData{Reason: "done"}, events.EventSessionEnd},
		{"UserInput", events.UserInputData{Text: "hello"}, events.EventUserInput},
		{"EnvironmentChanged", events.EnvironmentChangedData{WorkingDir: "/work/tree"}, events.EventEnvironmentChanged},
		{"AssistantTextStart", events.AssistantTextStartData{Model: "m"}, events.EventAssistantTextStart},
		{"AssistantTextDelta", events.AssistantTextDeltaData{Delta: "hi"}, events.EventAssistantTextDelta},
		{"AssistantTextEnd", events.AssistantTextEndData{Text: "done", Model: "m"}, events.EventAssistantTextEnd},
		{"AssistantTextReset", events.AssistantTextResetData{}, events.EventAssistantTextReset},
		{"ReasoningSummaryDelta", events.ReasoningSummaryDeltaData{Delta: "think", SummaryIndex: 1}, events.EventReasoningSummaryDelta},
		{"ToolCallStart", events.ToolCallStartData{ToolName: "t", CallID: "c"}, events.EventToolCallStart},
		{"ToolCallOutputDelta", events.ToolCallOutputDeltaData{ToolName: "t", CallID: "c", Delta: "d"}, events.EventToolCallOutputDelta},
		{"ToolCallEnd", events.ToolCallEndData{ToolName: "t", CallID: "c"}, events.EventToolCallEnd},
		{"SteeringInjected", events.SteeringInjectedData{Text: "go"}, events.EventSteeringInjected},
		{"QueueChanged", events.QueueChangedData{Depth: 2}, events.EventQueueChanged},
		{"TurnLimit", events.TurnLimitData{MaxTurns: 10}, events.EventTurnLimit},
		{"LoopDetection", events.LoopDetectionData{Message: "loop"}, events.EventLoopDetection},
		{"Communicate", events.CommunicateData{EndTurn: false, Message: "msg"}, events.EventCommunicate},
		{"SkillActivated", events.SkillActivatedData{Name: "skill"}, events.EventSkillActivated},
		{"ContextCompaction", events.ContextCompactionData{Layer: "layer"}, events.EventContextCompaction},
		{"CompactionTurn", events.CompactionTurnData{Kind: "k", Text: "t"}, events.EventCompactionTurn},
		{"Warning", events.WarningData{Message: "warn"}, events.EventWarning},
		{"Error", events.ErrorData{Error: "err"}, events.EventError},
		{"JobStarted", events.JobStartedData{JobID: "j", JobType: "t"}, events.EventJobStarted},
		{"JobFinished", events.JobFinishedData{JobID: "j", JobType: "t", Status: "done", Reason: "r"}, events.EventJobFinished},
		{"DelegateUpdated", events.DelegateUpdatedData{DelegateID: "dlg_1"}, events.EventDelegateUpdated},
		{"PluginLoaded", events.PluginLoadedData{Name: "p", Dir: "/p"}, events.EventPluginLoaded},
		{"HookStart", events.HookStartData{Event: "e", HookType: "t", Matcher: "m", PluginName: "p"}, events.EventHookStart},
		{"HookEnd", events.HookEndData{Event: "e", HookType: "t", Matcher: "m", PluginName: "p", ExitCode: 0}, events.EventHookEnd},
		{"ForkSummary", events.ForkSummaryData{Turn: 1}, events.EventForkSummary},
		{"PromptLoaded", events.PromptLoadedData{Label: "l", Size: 1}, events.EventPromptLoaded},
		{"RoundTimings", events.RoundTimings{Round: 1}, events.EventRoundTimings},
		{"GoalContinuation", events.GoalContinuationData{Text: "continue"}, events.EventGoalContinuation},
		{"GoalEnded", events.GoalEndedData{Status: "done", Iterations: 1}, events.EventGoalEnded},
		{"GoalUpdated", events.GoalUpdatedData{Goal: &events.GoalStateData{Objective: "ship", Status: "active"}}, events.EventGoalUpdated},
		{"SubLMUsage", events.SubLMUsageData{
			QueryID:        "q-1",
			AttemptGroupID: "ag-1",
			CellID:         "cell-1",
			OuterCallID:    "call-1",
			RequestedRoute: "fast",
			ActualRoute:    "openai/gpt-mini",
			Usage:          llm.Usage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15},
			DurationMS:     25,
			Status:         "ok",
		}, events.EventSubLMUsage},
		{"CodeCallActivity", events.CodeCallActivityData{
			OuterCallID: "call-1",
			CellID:      "cell-1",
			Kind:        "phase",
			Name:        "load",
			Intent:      "load",
			Phase:       "load",
			Status:      "started",
		}, events.EventCodeCallActivity},
		{"SessionActivityChanged", events.SessionActivityChangedData{ThreadID: "parent", SessionID: "parent", Ref: "local:parent", Resources: []appwire.SessionActivityResource{appwire.SessionActivityResourceSummary, appwire.SessionActivityResourceWatches}}, events.EventSessionActivityChanged},
		{"SessionNameChanged", events.SessionNameChangedData{Name: "new name", Source: "user"}, events.EventSessionNameChanged},
		{"ModelChanged", events.ModelChangedData{OldProvider: "old-provider", OldModel: "old-model", NewProvider: "new-provider", NewModel: "new-model", ReasoningEffortLevels: []string{"low", "high"}, SupportsReasoning: true, MarkerText: "model changed"}, events.EventModelChanged},
		{"NextModelChanged", events.NextModelChangedData{Provider: "openai", Model: "gpt-queued", ReasoningEffortLevels: []string{"low", "high"}, SupportsReasoning: true}, events.EventNextModelChanged},
		{"ReasoningEffortChanged", events.ReasoningEffortChangedData{ReasoningEffort: "high"}, events.EventReasoningEffortChanged},
		{"SandboxEscalationRequested", events.SandboxEscalationRequestedData{EscalationID: "esc_1", Mode: "workspace-write", Tool: "write_file", Kind: "write", DeniedPath: "/outside/file", Command: "write", OutputSoFar: "partial", PartiallyRan: true}, events.EventSandboxEscalationRequested},
		{"SandboxEscalationResolved", events.SandboxEscalationResolvedData{EscalationID: "esc_1"}, events.EventSandboxEscalationResolved},
		{"RoundStarted", events.RoundStartedData{RoundID: "r_1"}, events.EventRoundStarted},
		{"RoundEnded", events.RoundEndedData{RoundID: "r_1"}, events.EventRoundEnded},
		{"ExecutionStarted", events.ExecutionStartedData{TurnID: "t_1"}, events.EventExecutionStarted},
		{"ExecutionEnded", events.ExecutionEndedData{TurnID: "t_1", Status: "completed"}, events.EventExecutionEnded},
		// A notification turn announces itself through this event and nothing
		// else, so a mismatched binding routes the one thing that makes such a
		// turn addressable as some other event entirely.
		{"TurnStarted", events.TurnStartedData{}, events.EventTurnStarted},
		{"TurnEnded", events.TurnEndedData{TurnDurationMS: 1234}, events.EventTurnEnded},
		{"ToolCallRepaired", events.ToolCallRepairedData{ToolName: "edit_file", CallID: "c1", Changes: []string{"alias:old_string:old_str→old_string"}}, events.EventToolCallRepaired},
		{"NotesUpdated", events.NotesUpdatedData{}, events.EventNotesUpdated},
		{"UrlsUpdated", events.UrlsUpdatedData{}, events.EventUrlsUpdated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := events.KindOf(tt.data); got != tt.wantKind {
				t.Errorf("KindOf(%T) = %q, want %q", tt.data, got, tt.wantKind)
			}
			ev := events.New(tt.data)
			if ev.Kind != tt.wantKind {
				t.Errorf("New(%T).Kind = %q, want %q", tt.data, ev.Kind, tt.wantKind)
			}
			if !reflect.DeepEqual(ev.Data, tt.data) {
				t.Errorf("New(%T).Data = %+v, want %+v", tt.data, ev.Data, tt.data)
			}
			if ev.Timestamp.IsZero() {
				t.Errorf("New(%T).Timestamp is zero", tt.data)
			}
		})
	}
}

func TestEventKindWireStrings(t *testing.T) {
	// Verify that EventKind constants equal their wire strings. An accidental
	// rename (e.g. "SESSION_START" → "SESSION_STARTED") must fail here rather
	// than silently breaking JSON consumers.
	tests := []struct {
		kind events.EventKind
		want string
	}{
		{events.EventSessionStart, "SESSION_START"},
		{events.EventSessionEnd, "SESSION_END"},
		{events.EventUserInput, "USER_INPUT"},
		{events.EventEnvironmentChanged, "ENVIRONMENT_CHANGED"},
		{events.EventAssistantTextStart, "ASSISTANT_TEXT_START"},
		{events.EventAssistantTextDelta, "ASSISTANT_TEXT_DELTA"},
		{events.EventAssistantTextEnd, "ASSISTANT_TEXT_END"},
		{events.EventCommunicate, "COMMUNICATE"},
		{events.EventWarning, "WARNING"},
		{events.EventError, "ERROR"},
		{events.EventDelegateUpdated, "DELEGATE_UPDATED"},
		{events.EventSubLMUsage, "sub_lm_usage"},
		{events.EventCodeCallActivity, "code_call_activity"},
		{events.EventPluginLoaded, "PLUGIN_LOADED"},
		{events.EventJobStarted, "JOB_STARTED"},
		{events.EventJobFinished, "JOB_FINISHED"},
		{events.EventHookStart, "HOOK_START"},
		{events.EventHookEnd, "HOOK_END"},
	}
	for _, tt := range tests {
		if string(tt.kind) != tt.want {
			t.Errorf("EventKind %q has wire string %q, want %q", tt.kind, string(tt.kind), tt.want)
		}
	}

	// Confirm the wire string appears literally in marshaled JSON.
	ev := events.New(events.SessionStartData{Profile: "p", Model: "m"})
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal SessionStart event: %v", err)
	}
	if want := `"kind":"SESSION_START"`; !strings.Contains(string(b), want) {
		t.Errorf("marshaled SessionStart event missing %s: %s", want, b)
	}
}

// TestPayloadWireShapes pins the JSON keys clients read from each payload. A
// zero exit code and zero token usage are values, so their keys always ship.
func TestPayloadWireShapes(t *testing.T) {
	t.Parallel()
	usage, err := json.Marshal(llm.Usage{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		data events.EventData
		want map[string]any
	}{
		{"plugin loaded", events.PluginLoadedData{Name: "test", Dir: "/tmp", SkillCount: 2, AgentCount: 1, MCPCount: 3},
			map[string]any{"name": "test", "dir": "/tmp", "skill_count": 2, "agent_count": 1, "mcp_count": 3}},
		{"hook start", events.HookStartData{Event: "PreToolUse", HookType: "command", Matcher: "Write", PluginName: "my-plugin"},
			map[string]any{"event": "PreToolUse", "hook_type": "command", "matcher": "Write", "plugin_name": "my-plugin"}},
		{"hook end with exit code 0", events.HookEndData{Event: "PostToolUse", HookType: "prompt", Matcher: "*", PluginName: "test-plugin", DurationMS: 150},
			map[string]any{"event": "PostToolUse", "hook_type": "prompt", "matcher": "*", "plugin_name": "test-plugin", "exit_code": 0, "duration_ms": 150}},
		{"hook end with exit code 2", events.HookEndData{ExitCode: 2},
			map[string]any{"exit_code": 2}},
		{"assistant text end without usage", events.AssistantTextEndData{Text: "hi", FinishReason: "stop", Model: "gpt-test"},
			map[string]any{"usage": json.RawMessage(usage)}},
	} {
		got := map[string]json.RawMessage{}
		b, err := json.Marshal(tc.data)
		if err != nil {
			t.Fatalf("%s: marshal: %v", tc.name, err)
		}
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatalf("%s: unmarshal: %v", tc.name, err)
		}
		for key, value := range tc.want {
			want, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			if string(got[key]) != string(want) {
				t.Errorf("%s: %s = %s, want %s", tc.name, key, got[key], want)
			}
		}
	}
}

func TestEnvironmentChanged_KindAndPayload(t *testing.T) {
	ev := events.New(events.EnvironmentChangedData{WorkingDir: "/work/tree"})
	if ev.Kind != events.EventEnvironmentChanged {
		t.Fatalf("kind = %q, want %q", ev.Kind, events.EventEnvironmentChanged)
	}
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	if got, want := string(b), `"working_dir":"/work/tree"`; !strings.Contains(got, want) {
		t.Fatalf("marshaled event missing %s: %s", want, got)
	}
}

func TestToolCallRepairedData_Kind(t *testing.T) {
	ev := events.New(events.ToolCallRepairedData{ToolName: "edit_file", CallID: "c1", Changes: []string{"alias:old_string:old_str→old_string"}})
	if ev.Kind != events.EventToolCallRepaired {
		t.Fatalf("kind = %s", ev.Kind)
	}
	d, ok := ev.Data.(events.ToolCallRepairedData)
	if !ok || d.ToolName != "edit_file" || len(d.Changes) != 1 {
		t.Fatalf("data = %+v", ev.Data)
	}
}

func TestTurnEnded_KindAndPayload(t *testing.T) {
	ev := events.New(events.TurnEndedData{TurnDurationMS: 1234})
	if ev.Kind != events.EventTurnEnded {
		t.Errorf("New(TurnEndedData).Kind = %q, want %q", ev.Kind, events.EventTurnEnded)
	}

	// Verify the payload round-trips correctly
	data, ok := ev.Data.(events.TurnEndedData)
	if !ok {
		t.Fatalf("ev.Data is %T, want TurnEndedData", ev.Data)
	}
	if data.TurnDurationMS != 1234 {
		t.Errorf("data.TurnDurationMS = %d, want 1234", data.TurnDurationMS)
	}

	// Verify JSON marshaling includes the payload field
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	if !strings.Contains(string(b), `"turn_duration_ms":1234`) {
		t.Errorf("marshaled event missing turn_duration_ms: %s", b)
	}
}

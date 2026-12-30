package apptranscript

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestProjectTurnPartsReportsTheContentPartOfEachItem(t *testing.T) {
	communicate := json.RawMessage(`{"message":"hello"}`)
	assistant := schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: ""}, // empty: no item, still part 0
		{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "think"}},
		{Kind: llm.ContentText, Text: "hello"},
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "communicate", Arguments: communicate}}, // deferred to its result turn: hidden
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c2", Name: "read_file", Arguments: json.RawMessage(`{}`)}},
	}}}
	items, parts := ProjectTurnParts("turn_1", 1, assistant, NewToolCallRegistry(), nil, nil)
	if !reflect.DeepEqual(parts, []int{1, 2, 4}) {
		t.Fatalf("parts = %v, want [1 2 4]", parts)
	}
	want := []appwire.ThreadItem{
		{Type: "reasoning", ID: "item_reasoning_1_1", TurnID: "turn_1", Text: "think", Status: appwire.TurnStatusCompleted},
		{Type: "agentMessage", ID: "item_assistant_1_2", TurnID: "turn_1", Text: "hello", Status: appwire.TurnStatusCompleted},
		{Type: "commandExecution", ID: "item_tool_1_4", TurnID: "turn_1", ToolName: "read_file", CallID: "c2", ArgumentsJSON: "{}", Status: appwire.TurnStatusInProgress},
	}
	if !reflect.DeepEqual(items, want) {
		t.Fatalf("ProjectTurnParts items:\n got %+v\nwant %+v", items, want)
	}

	results := schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "communicate"}},
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c2", Name: "read_file", Content: "ok"}},
	}}}
	// c1's result carries no seeded CommRawArgs (a fresh registry, not the
	// paired assistant turn's), so the deferred communicate healed branch
	// finds nothing to render — same "hidden" outcome as the assistant turn,
	// for the same reason ProjectTurnParts must track (part 0 of this entry
	// projects no item).
	if _, parts := ProjectTurnParts("turn_2", 2, results, NewToolCallRegistry(), nil, nil); !reflect.DeepEqual(parts, []int{1}) {
		t.Fatalf("tool result parts = %v, want [1]", parts)
	}

	user := schema.NewTurn(schema.TurnUserInput, llm.User("hi"))
	if _, parts := ProjectTurnParts("turn_3", 3, user, nil, nil, nil); !reflect.DeepEqual(parts, []int{0}) {
		t.Fatalf("user parts = %v, want [0]", parts)
	}
	empty := schema.NewTurn(schema.TurnModelSwitch, llm.User(""))
	if items, parts := ProjectTurnParts("turn_4", 4, empty, nil, nil, nil); len(items) != 0 || len(parts) != 0 {
		t.Fatalf("empty model switch projected %v / %v", items, parts)
	}
}

// TestTurnItemIDsMatchSprintf pins the byte-identical IDs the projection has
// always minted: item IDs are wire contract tokens the client uses for stable
// identity across projections.
func TestTurnItemIDsMatchSprintf(t *testing.T) {
	t.Parallel()
	for _, n := range []int{0, 1, 7, 12, 99, 100, 999, 123456} {
		if got, want := turnItemID("item_user_", n), fmt.Sprintf("item_user_%d", n); got != want {
			t.Fatalf("turnItemID(%d) = %q, want %q", n, got, want)
		}
		if got, want := turnItemID("turn_", n), fmt.Sprintf("turn_%d", n); got != want {
			t.Fatalf("turnItemID turn(%d) = %q, want %q", n, got, want)
		}
		for _, m := range []int{0, 3, 42, 1000} {
			if got, want := turnPartItemID("item_assistant_", n, m), fmt.Sprintf("item_assistant_%d_%d", n, m); got != want {
				t.Fatalf("turnPartItemID(%d, %d) = %q, want %q", n, m, got, want)
			}
		}
	}
	if got, want := turnPartItemID(quietYieldItemIDPrefix, 5, 2), fmt.Sprintf("item_%s_%d_%d", "quiet_yield", 5, 2); got != want {
		t.Fatalf("quiet-yield item ID = %q, want %q", got, want)
	}
}

func TestSessionActorInputAndSteeringProjection(t *testing.T) {
	manager := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	for _, kind := range []schema.TurnKind{schema.TurnUserInput, schema.TurnSteering} {
		turn := schema.NewTurn(kind, llm.User("same text"))
		turn.Actor = &manager
		turn.SteeringSource = "user"
		projected, _ := ProjectTurnParts("turn_1", 1, turn, nil, nil, nil)
		if len(projected) != 1 || projected[0].Actor == nil || projected[0].Actor.Kind != "manager" || projected[0].Actor.ManagerRef != manager.ManagerRef {
			t.Fatalf("%s projection lost actor: %+v", kind, projected)
		}
		turn.Actor = &schema.SessionActor{Kind: "human"}
		human, _ := ProjectTurnParts("turn_1", 1, turn, nil, nil, nil)
		if len(human) != 1 || human[0].Actor == nil || human[0].Actor.Kind != "human" || human[0].Actor.ManagerRef != "" {
			t.Fatalf("%s projection changed human actor: %+v", kind, human)
		}
	}
}

func TestMessageTimestampsFromTranscript(t *testing.T) {
	at := time.Unix(1700000000, 0).UTC()
	for _, turn := range []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("hello")},
		{Kind: schema.TurnSteering, SteeringSource: "user", Message: llm.User("adjust")},
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "reply"},
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call", Name: "communicate", Arguments: []byte(`{"message":"another reply"}`)}},
		}}},
	} {
		for _, stamp := range []time.Time{at, {}} {
			turn.Timestamp = stamp
			items, _ := ProjectTurnParts("turn", 1, turn, nil, nil, nil)
			if len(items) == 0 {
				t.Fatal("no messages projected")
			}
			for _, item := range items {
				if stamp.IsZero() {
					if item.StartedAt != nil {
						t.Fatalf("missing timestamp became %v", *item.StartedAt)
					}
				} else if item.StartedAt == nil || *item.StartedAt != at.UnixMilli() {
					t.Fatalf("%s timestamp = %v, want %d", item.Type, item.StartedAt, at.UnixMilli())
				}
			}
		}
	}
}

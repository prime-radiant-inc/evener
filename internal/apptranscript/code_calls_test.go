package apptranscript

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestProjectCodeCallsAndSubLMUsage_PreservesTurnNumberingAndSkipsFoldCopies(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "code-calls.transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: "sess-code", Model: "openai/gpt-5.2", CreatedAt: ts})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}

	subCacheRead := 25
	assistCacheRead := 10
	origOrdinal := uint64(3)

	userTurn := schema.Turn{
		Format:    schema.TurnFormatIdentity,
		TurnID:    "t1",
		TurnKind:  schema.TurnSpanExecution,
		Kind:      schema.TurnUserInput,
		Timestamp: ts,
		Message:   llm.User("inspect repo"),
	}
	assistTurn := schema.Turn{
		Format:    schema.TurnFormatIdentity,
		TurnID:    "t1",
		Kind:      schema.TurnAssistant,
		Model:     "openai/gpt-5.2",
		Timestamp: ts.Add(time.Second),
		Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{{
				Kind: llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{
					ID:        "call_code_1",
					Name:      "run_code",
					Arguments: json.RawMessage(`{"code":"return 1"}`),
				},
			}},
		},
		Usage: llm.Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: &assistCacheRead, TotalTokens: 130},
	}
	toolResultsTurn := schema.Turn{
		Format:    schema.TurnFormatIdentity,
		TurnID:    "t1",
		Kind:      schema.TurnToolResults,
		Timestamp: ts.Add(2 * time.Second),
		Message: llm.Message{
			Role: llm.RoleTool,
			Content: []llm.ContentPart{{
				Kind: llm.ContentToolResult,
				ToolResult: &llm.ToolResultData{
					ToolCallID: "call_code_1",
					Name:       "run_code",
					Content:    "done",
					DurationMS: 42,
				},
			}},
		},
		CodeCalls: []schema.CodeCallEvidence{{
			OuterCallID:    "call_code_1",
			ResultOrdinal:  0,
			CellID:         "cell_1",
			WorkspaceGenID: "gen_1",
			Status:         "ok",
			DurationMS:     42,
			ToolCalls:      []schema.CodeToolCallRecord{{CallID: "inner_1", Tool: "read_file", OK: true}},
			LLMCalls: []schema.CodeLLMCallRecord{{
				QueryID:         "q_1",
				ActualRoute:     "openai/gpt-mini",
				InputTokens:     50,
				OutputTokens:    15,
				CacheReadTokens: 25,
				TotalTokens:     90,
				Status:          "ok",
			}},
		}},
		Usage: llm.Usage{InputTokens: 50, OutputTokens: 15, CacheReadTokens: &subCacheRead, TotalTokens: 90},
	}
	foldCopy := toolResultsTurn
	foldCopy.OriginalOrdinal = &origOrdinal

	for _, turn := range []schema.Turn{userTurn, assistTurn, toolResultsTurn, foldCopy} {
		if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	cache := NewTurnCache()
	usageTotal, err := cache.UsageTotalFromFile(path, testMaxLineBytes, 0)
	if err != nil {
		t.Fatalf("UsageTotalFromFile: %v", err)
	}
	wantUsage := appwire.EvenerUsage{InputTokens: 150, OutputTokens: 35, CacheReadTokens: 35, TotalTokens: 220}
	if usageTotal == nil || *usageTotal != wantUsage {
		t.Fatalf("UsageTotalFromFile = %+v, want %+v", usageTotal, wantUsage)
	}

	derivedUsage, failed, err := cache.DerivedTotalsFromFile(path, testMaxLineBytes, 0)
	if err != nil {
		t.Fatalf("DerivedTotalsFromFile: %v", err)
	}
	if failed != 0 || derivedUsage == nil || *derivedUsage != wantUsage {
		t.Fatalf("DerivedTotalsFromFile = (%+v, %d), want (%+v, 0)", derivedUsage, failed, wantUsage)
	}

	reg := NewToolCallRegistry()
	proj, err := ItemTurnProjectionFromFile(path, testMaxLineBytes, func(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem {
		items, _ := ProjectEntryParts(turnID, turnIndex, turn, reg, DefaultImageProjector, ToolResultOutputImages)
		return items
	})
	if err != nil {
		t.Fatalf("ItemTurnProjectionFromFile: %v", err)
	}
	if len(proj.Turns) != 1 {
		t.Fatalf("len(proj.Turns) = %d, want 1", len(proj.Turns))
	}
	gotTurn := proj.Turns[0]
	if gotTurn.Usage == nil || *gotTurn.Usage != wantUsage {
		t.Fatalf("projected turn Usage = %+v, want %+v", gotTurn.Usage, wantUsage)
	}
	// Item count: userMessage + merged commandExecution = 2 items (no extra items injected).
	if len(gotTurn.Items) != 2 {
		t.Fatalf("len(gotTurn.Items) = %d, want 2", len(gotTurn.Items))
	}
	toolItem := gotTurn.Items[1]
	if toolItem.Type != "commandExecution" || toolItem.CallID != "call_code_1" {
		t.Fatalf("toolItem = %+v, want commandExecution call_code_1", toolItem)
	}
	var rawObj struct {
		CodeCall *schema.CodeCallEvidence `json:"code_call"`
	}
	if err := json.Unmarshal(toolItem.Raw, &rawObj); err != nil {
		t.Fatalf("unmarshal toolItem.Raw (%s): %v", toolItem.Raw, err)
	}
	if rawObj.CodeCall == nil || rawObj.CodeCall.OuterCallID != "call_code_1" || rawObj.CodeCall.CellID != "cell_1" || len(rawObj.CodeCall.LLMCalls) != 1 {
		t.Fatalf("projected code_call = %+v, want call_code_1/cell_1 with 1 LLMCall", rawObj.CodeCall)
	}
}

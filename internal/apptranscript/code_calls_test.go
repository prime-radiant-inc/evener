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
		CodeCalls: schema.NewCodeCalls([]schema.CodeCallEvidence{{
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
		}}),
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

func TestAttachCodeCallEvidence_PreservesExistingToolState(t *testing.T) {
	t.Parallel()

	ev := schema.CodeCallEvidence{OuterCallID: "call_code_1", CellID: "cell_1"}
	cases := []struct {
		name          string
		existing      string
		wantToolState bool
		wantKeys      []string
	}{
		{name: "empty", existing: ""},
		{name: "object keys", existing: `{"phase":"ok","nested":{"a":1}}`, wantKeys: []string{"phase", "nested"}},
		{name: "non-object", existing: `"legacy"`, wantToolState: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			raw := attachCodeCallEvidence(json.RawMessage(tc.existing), ev)
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(raw, &obj); err != nil {
				t.Fatalf("attachCodeCallEvidence(%q) = %s, not a JSON object: %v", tc.existing, raw, err)
			}
			var got schema.CodeCallEvidence
			if err := json.Unmarshal(obj["code_call"], &got); err != nil {
				t.Fatalf("code_call is not CodeCallEvidence: %v", err)
			}
			if got.OuterCallID != ev.OuterCallID || got.CellID != ev.CellID {
				t.Errorf("code_call = %+v, want %+v", got, ev)
			}
			_, hasToolState := obj["tool_state"]
			if hasToolState != tc.wantToolState {
				t.Errorf("tool_state present = %v, want %v (raw %s)", hasToolState, tc.wantToolState, raw)
			}
			for _, key := range tc.wantKeys {
				if _, ok := obj[key]; !ok {
					t.Errorf("existing key %q was dropped (raw %s)", key, raw)
				}
			}
		})
	}

	// Malformed bytes cannot be embedded in a JSON object; the helper leaves
	// the tool state untouched rather than losing or corrupting it.
	malformed := json.RawMessage(`{oops`)
	if got := attachCodeCallEvidence(malformed, ev); string(got) != string(malformed) {
		t.Errorf("malformed tool state = %s, want original bytes %s", got, malformed)
	}
}

func TestMatchingCodeCallEvidence_UsesOrdinalThenFallbacks(t *testing.T) {
	t.Parallel()

	first := schema.CodeCallEvidence{OuterCallID: "call_code_1", ResultOrdinal: 1, CellID: "cell_1"}
	second := schema.CodeCallEvidence{OuterCallID: "call_code_2", ResultOrdinal: 0, CellID: "cell_2"}
	unnamed := schema.CodeCallEvidence{ResultOrdinal: 0, CellID: "cell_unnamed"}

	if got, ok := matchingCodeCallEvidence([]schema.CodeCallEvidence{first, second}, "call_code_2", 0); !ok || got.CellID != "cell_2" {
		t.Errorf("exact id+ordinal match = (%+v, %v), want cell_2", got, ok)
	}
	if got, ok := matchingCodeCallEvidence([]schema.CodeCallEvidence{first, second}, "call_code_1", 0); !ok || got.CellID != "cell_1" {
		t.Errorf("id match with ordinal fallback = (%+v, %v), want cell_1", got, ok)
	}
	if got, ok := matchingCodeCallEvidence([]schema.CodeCallEvidence{first, second, unnamed}, "missing", 0); !ok || got.CellID != "cell_unnamed" {
		t.Errorf("unnamed ordinal fallback = (%+v, %v), want cell_unnamed", got, ok)
	}
	if _, ok := matchingCodeCallEvidence([]schema.CodeCallEvidence{first}, "missing", 5); ok {
		t.Error("no match returned ok = true")
	}
	if _, ok := matchingCodeCallEvidence(nil, "call_code_1", 0); ok {
		t.Error("nil evidence returned ok = true")
	}
}

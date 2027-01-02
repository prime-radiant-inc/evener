package toolexec

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// TestMarshalBoundedJSON covers MarshalBoundedJSON including the error and bounds-exceeded paths.
func TestMarshalBoundedJSON(t *testing.T) {
	t.Parallel()
	// Happy path.
	got, err := MarshalBoundedJSON(map[string]any{"ok": true}, 0)
	if err != nil || got == "" {
		t.Fatalf("happy path: got=%q err=%v", got, err)
	}
	// Max chars exceeded.
	_, err = MarshalBoundedJSON(map[string]any{"big": "value"}, 5)
	if err == nil {
		t.Fatal("should exceed max chars")
	}
	// Max chars not exceeded.
	got, err = MarshalBoundedJSON("short", 100)
	if err != nil || got == "" {
		t.Fatalf("within bounds: got=%q err=%v", got, err)
	}
}

// TestCovMarshalBoundedJSON2 covers MarshalBoundedJSON.
func TestCovMarshalBoundedJSON2(t *testing.T) {
	t.Parallel()
	// Successful marshal within bounds.
	got, err := MarshalBoundedJSON(map[string]any{"key": "val"}, 1000)
	if err != nil {
		t.Fatalf("MarshalBoundedJSON: %v", err)
	}
	if got != `{"key":"val"}` {
		t.Fatalf("bounded JSON = %q, want compact object", got)
	}

	// Exceeds bounds — error.
	_, err = MarshalBoundedJSON(map[string]any{"key": "val"}, 5)
	if err == nil {
		t.Fatal("exceeding bounds should return error")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("error should mention exceeds: %v", err)
	}

	// maxChars=0 — no bounding.
	got, err = MarshalBoundedJSON(map[string]any{"key": "val"}, 0)
	if err != nil || got != `{"key":"val"}` {
		t.Fatalf("maxChars=0 should not bound: %q %v", got, err)
	}

	// Bounds count characters, not bytes: two 2-byte runes marshal to six
	// bytes but four characters, so a four-character limit fits.
	got, err = MarshalBoundedJSON("éé", 4)
	if err != nil || got != `"éé"` {
		t.Fatalf("multibyte within characters: got=%q err=%v", got, err)
	}

	// Marshal error — unmarshallable type.
	_, err = MarshalBoundedJSON(make(chan int), 1000)
	if err == nil {
		t.Fatal("channel should cause marshal error")
	}
}

// TestCovMarshalBoundedJSONWithFit2 covers MarshalBoundedJSONWithFit.
func TestCovMarshalBoundedJSONWithFit2(t *testing.T) {
	t.Parallel()
	// Fits within bounds.
	got, fits, err := MarshalBoundedJSONWithFit(map[string]any{"k": "v"}, 1000)
	if err != nil || !fits || got != `{"k":"v"}` {
		t.Fatalf("should fit: got=%q fits=%v err=%v", got, fits, err)
	}

	// Does not fit.
	got, fits, err = MarshalBoundedJSONWithFit(map[string]any{"k": "v"}, 5)
	if err != nil || fits || got != "" {
		t.Fatalf("should not fit: got=%q fits=%v err=%v", got, fits, err)
	}

	// maxChars<=0 — always fits.
	got, fits, err = MarshalBoundedJSONWithFit(map[string]any{"k": "v"}, -1)
	if err != nil || !fits || got != `{"k":"v"}` {
		t.Fatalf("negative maxChars = (%q, %v, %v), want exact JSON fit", got, fits, err)
	}

	// Bounds count characters, not bytes: six bytes but four characters fits a
	// four-character limit and misses a three-character one.
	got, fits, err = MarshalBoundedJSONWithFit("éé", 4)
	if err != nil || !fits || got != `"éé"` {
		t.Fatalf("multibyte within characters = (%q, %v, %v), want exact JSON fit", got, fits, err)
	}
	got, fits, err = MarshalBoundedJSONWithFit("éé", 3)
	if err != nil || fits || got != "" {
		t.Fatalf("multibyte beyond characters = (%q, %v, %v), want nonfit", got, fits, err)
	}

	// Marshal error.
	_, _, err = MarshalBoundedJSONWithFit(make(chan int), 1000)
	if err == nil {
		t.Fatal("channel should cause marshal error")
	}
}

func TestErrorAndSkippedToolResults(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{ID: "c1", Name: "probe"}
	e := ErrorResult(call, "boom")
	if !e.IsError || e.CallID != "c1" || e.ToolName != "probe" || e.Output != "boom" || e.FullOutput != "boom" {
		t.Fatalf("ErrorResult = %+v", e)
	}
	canceled := SkippedToolResult(call, context.Canceled)
	if !canceled.IsError || canceled.Output != "tool skipped: session is closing" {
		t.Fatalf("SkippedToolResult(Canceled) = %+v", canceled)
	}
	other := SkippedToolResult(call, errors.New("paused"))
	if !other.IsError || other.CallID != call.ID || other.ToolName != call.Name || !strings.Contains(other.Output, "paused") {
		t.Fatalf("SkippedToolResult(paused) = %+v", other)
	}
}

func TestToolResultContentPart(t *testing.T) {
	t.Parallel()
	empty := ToolResultContentPart(tool.ExecResult{CallID: "c1", ToolName: "probe", Output: "ok"})
	if empty.Kind != llm.ContentToolResult || empty.SchemaDisclosureKeys != nil || empty.ToolResult == nil || empty.ToolResult.ToolCallID != "c1" {
		t.Fatalf("empty SchemaDisclosureKeys part = %+v", empty)
	}
	withKeys := ToolResultContentPart(tool.ExecResult{
		CallID:               "c2",
		ToolName:             "probe",
		Output:               "ok",
		IsError:              true,
		PrevalOnly:           true,
		DurationMS:           42,
		SchemaDisclosureKeys: []string{"k1"},
		ImageData:            []byte{1, 2},
		ImageMediaType:       "image/png",
	})
	if withKeys.SchemaDisclosureKeys == nil || len(*withKeys.SchemaDisclosureKeys) != 1 || (*withKeys.SchemaDisclosureKeys)[0] != "k1" {
		t.Fatalf("SchemaDisclosureKeys = %v", withKeys.SchemaDisclosureKeys)
	}
	if !withKeys.ToolResult.IsError || !withKeys.ToolResult.PrevalOnly || withKeys.ToolResult.DurationMS != 42 || withKeys.ToolResult.ImageMediaType != "image/png" {
		t.Fatalf("ToolResult fields mismatch: %+v", withKeys.ToolResult)
	}
}

func TestCodeCallsAndUsageFromResults(t *testing.T) {
	t.Parallel()
	results := []tool.ExecResult{
		{CallID: "plain", ToolName: "shell"},
		{
			CallID:   "outer-1",
			ToolName: "run_code",
			CodeCallEvidence: &schema.CodeCallEvidence{
				WorkspaceGenID: "gen-7",
				LLMCalls: []schema.CodeLLMCallRecord{
					{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 3, ReasoningTokens: 2},
					{InputTokens: 20, OutputTokens: 8, TotalTokens: 30, CacheWriteTokens: 4},
				},
			},
		},
	}
	calls, usage, genID := CodeCallsAndUsageFromResults(results)
	if len(calls) != 1 || calls[0].OuterCallID != "outer-1" || calls[0].ResultOrdinal != 1 || genID != "gen-7" {
		t.Fatalf("calls=%+v genID=%q", calls, genID)
	}
	if usage.InputTokens != 30 || usage.OutputTokens != 13 || usage.TotalTokens != 45 {
		t.Fatalf("usage = %+v", usage)
	}
	if usage.CacheReadTokens == nil || *usage.CacheReadTokens != 3 ||
		usage.CacheWriteTokens == nil || *usage.CacheWriteTokens != 4 ||
		usage.ReasoningTokens == nil || *usage.ReasoningTokens != 2 {
		t.Fatalf("optional usage pointers = %+v", usage)
	}
}

func TestApplyUpdatedToolInput(t *testing.T) {
	t.Parallel()
	if err := ApplyUpdatedToolInput(nil, tool.RegisteredTool{}, map[string]any{"a": 1}); err != nil {
		t.Fatalf("nil call: %v", err)
	}
	call := llm.ToolCallData{Arguments: json.RawMessage(`{"keep":true,"override":"old"}`)}
	if err := ApplyUpdatedToolInput(&call, tool.RegisteredTool{}, map[string]any{"override": "new", "add": 2}); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(call.Arguments, &got); err != nil {
		t.Fatal(err)
	}
	if got["keep"] != true || got["override"] != "new" || got["add"] != float64(2) {
		t.Fatalf("merged = %#v", got)
	}
	broken := llm.ToolCallData{Arguments: json.RawMessage(`{`)}
	if err := ApplyUpdatedToolInput(&broken, tool.RegisteredTool{}, map[string]any{"add": 1}); err == nil || string(broken.Arguments) != "{" {
		t.Fatalf("broken call err=%v args=%s", err, broken.Arguments)
	}
}

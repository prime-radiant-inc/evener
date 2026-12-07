package transcriptindex

import (
	"encoding/json"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func TestTranscriptIndex_SubLMUsageAndModelPreservation(t *testing.T) {
	t.Parallel()

	header := transcript.Header{SessionID: "s-code", CreatedAt: fixtureClock, ProfileID: "openai", Model: "openai/gpt-5.2"}
	assistTurn := inTurn("t1", withUsage(assistant(call("call_code_1", "run_code", `{"code":"return 1"}`)), 100, 20, 10, 130))
	assistTurn.Model = "openai/gpt-5.2"

	subCacheRead := 25
	trTurn := inTurn("t1", results(llm.ContentPart{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: "call_code_1",
			Name:       "run_code",
			Content:    "ok",
			DurationMS: 33,
		},
	}))
	// TurnToolResults.Model stays empty so stampTurn never clobbers r.Model.
	trTurn.Usage = llm.Usage{InputTokens: 50, OutputTokens: 15, CacheReadTokens: &subCacheRead, TotalTokens: 90}
	trTurn.CodeCalls = []schema.CodeCallEvidence{{
		OuterCallID:    "call_code_1",
		ResultOrdinal:  0,
		CellID:         "cell_1",
		WorkspaceGenID: "gen_1",
		Status:         "ok",
		LLMCalls:       []schema.CodeLLMCallRecord{{QueryID: "q_1", ActualRoute: "anthropic/claude-haiku-4-5-20251001", InputTokens: 50, OutputTokens: 15, CacheReadTokens: 25, TotalTokens: 90}},
	}}

	fx := fixture{name: "code-calls-index", header: header, lines: []fixtureLine{
		entryLine(opens("t1", schema.TurnSpanExecution, user("run"))),
		entryLine(assistTurn),
		entryLine(trTurn),
		entryLine(foldCopy(trTurn, 2)),
		entryLine(completion("t1", schema.TurnCompleted, 5, 10)),
	}}

	path := writeFixture(t, fx)
	x := openIndex(t, path, t.TempDir())
	defer x.Close() //nolint:errcheck // read-only test handle

	gotUsage, gotFailures, err := x.DerivedTotals(0)
	if err != nil {
		t.Fatalf("DerivedTotals: %v", err)
	}
	wantUsage := &appwire.EvenerUsage{InputTokens: 150, OutputTokens: 35, CacheReadTokens: 35, TotalTokens: 220}
	if !reflect.DeepEqual(gotUsage, wantUsage) || gotFailures != 0 {
		t.Fatalf("DerivedTotals = (%+v, %d), want (%+v, 0)", gotUsage, gotFailures, wantUsage)
	}
	scanUsage, scanFailures, err := apptranscript.NewTurnCache().DerivedTotalsFromFile(path, testMaxLineBytes, 0)
	if err != nil {
		t.Fatalf("DerivedTotalsFromFile: %v", err)
	}
	if !reflect.DeepEqual(gotUsage, scanUsage) || gotFailures != scanFailures {
		t.Fatalf("index (%+v, %d) != scan (%+v, %d)", gotUsage, gotFailures, scanUsage, scanFailures)
	}

	// Verify r.Model remained "openai/gpt-5.2" on the indexed turn summary.
	buf, err := x.turns.read(0, 1)
	if err != nil {
		t.Fatalf("read turn record: %v", err)
	}
	rec := decodeTurn(buf)
	modelBytes, err := x.strings.get(rec.Model)
	if err != nil {
		t.Fatalf("read turn model string: %v", err)
	}
	if string(modelBytes) != "openai/gpt-5.2" {
		t.Fatalf("turn r.Model = %q, want %q", string(modelBytes), "openai/gpt-5.2")
	}

	// Verify merged run_code item carries projected code_call in Raw without adding items.
	win, err := x.Latest(10)
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if len(win.Candidates) != 2 {
		t.Fatalf("window candidates = %d, want 2 (user + merged run_code)", len(win.Candidates))
	}
	toolItem := win.Candidates[1].Item
	var rawObj struct {
		CodeCall *schema.CodeCallEvidence `json:"code_call"`
	}
	if err := json.Unmarshal(toolItem.Raw, &rawObj); err != nil {
		t.Fatalf("unmarshal merged toolItem.Raw (%s): %v", toolItem.Raw, err)
	}
	if rawObj.CodeCall == nil || rawObj.CodeCall.OuterCallID != "call_code_1" || rawObj.CodeCall.WorkspaceGenID != "gen_1" {
		t.Fatalf("merged code_call = %+v, want call_code_1/gen_1", rawObj.CodeCall)
	}
}

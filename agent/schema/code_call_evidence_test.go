package schema

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/llm"
)

func TestTurnCodeCalls_JSONRoundTrip(t *testing.T) {
	t.Parallel()

	original := Turn{
		Kind:    TurnToolResults,
		Message: llm.Message{Role: llm.RoleTool},
		CodeCalls: []CodeCallEvidence{
			{
				OuterCallID:       "call_outer_1",
				ResultOrdinal:     0,
				CellID:            "cell_1",
				WorkspaceGenID:    "gen_001",
				DurationMS:        42,
				Status:            "ok",
				WorkspaceManifest: "x: number",
				Phases: []CodePhaseRecord{
					{Phase: "load", TimestampMS: 1000},
					{Phase: "analyze", TimestampMS: 1020},
				},
				ToolCalls: []CodeToolCallRecord{
					{
						CallID:         "tc_1",
						Tool:           "read_file",
						Intent:         "Reading config file",
						Phase:          "load",
						ArgsPreview:    `{"file_path":"a.go"}`,
						OK:             true,
						DurationMS:     10,
						LaunchedHandle: "",
					},
				},
				LLMCalls: []CodeLLMCallRecord{
					{
						QueryID:         "q_1",
						AttemptGroupID:  "ag_1",
						Intent:          "Summarizing chunk",
						Phase:           "analyze",
						RequestedRoute:  "openai/gpt-mini",
						ActualRoute:     "openai/gpt-mini",
						InputTokens:     120,
						OutputTokens:    45,
						CacheReadTokens: 30,
						DurationMS:      25,
						Status:          "ok",
					},
				},
				AgentCalls: []CodeAgentCallRecord{
					{
						DelegateID:     "dlg_1",
						ChildSessionID: "sess_child_1",
						AgentType:      "explorer",
						Model:          "openai/gpt-5",
						Intent:         "Auditing call sites",
						Phase:          "analyze",
						Status:         "completed",
						TranscriptRef:  "sess_child_1",
						Worktree:       "/tmp/wt",
						DurationMS:     15,
					},
				},
				OmittedCalls: 2,
			},
		},
	}

	raw, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("marshal Turn with CodeCalls: %v", err)
	}
	var decoded Turn
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal Turn with CodeCalls: %v", err)
	}
	if !reflect.DeepEqual(decoded.CodeCalls, original.CodeCalls) {
		t.Fatalf("CodeCalls round-trip mismatch:\n got: %#v\nwant: %#v", decoded.CodeCalls, original.CodeCalls)
	}

	cloned := CloneCodeCallEvidences(original.CodeCalls)
	cloned[0].Phases[0].Phase = "mutated"
	cloned[0].ToolCalls[0].Intent = "mutated"
	cloned[0].LLMCalls[0].Phase = "mutated"
	cloned[0].AgentCalls[0].Status = "mutated"
	if original.CodeCalls[0].Phases[0].Phase != "load" ||
		original.CodeCalls[0].ToolCalls[0].Intent != "Reading config file" ||
		original.CodeCalls[0].LLMCalls[0].Phase != "analyze" ||
		original.CodeCalls[0].AgentCalls[0].Status != "completed" {
		t.Fatal("CloneCodeCallEvidences aliased nested slices")
	}
}

func TestBoundCodeCallsEvidence_CapsArgsPreviewAndTurnBytes(t *testing.T) {
	t.Parallel()

	if got := BoundCodeCallsEvidence(nil); got != nil {
		t.Fatalf("BoundCodeCallsEvidence(nil) = %#v, want nil", got)
	}

	// 1. UTF-8-safe ArgsPreview cap at MaxCodeCallArgsPreviewBytes (256 B) without mutating input.
	// Use 3-byte UTF-8 runes ("€") so a naive byte slice at 256 would split a rune.
	longUTF8Preview := strings.Repeat("€", 100) // 300 bytes
	smallIn := []CodeCallEvidence{{
		OuterCallID:    "call_utf8",
		ResultOrdinal:  0,
		CellID:         "cell_utf8",
		WorkspaceGenID: "gen_utf8",
		DurationMS:     11,
		Status:         "ok",
		ToolCalls: []CodeToolCallRecord{{
			CallID:      "tc_utf8",
			Tool:        "read_file",
			ArgsPreview: longUTF8Preview,
			OK:          true,
		}},
	}}
	smallOut := BoundCodeCallsEvidence(smallIn)
	if smallIn[0].ToolCalls[0].ArgsPreview != longUTF8Preview {
		t.Fatal("BoundCodeCallsEvidence mutated input ArgsPreview")
	}
	gotPreview := smallOut[0].ToolCalls[0].ArgsPreview
	if len(gotPreview) > MaxCodeCallArgsPreviewBytes {
		t.Fatalf("ArgsPreview byte len = %d, want <= %d", len(gotPreview), MaxCodeCallArgsPreviewBytes)
	}
	if !utf8.ValidString(gotPreview) {
		t.Fatalf("ArgsPreview is not valid UTF-8 after truncation: %x", gotPreview)
	}
	if len(gotPreview) != 255 {
		t.Fatalf("ArgsPreview byte len = %d, want 255 (85 complete 3-byte runes)", len(gotPreview))
	}

	// 2. Oversized turn evidence: must stay <= 64 KiB serialized JSON, strip oldest
	// detail previews first, then drop oldest records while incrementing OmittedCalls,
	// always preserving header fields and never mutating input.
	var hugeToolCalls []CodeToolCallRecord
	for i := range 350 {
		hugeToolCalls = append(hugeToolCalls, CodeToolCallRecord{
			CallID:      "tc_" + strings.Repeat("0", 3) + string(rune('a'+(i%26))),
			Tool:        "read_file",
			Intent:      strings.Repeat("i", 80),
			Phase:       "scan",
			ArgsPreview: strings.Repeat("x", 240),
			OK:          true,
			DurationMS:  int64(i + 1),
		})
	}
	var hugePhases []CodePhaseRecord
	for i := range 200 {
		hugePhases = append(hugePhases, CodePhaseRecord{Phase: strings.Repeat("p", 80), TimestampMS: int64(1000 + i)})
	}
	hugeIn := []CodeCallEvidence{{
		OuterCallID:       "call_big",
		ResultOrdinal:     2,
		CellID:            "cell_big",
		WorkspaceGenID:    "gen_big",
		DurationMS:        987,
		Status:            "ok",
		WorkspaceManifest: strings.Repeat("m", 4096),
		Phases:            hugePhases,
		ToolCalls:         hugeToolCalls,
		LLMCalls: []CodeLLMCallRecord{{
			QueryID:         "q_keep",
			RequestedRoute:  "fast",
			ActualRoute:     "openai/gpt-mini",
			InputTokens:     500,
			OutputTokens:    100,
			CacheReadTokens: 40,
			TotalTokens:     640,
			Status:          "error",
			Error:           strings.Repeat("e", 2048),
		}},
	}}
	bounded := BoundCodeCallsEvidence(hugeIn)
	if len(hugeIn[0].ToolCalls) != 350 || len(hugeIn[0].Phases) != 200 || len(hugeIn[0].WorkspaceManifest) != 4096 {
		t.Fatal("BoundCodeCallsEvidence mutated input slice or fields")
	}
	raw, err := json.Marshal(bounded)
	if err != nil {
		t.Fatalf("json.Marshal(bounded): %v", err)
	}
	if len(raw) > MaxCodeCallsTurnBytes {
		t.Fatalf("serialized len = %d, want <= %d", len(raw), MaxCodeCallsTurnBytes)
	}
	if len(bounded) != 1 {
		t.Fatalf("len(bounded) = %d, want 1", len(bounded))
	}
	got := bounded[0]
	if got.OuterCallID != "call_big" || got.ResultOrdinal != 2 || got.CellID != "cell_big" || got.WorkspaceGenID != "gen_big" || got.Status != "ok" || got.DurationMS != 987 {
		t.Fatalf("bounded header fields altered: %+v", got)
	}
	dropped := (len(hugePhases) - len(got.Phases)) + (len(hugeToolCalls) - len(got.ToolCalls)) + (1 - len(got.LLMCalls))
	if got.OmittedCalls != dropped || got.OmittedCalls == 0 {
		t.Fatalf("OmittedCalls = %d, dropped = %d, want equal and > 0", got.OmittedCalls, dropped)
	}
}

package schema

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

func TestTurnCodeCalls_JSONRoundTrip(t *testing.T) {
	t.Parallel()

	orig := Turn{
		Kind: TurnToolResults,
		Message: llm.Message{
			Role: llm.RoleTool,
			Content: []llm.ContentPart{{
				Kind: llm.ContentToolResult,
				ToolResult: &llm.ToolResultData{
					ToolCallID: "call-code-1",
					Name:       "run_code",
					Content:    "done",
				},
			}},
		},
		CodeCalls: NewCodeCalls([]CodeCallEvidence{{
			OuterCallID:       "call-code-1",
			ResultOrdinal:     0,
			CellID:            "cell_01",
			WorkspaceGenID:    "gen_01",
			DurationMS:        140,
			Status:            "completed",
			WorkspaceManifest: "[workspace] rows=array(10)",
			Phases:            []CodePhaseRecord{{Phase: "load", TimestampMS: 1700000000000}},
			ToolCalls: []CodeToolCallRecord{{
				CallID:         "inner-1",
				Tool:           "read_file",
				Intent:         "Reading config",
				Phase:          "load",
				ArgsPreview:    `{"file_path":"go.mod"}`,
				OK:             true,
				DurationMS:     12,
				LaunchedHandle: "job_123",
			}},
			LLMCalls: []CodeLLMCallRecord{{
				QueryID:         "q_1",
				AttemptGroupID:  "ag_1",
				Intent:          "Summarizing chunk",
				Phase:           "load",
				RequestedRoute:  "openai/gpt-mini",
				ActualRoute:     "openai/gpt-mini",
				InputTokens:     120,
				OutputTokens:    45,
				CacheReadTokens: 30,
				TotalTokens:     195,
				DurationMS:      25,
				Status:          "ok",
			}},
		}}),
	}

	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal Turn with CodeCalls: %v", err)
	}
	var decoded Turn
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal Turn with CodeCalls: %v", err)
	}
	decodedCalls := decoded.CodeCalls.Slice()
	if len(decodedCalls) != 1 {
		t.Fatalf("decoded CodeCalls len = %d, want 1", len(decodedCalls))
	}
	got := decodedCalls[0]
	if got.OuterCallID != "call-code-1" || got.CellID != "cell_01" || got.WorkspaceGenID != "gen_01" || got.Status != "completed" {
		t.Fatalf("header mismatch: %+v", got)
	}
	if len(got.Phases) != 1 || got.Phases[0].Phase != "load" {
		t.Fatalf("phases mismatch: %+v", got.Phases)
	}
	if len(got.ToolCalls) != 1 || got.ToolCalls[0].Tool != "read_file" || got.ToolCalls[0].LaunchedHandle != "job_123" {
		t.Fatalf("tool_calls mismatch: %+v", got.ToolCalls)
	}
	if len(got.LLMCalls) != 1 || got.LLMCalls[0].QueryID != "q_1" || got.LLMCalls[0].TotalTokens != 195 {
		t.Fatalf("llm_calls mismatch: %+v", got.LLMCalls)
	}

	// Mutating Clone must never mutate the original.
	cloned := orig.CodeCalls.Clone()
	cloned.Slice()[0].Phases[0].Phase = "mutated"
	cloned.Slice()[0].ToolCalls[0].Tool = "mutated"
	cloned.Slice()[0].LLMCalls[0].Status = "mutated"
	if orig.CodeCalls.Slice()[0].Phases[0].Phase != "load" ||
		orig.CodeCalls.Slice()[0].ToolCalls[0].Tool != "read_file" ||
		orig.CodeCalls.Slice()[0].LLMCalls[0].Status != "ok" {
		t.Fatal("CodeCalls.Clone aliased nested slices")
	}
}

func TestBoundCodeCallsEvidence_CapsManifestPhasesAndTurnBytes(t *testing.T) {
	t.Parallel()

	t.Run("strips WorkspaceManifest before dropping phases", func(t *testing.T) {
		t.Parallel()
		in := []CodeCallEvidence{{
			OuterCallID:       "call-manifest",
			CellID:            "cell-manifest",
			WorkspaceGenID:    "gen-manifest",
			Status:            "completed",
			WorkspaceManifest: strings.Repeat("k=v,", MaxCodeCallsTurnBytes/2),
			Phases:            []CodePhaseRecord{{Phase: "keep-me", TimestampMS: 42}},
		}}
		out := BoundCodeCallsEvidence(in)
		if len(out) != 1 {
			t.Fatalf("len = %d, want 1", len(out))
		}
		if b, _ := json.Marshal(out); len(b) > MaxCodeCallsTurnBytes {
			t.Fatalf("marshaled len = %d > %d", len(b), MaxCodeCallsTurnBytes)
		}
		if out[0].WorkspaceManifest != "" {
			t.Fatalf("expected oversized WorkspaceManifest cleared")
		}
		if len(out[0].Phases) != 1 || out[0].Phases[0].Phase != "keep-me" || out[0].OmittedCalls != 0 {
			t.Fatalf("expected phase preserved after manifest strip: phases=%+v omitted=%d", out[0].Phases, out[0].OmittedCalls)
		}
	})

	t.Run("drops oldest phases and increments OmittedCalls while preserving headers", func(t *testing.T) {
		t.Parallel()
		phases := make([]CodePhaseRecord, 0, 2000)
		for i := range 2000 {
			phases = append(phases, CodePhaseRecord{
				Phase:       fmt.Sprintf("phase-%04d-%s", i, strings.Repeat("x", 40)),
				TimestampMS: int64(1000 + i),
			})
		}
		in := []CodeCallEvidence{{
			OuterCallID:    "call-big",
			CellID:         "cell-big",
			WorkspaceGenID: "gen-big",
			Status:         "completed",
			Phases:         phases,
		}}

		out := BoundCodeCallsEvidence(in)
		if len(out) != 1 {
			t.Fatalf("len = %d, want 1", len(out))
		}
		b, err := json.Marshal(out)
		if err != nil {
			t.Fatalf("marshal bounded: %v", err)
		}
		if len(b) > MaxCodeCallsTurnBytes {
			t.Fatalf("bounded len = %d > MaxCodeCallsTurnBytes (%d)", len(b), MaxCodeCallsTurnBytes)
		}
		if out[0].OmittedCalls <= 0 || out[0].OmittedCalls+len(out[0].Phases) != len(phases) {
			t.Fatalf("omitted=%d kept=%d total=%d", out[0].OmittedCalls, len(out[0].Phases), len(phases))
		}
		if out[0].WorkspaceGenID != "gen-big" || out[0].OuterCallID != "call-big" {
			t.Fatalf("headers lost: %+v", out[0])
		}
		// Must keep newest phase and never mutate input.
		if gotLast := out[0].Phases[len(out[0].Phases)-1].Phase; gotLast != phases[len(phases)-1].Phase {
			t.Fatalf("newest phase = %q, want %q", gotLast, phases[len(phases)-1].Phase)
		}
		if len(in[0].Phases) != 2000 {
			t.Fatal("BoundCodeCallsEvidence mutated input slice")
		}
	})

	t.Run("caps ArgsPreview to 256 bytes and strips oldest previews before dropping ToolCalls", func(t *testing.T) {
		t.Parallel()
		calls := make([]CodeToolCallRecord, 0, 500)
		for i := range 500 {
			calls = append(calls, CodeToolCallRecord{
				CallID:      fmt.Sprintf("inner-%04d", i),
				Tool:        "read_file",
				ArgsPreview: fmt.Sprintf(`{"n":%d,"pad":%q}`, i, strings.Repeat("é", 200)),
				OK:          true,
				DurationMS:  1,
			})
		}
		in := []CodeCallEvidence{{
			OuterCallID: "call-tc",
			CellID:      "cell-tc",
			Status:      "completed",
			ToolCalls:   calls,
		}}
		out := BoundCodeCallsEvidence(in)
		if b, _ := json.Marshal(out); len(b) > MaxCodeCallsTurnBytes {
			t.Fatalf("bounded ToolCalls len = %d > %d", len(b), MaxCodeCallsTurnBytes)
		}
		for i, tc := range out[0].ToolCalls {
			if len(tc.ArgsPreview) > MaxCodeCallArgsPreviewBytes {
				t.Fatalf("ToolCalls[%d].ArgsPreview len = %d > %d", i, len(tc.ArgsPreview), MaxCodeCallArgsPreviewBytes)
			}
		}
		if out[0].ToolCalls[0].ArgsPreview != "" {
			t.Fatal("expected oldest ArgsPreview stripped first")
		}
		if len(out[0].ToolCalls) != len(calls) || out[0].OmittedCalls != 0 {
			t.Fatalf("expected all ToolCalls kept when stripping previews fits budget: kept=%d omitted=%d", len(out[0].ToolCalls), out[0].OmittedCalls)
		}
	})

	t.Run("header-only overflow trims oldest entries and caps extreme strings", func(t *testing.T) {
		t.Parallel()
		in := []CodeCallEvidence{{
			OuterCallID:    strings.Repeat("a", MaxCodeCallsTurnBytes),
			CellID:         strings.Repeat("b", MaxCodeCallsTurnBytes),
			WorkspaceGenID: strings.Repeat("c", MaxCodeCallsTurnBytes),
			Status:         strings.Repeat("d", MaxCodeCallsTurnBytes),
		}}
		out := BoundCodeCallsEvidence(in)
		if b, _ := json.Marshal(out); len(b) > MaxCodeCallsTurnBytes {
			t.Fatalf("header-clamped len = %d > %d", len(b), MaxCodeCallsTurnBytes)
		}
	})

	t.Run("trims LLMCalls error tails before dropping oldest LLMCalls", func(t *testing.T) {
		t.Parallel()
		calls := make([]CodeLLMCallRecord, 0, 50)
		for i := range 50 {
			calls = append(calls, CodeLLMCallRecord{
				QueryID:        fmt.Sprintf("q-%03d", i),
				RequestedRoute: "fast",
				ActualRoute:    "openai/gpt-mini",
				InputTokens:    100,
				OutputTokens:   20,
				TotalTokens:    120,
				Status:         "error",
				Error:          strings.Repeat("e", 2048),
			})
		}
		in := []CodeCallEvidence{{
			OuterCallID: "call-llm-cap",
			CellID:      "cell-llm-cap",
			Status:      "completed",
			LLMCalls:    calls,
		}}
		out := BoundCodeCallsEvidence(in)
		if b, _ := json.Marshal(out); len(b) > MaxCodeCallsTurnBytes {
			t.Fatalf("bounded LLMCalls len = %d > %d", len(b), MaxCodeCallsTurnBytes)
		}
		if len(out[0].LLMCalls) != len(calls) || out[0].OmittedCalls != 0 {
			t.Fatalf("expected all LLMCalls kept once error tails capped: kept=%d omitted=%d", len(out[0].LLMCalls), out[0].OmittedCalls)
		}
		if len(out[0].LLMCalls[0].Error) > codeCallErrorTailCapBytes {
			t.Fatalf("LLMCalls[0].Error len = %d, want <= %d", len(out[0].LLMCalls[0].Error), codeCallErrorTailCapBytes)
		}
	})
}

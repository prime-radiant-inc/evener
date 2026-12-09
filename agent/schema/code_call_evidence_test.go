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

	// Mutating Clone must never mutate the original.
	cloned := orig.CodeCalls.Clone()
	cloned.Slice()[0].Phases[0].Phase = "mutated"
	if orig.CodeCalls.Slice()[0].Phases[0].Phase != "load" {
		t.Fatal("CodeCalls.Clone aliased Phases slice")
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
}

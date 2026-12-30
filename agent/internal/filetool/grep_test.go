package filetool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
)

// TestBoundGrepStructuredMatchesKeepsEncodedResultWithinCap pins the grep
// structured cap: a row whose JSON encoding alone exceeds the cap is trimmed,
// later rows are dropped, and the result Grep hands back still encodes within
// the cap, while rows that fit are returned whole and unreported as cut.
func TestBoundGrepStructuredMatchesKeepsEncodedResultWithinCap(t *testing.T) {
	encode := func(t *testing.T, matches []tool.GrepMatch, truncated bool) int {
		t.Helper()
		encoded, err := json.Marshal(map[string]any{
			"matches":   matches,
			"truncated": truncated,
			"timed_out": false,
		})
		if err != nil {
			t.Fatalf("json.Marshal structured grep value: %v", err)
		}
		return len(encoded)
	}

	t.Run("oversized first row is trimmed and trailing rows dropped", func(t *testing.T) {
		// 400 KiB of '<' expands 6x (\u003c) to ~2.4 MiB under json.Marshal.
		huge := "needle " + strings.Repeat("<", 400_000)
		rows := []tool.GrepMatch{
			{Path: "escaped.txt", Line: 1, Text: huge},
			{Path: "other.txt", Line: 2, Text: strings.Repeat("x", 1<<20)},
			{Path: "last.txt", Line: 3, Text: "tail"},
		}

		bounded, truncated := boundGrepStructuredMatches(rows)

		if !truncated {
			t.Fatal("truncated = false, want true for rows over the cap")
		}
		if len(bounded) != 1 {
			t.Fatalf("kept %d rows, want only the trimmed first row", len(bounded))
		}
		if bounded[0].Path != "escaped.txt" || bounded[0].Line != 1 {
			t.Fatalf("first row meta = %s:%d, want escaped.txt:1", bounded[0].Path, bounded[0].Line)
		}
		if trimmed := bounded[0].Text; trimmed == "" || len(trimmed) >= len(huge) {
			t.Fatalf("first row text length = %d, want a non-empty trim of %d bytes", len(trimmed), len(huge))
		}
		if encoded := encode(t, bounded, truncated); encoded > maxGrepStructuredEncodedBytes {
			t.Fatalf("encoded structured grep value = %d bytes, want <= %d", encoded, maxGrepStructuredEncodedBytes)
		}
	})

	t.Run("rows that fit are returned whole", func(t *testing.T) {
		rows := []tool.GrepMatch{
			{Path: "a.go", Line: 1, Text: "needle here"},
			{Path: "b.go", Line: 9, Text: "another needle", IsContext: false},
		}

		bounded, truncated := boundGrepStructuredMatches(rows)

		if truncated {
			t.Fatal("truncated = true, want false for rows under the cap")
		}
		if len(bounded) != len(rows) {
			t.Fatalf("kept %d rows, want all %d", len(bounded), len(rows))
		}
		for i := range rows {
			if bounded[i] != rows[i] {
				t.Fatalf("row %d = %+v, want %+v unchanged", i, bounded[i], rows[i])
			}
		}
	})
}

// TestGrepStructuredResultCarriesBoundedMatches runs Grep over a structured
// executor and checks the structured value carries the trimmed first row, keeps
// later rows while the remaining budget allows, and reports truncation.
func TestGrepStructuredResultCarriesBoundedMatches(t *testing.T) {
	huge := "needle " + strings.Repeat("<", 400_000)
	env := &scriptedGrepEnv{
		result: execenv.StructuredGrepResult{
			Text: "escaped.txt:1:needle <...\n",
			Rows: []execenv.StructuredGrepRow{
				{Path: "escaped.txt", Line: 1, Text: huge},
				{Path: "other.txt", Line: 2, Text: "second"},
			},
		},
	}

	res, err := Grep(t.Context(), env, map[string]any{"pattern": "needle", "output_mode": "content"})
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	sr, ok := res.(tool.StructuredResult)
	if !ok {
		t.Fatalf("Grep result = %T, want tool.StructuredResult", res)
	}
	value, ok := sr.Value.(map[string]any)
	if !ok {
		t.Fatalf("StructuredValue = %T, want map[string]any", sr.Value)
	}
	if value["truncated"] != true {
		t.Fatalf("truncated = %#v, want true", value["truncated"])
	}
	matches, ok := value["matches"].([]tool.GrepMatch)
	if !ok {
		t.Fatalf("matches = %T, want []tool.GrepMatch", value["matches"])
	}
	if len(matches) != 2 || matches[0].Path != "escaped.txt" || matches[1].Path != "other.txt" {
		t.Fatalf("kept %d rows, want the trimmed escaped.txt row followed by other.txt", len(matches))
	}
	if trimmed := matches[0].Text; trimmed == "" || len(trimmed) >= len(huge) {
		t.Fatalf("first row text length = %d, want a non-empty trim of %d bytes", len(trimmed), len(huge))
	}
	encoded, err := json.Marshal(sr.Value)
	if err != nil {
		t.Fatalf("json.Marshal structured value: %v", err)
	}
	if len(encoded) > maxGrepStructuredEncodedBytes {
		t.Fatalf("encoded structured value = %d bytes, want <= %d", len(encoded), maxGrepStructuredEncodedBytes)
	}
}

// scriptedGrepEnv answers structured greps with a fixed result and refuses
// every other environment call.
type scriptedGrepEnv struct {
	*agenttest.DenyEnv
	result execenv.StructuredGrepResult
}

func (e *scriptedGrepEnv) GrepStructured(context.Context, string, string, string, bool, int, string, ...int) (execenv.StructuredGrepResult, error) {
	return e.result, nil
}

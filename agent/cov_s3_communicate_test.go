package agent

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
)

func TestS3Cov_NormalizeNodeOutput(t *testing.T) {
	t.Parallel()

	t.Run("nil yields empty envelope", func(t *testing.T) {
		t.Parallel()
		out := normalizeNodeOutput(nil)
		if out.Message != "" || out.Data == nil || out.Artifacts == nil {
			t.Fatalf("unexpected: %+v", out)
		}
	})

	t.Run("typed passthrough fills nils", func(t *testing.T) {
		t.Parallel()
		out := normalizeNodeOutput(nodeOutput{Decision: "go"})
		if out.Decision != "go" || out.Data == nil || out.Artifacts == nil {
			t.Fatalf("unexpected: %+v", out)
		}
	})

	t.Run("map with all fields", func(t *testing.T) {
		t.Parallel()
		out := normalizeNodeOutput(map[string]any{
			"decision":  "approve",
			"message":   "looks good",
			"data":      map[string]any{"k": "v"},
			"artifacts": []any{"a.txt", 42},
		})
		if out.Decision != "approve" || out.Message != "looks good" {
			t.Fatalf("decision/message wrong: %+v", out)
		}
		if len(out.Data) != 1 || len(out.Artifacts) != 2 || out.Artifacts[1] != "42" {
			t.Fatalf("data/artifacts wrong: %+v", out)
		}
	})

	t.Run("message non-string coerced", func(t *testing.T) {
		t.Parallel()
		out := normalizeNodeOutput(map[string]any{"message": 99, "artifacts": []string{"x"}})
		if out.Message != "99" || len(out.Artifacts) != 1 {
			t.Fatalf("unexpected: %+v", out)
		}
	})

	t.Run("non-map non-typed yields default", func(t *testing.T) {
		t.Parallel()
		out := normalizeNodeOutput("plain string")
		if out.Message != "" || len(out.Data) != 0 {
			t.Fatalf("unexpected: %+v", out)
		}
	})
}

func TestS3Cov_HasMeaningfulNodeOutput(t *testing.T) {
	t.Parallel()
	if hasMeaningfulNodeOutput(nodeOutput{}) {
		t.Fatal("empty output should not be meaningful")
	}
	if !hasMeaningfulNodeOutput(nodeOutput{Message: "hi"}) {
		t.Fatal("message should be meaningful")
	}
	if !hasMeaningfulNodeOutput(nodeOutput{Decision: "go"}) {
		t.Fatal("decision should be meaningful")
	}
	if hasMeaningfulNodeOutput(nodeOutput{Decision: "  ", Message: "  "}) {
		t.Fatal("blank decision and message should not be meaningful")
	}
	if !hasMeaningfulNodeOutput(nodeOutput{Data: map[string]any{"k": 1}}) {
		t.Fatal("data should be meaningful")
	}
}

func TestS3Cov_HasMeaningfulRawOutput(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  any
		want bool
	}{
		{"nil", nil, false},
		{"non-map is meaningful", "hello", true},
		{"empty map", map[string]any{}, false},
		{"decision set", map[string]any{"decision": "go"}, true},
		{"blank message ignored", map[string]any{"message": "   "}, false},
		{"empty data ignored", map[string]any{"data": map[string]any{}}, false},
		{"non-empty data", map[string]any{"data": map[string]any{"k": 1}}, true},
		{"empty artifacts ignored", map[string]any{"artifacts": []any{}}, false},
		{"non-empty artifacts", map[string]any{"artifacts": []string{"x"}}, true},
		{"unknown key", map[string]any{"weird": 1}, true},
		{"null artifacts ignored", map[string]any{"artifacts": nil}, false},
		{"non-empty any artifacts", map[string]any{"artifacts": []any{"x"}}, true},
		{"artifacts of another type", map[string]any{"artifacts": "x"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := hasMeaningfulRawOutput(tc.raw); got != tc.want {
				t.Fatalf("hasMeaningfulRawOutput(%v) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestS3Cov_UsesDefaultCommunicateOutputEnvelope(t *testing.T) {
	t.Parallel()

	if !usesDefaultCommunicateOutputEnvelope(tool.DefCommunicateNamed("communicate")) {
		t.Fatal("full default envelope should be recognized")
	}
	stricter := tool.DefCommunicateNamed("communicate")
	params := tool.CloneSchemaMap(stricter.Parameters)
	params["properties"].(map[string]any)["output"].(map[string]any)["properties"].(map[string]any)["message"] = map[string]any{
		"type": "string", "enum": []string{"only"},
	}
	stricter.Parameters = params
	if usesDefaultCommunicateOutputEnvelope(stricter) {
		t.Fatal("same-key stricter output schema is not the default envelope")
	}
}

func BenchmarkUsesDefaultCommunicateOutputEnvelope(b *testing.B) {
	def := tool.DefCommunicateNamed("communicate")
	b.ReportAllocs()
	for b.Loop() {
		if !usesDefaultCommunicateOutputEnvelope(def) {
			b.Fatal("canonical default envelope was not recognized")
		}
	}
}

func TestS3Cov_PredictionMessage(t *testing.T) {
	t.Parallel()
	pinnedLight := predictionMessage(false, lowPressurePredict-0.1, false)
	if !strings.HasPrefix(pinnedLight, "Note pinned.") || !strings.Contains(pinnedLight, "Context is light") {
		t.Fatalf("pinned-light: %q", pinnedLight)
	}
	pinnedLightFoldable := predictionMessage(false, lowPressurePredict-0.1, true)
	wantSeam := predictionMessage(false, lowPressurePredict+0.1, true)
	if pinnedLightFoldable != wantSeam || pinnedLightFoldable == pinnedLight {
		t.Fatalf("pinned-light-foldable: %q, want %q (diff from %q)", pinnedLightFoldable, wantSeam, pinnedLight)
	}
	clearedHeavy := predictionMessage(true, lowPressurePredict+0.1, true)
	if !strings.HasPrefix(clearedHeavy, "Note cleared.") || !strings.Contains(clearedHeavy, "compaction will run at the seam") {
		t.Fatalf("cleared-heavy: %q", clearedHeavy)
	}
}

func TestS3Cov_CanonicalNodeOutputText(t *testing.T) {
	t.Parallel()
	got := canonicalNodeOutputText(map[string]any{"message": "hi"})
	if !strings.Contains(got, `"message":"hi"`) {
		t.Fatalf("canonical text = %q", got)
	}
	// nil normalizes to the empty envelope, still valid JSON.
	if got := canonicalNodeOutputText(nil); !strings.HasPrefix(got, "{") {
		t.Fatalf("nil canonical text = %q", got)
	}
}

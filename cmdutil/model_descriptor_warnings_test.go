package cmdutil

import (
	"encoding/json"
	"slices"
	"testing"

	"primeradiant.com/evener/llm/registry"
)

func TestModelDescriptorFromResolvedDefaultEffort(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps registry.Caps
		want string
	}{
		{"stated", registry.Caps{EffortValues: []string{"low", "high", "max"}, DefaultEffort: new("high")}, "high"},
		{"unvouched", registry.Caps{Reasoning: new(true)}, ""},
		{"disabled", registry.Caps{Reasoning: new(false), DefaultEffort: new("high")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := registry.Resolved{Protocol: registry.ProtocolOpenAIResponses, Caps: tc.caps}
			data, err := json.Marshal(ModelDescriptorFromResolved(res))
			if err != nil {
				t.Fatal(err)
			}
			var row map[string]any
			if err := json.Unmarshal(data, &row); err != nil {
				t.Fatal(err)
			}
			if got, ok := row["defaultReasoningEffort"]; ok != (tc.want != "") || (ok && got != tc.want) {
				t.Errorf("descriptor %s, want default effort %q (omit if empty)", data, tc.want)
			}
		})
	}
}

// A resolved row's warnings (e.g. Vertex's "regional location cannot call a
// global-only model" note) must survive the mapping to the wire descriptor so
// the web model picker can flag the row. Dropping them here is what kept the
// note out of the hub UI.
func TestModelDescriptorFromResolvedCarriesWarnings(t *testing.T) {
	res := registry.Resolved{
		Instance: "vertex",
		ModelID:  "gemini-3.5-flash",
		Warnings: []string{"model gemini-3.5-flash is served only from the global Vertex endpoint; the configured regional location us-central1 will 404"},
	}

	got := ModelDescriptorFromResolved(res)

	if !slices.Equal(got.Warnings, res.Warnings) {
		t.Fatalf("Warnings=%v, want %v", got.Warnings, res.Warnings)
	}
}

// A row with no warnings must not fabricate any: the field stays nil so the
// wire omits it and the picker renders an unadorned row.
func TestModelDescriptorFromResolvedOmitsAbsentWarnings(t *testing.T) {
	got := ModelDescriptorFromResolved(registry.Resolved{Instance: "openai", ModelID: "gpt-5.5"})

	if len(got.Warnings) != 0 {
		t.Fatalf("Warnings=%v, want none", got.Warnings)
	}
}

package agent

import (
	"testing"

	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// A row that differs only by surrounding whitespace beats a row that differs by case.
func TestLiveModelForPrefersWhitespaceMatchOverCaseMatch(t *testing.T) {
	t.Parallel()
	models := []registry.Resolved{
		{ModelID: "GPT-5", WireID: "case"},
		{ModelID: "gpt-5 ", WireID: "whitespace"},
	}
	row, ok := liveModelFor(models, "gpt-5")
	if !ok || row.WireID != "whitespace" {
		t.Fatalf("liveModelFor = %+v, %v; want the whitespace-only match", row, ok)
	}
}

// Live metadata is an enrichment: a failed listing hands back the caller's
// profile with the failure recorded, never a nil profile.
func TestFillLiveModelMetadataKeepsTheProfileWhenItCannotEnumerate(t *testing.T) {
	t.Parallel()
	profile := NewOpenAIProfile("gpt-5")

	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"}) // cannot list
	got, enumeration := fillLiveModelMetadata(t.Context(), client, profile)
	if got != profile || enumeration.err == nil {
		t.Fatalf("listing failure: profile kept = %v, err = %v; want the profile and an error", got == profile, enumeration.err)
	}
}

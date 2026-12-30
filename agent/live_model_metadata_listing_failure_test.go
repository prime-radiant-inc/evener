package agent

import (
	"testing"

	"primeradiant.com/evener/llm"
)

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

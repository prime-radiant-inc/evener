package diagnostic

import (
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

// rawProviderBody decodes a provider error body the way the adapters do, so
// numeric fields arrive as json.Number rather than float64.
func rawProviderBody(t *testing.T, body string) map[string]any {
	t.Helper()
	var raw map[string]any
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return raw
}

func usageLimitError(t *testing.T) error {
	t.Helper()
	body := `{"error":{"type":"usage_limit_reached","message":"The usage limit has been reached","plan_type":"pro","resets_at":1785258150}}`
	return llm.ErrorFromHTTPStatus("openai", 429, llm.ProviderFailureMessage("responses.create(stream)", []byte(body)), rawProviderBody(t, body), nil)
}

// An exhausted allowance is not the same problem as a generic provider failure:
// retrying will not help, so the guidance must be to wait or switch models.
func TestFromErrorUsageLimit(t *testing.T) {
	info := FromError(usageLimitError(t))

	if info.Source != SourceProvider {
		t.Errorf("Source = %q, want %q", info.Source, SourceProvider)
	}
	if info.Title != usageLimitTitle {
		t.Errorf("Title = %q, want %q", info.Title, usageLimitTitle)
	}
	for _, want := range []string{"switch", "reset"} {
		if !strings.Contains(strings.ToLower(info.Hint), want) {
			t.Errorf("Hint %q does not mention %q", info.Hint, want)
		}
	}
	if strings.Contains(strings.ToLower(info.Hint), "retry") {
		t.Errorf("Hint tells the user to retry a spent allowance: %q", info.Hint)
	}
}

// The projection path re-derives Info from stored strings, so a usage limit must
// classify the same whether the error object or only its message is available.
func TestClassifyUsageLimitMessage(t *testing.T) {
	msg := usageLimitError(t).Error()
	if got := Classify(msg).Title; got != usageLimitTitle {
		t.Fatalf("Classify(%q).Title = %q, want %q", msg, got, usageLimitTitle)
	}
	if got := FromFields("provider", "", "", msg).Title; got != usageLimitTitle {
		t.Fatalf("FromFields Title = %q, want %q", got, usageLimitTitle)
	}
}

// An explicit title from the emitter still wins; the usage-limit default only
// fills a gap.
func TestFromFieldsUsageLimitRespectsExplicitTitle(t *testing.T) {
	msg := usageLimitError(t).Error()
	if got := FromFields("provider", "Custom title", "", msg).Title; got != "Custom title" {
		t.Fatalf("Title = %q, want the explicit title", got)
	}
}

// A transient rate limit keeps the generic provider guidance, which correctly
// tells the user that retrying may help.
func TestPlainRateLimitIsNotAUsageLimit(t *testing.T) {
	info := Classify("openai error (status=429): chat.completions(stream) failed: Slow down")
	if info.Title == usageLimitTitle {
		t.Fatalf("a transient rate limit was classified as an exhausted usage limit: %+v", info)
	}
	if info.Source != SourceProvider {
		t.Errorf("Source = %q, want %q", info.Source, SourceProvider)
	}
}

func googleZeroQuotaError(t *testing.T) error {
	t.Helper()
	const body = `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests","quotaId":"GenerateRequestsPerDayPerProjectPerModel-FreeTier","quotaValue":"0"}]}]}}`
	return llm.ErrorFromHTTPStatus("google", 429, llm.ProviderFailureMessage("generateContent", []byte(body)), rawProviderBody(t, body), nil)
}

// A Google hard zero-quota rejection carries the quota-exceeded category, so
// the diagnostic must route it to the spent-allowance guidance rather than the
// generic provider failure. The comparison pins the routing, not wording.
func TestFromErrorGoogleZeroQuota(t *testing.T) {
	t.Parallel()
	err := googleZeroQuotaError(t)
	if got := llm.Kind(err); got != llm.KindQuotaExceeded {
		t.Fatalf("llm.Kind = %v, want llm.KindQuotaExceeded", got)
	}
	info := FromError(err)
	if info != usageLimitFailure("") {
		t.Fatalf("FromError(%v) = %+v, want the spent-allowance diagnostic", err, info)
	}
	transient := llm.ErrorFromHTTPStatus("google", 429, llm.ProviderFailureMessage("generateContent", nil), nil, nil)
	if FromError(transient) == info {
		t.Fatal("a transient RESOURCE_EXHAUSTED was classified as the same spent allowance")
	}
}

// A provider body that echoes a "resets … )" fragment in its own message must
// not donate that fragment to the Hint. The reset window comes only from the
// instant the llm layer parsed out of the body, never from the provider text.
func TestFromErrorUsageLimitIgnoresResetFragmentInProviderBody(t *testing.T) {
	const canary = "CANARY_9c1f"
	cases := []struct {
		name string
		body string
	}{
		{
			name: "body fragment precedes the appended window",
			body: `{"error":{"type":"usage_limit_reached","message":"prompt echoed: resets ` + canary + `)","plan_type":"pro","resets_at":1785258150}}`,
		},
		{
			name: "body fragment with no reset instant to append",
			body: `{"error":{"type":"usage_limit_reached","message":"you asked about resets ` + canary + `)","plan_type":"pro"}}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := llm.ErrorFromHTTPStatus("openai", 429, llm.ProviderFailureMessage("responses.create(stream)", []byte(tc.body)), rawProviderBody(t, tc.body), nil)

			info := FromError(err)
			if info.Title != usageLimitTitle {
				t.Fatalf("Title = %q, want %q", info.Title, usageLimitTitle)
			}
			if strings.Contains(info.Title, canary) || strings.Contains(info.Hint, canary) {
				t.Fatalf("provider body fragment leaked into diagnostic: Title=%q Hint=%q", info.Title, info.Hint)
			}
		})
	}
}

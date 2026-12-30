package model

import (
	"testing"
	"time"

	"primeradiant.com/evener/llm"
)

// TestModelFallbackEligible_ResponsesEmptyStream pins that a Responses
// endpoint answering 200 OK with no events routes the round to the configured
// model fallbacks. The model does not speak the protocol, so no amount of
// retrying the same request helps; the next model is the only way forward.
func TestModelFallbackEligible_ResponsesEmptyStream(t *testing.T) {
	t.Parallel()
	err := llm.NewUnsupportedEndpointError("openai", "responses stream closed with no events", nil)
	if !FallbackEligible(err, llm.DefaultRetryPolicy()) {
		t.Fatalf("FallbackEligible(%v) = false, want true", err)
	}
}

// TestModelFallbackEligible_ProviderUnhealthy pins the dedicated
// non-eligibility arm. The verdict wraps its last attempt error, so deriving
// the class through llm.Classify would walk into that wrapped error: a
// permanent-class one reports the chain eligible (the case that fails without
// the arm), and a retryable-class one only happens to report non-eligible.
func TestModelFallbackEligible_ProviderUnhealthy(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		lastErr error
	}{
		{"WrappedPermanent", llm.ErrorFromHTTPStatus("openai", 403, "denied", nil, nil)},
		{"WrappedRetryable", llm.ErrorFromHTTPStatus("openai", 503, "upstream stream died", nil, nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := &llm.ProviderUnhealthyError{Shape: "stall", Attempts: 4, Elapsed: 2 * time.Minute, LastErr: tc.lastErr}
			if FallbackEligible(err, llm.DefaultRetryPolicy()) {
				t.Fatalf("FallbackEligible(%v) = true, want false", err)
			}
		})
	}
}

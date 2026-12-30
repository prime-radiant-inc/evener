package model

import (
	"testing"
	"time"

	"primeradiant.com/evener/llm"
)

func TestPrimaryGroupSequence(t *testing.T) {
	t.Parallel()
	denied := llm.ErrorFromHTTPStatus("openai", 403, "denied", nil, nil)
	busy := llm.ErrorFromHTTPStatus("openai", 503, "busy", nil, nil)
	chain := []string{"second"}
	rejected := GroupResult{Err: denied, ContinuationRejected: true}
	for _, tc := range []struct {
		name      string
		result    GroupResult
		history   bool
		fallbacks []string
		want      GroupAction
	}{
		{"recover before fallback", rejected, true, chain, RetryFullHistory},
		{"recover without fallbacks", rejected, true, nil, RetryFullHistory},
		{"no empty retry", rejected, false, chain, TryFallback},
		{"context before recovery", GroupResult{Err: denied, ProviderContextLength: true, ContinuationRejected: true}, true, chain, FinishSequence},
		{"primary image recovery", GroupResult{Err: denied, ToolImageRejected: true}, true, chain, FinishSequence},
		{"retry failed permanently", GroupResult{Err: denied}, false, chain, TryFallback},
		{"retry failed transiently", GroupResult{Err: busy}, false, chain, FinishSequence},
		{"no fallback", GroupResult{Err: denied}, false, nil, FinishSequence},
		{"answered", GroupResult{}, true, chain, FinishSequence},
	} {
		if got := tc.result.AfterPrimary(tc.history, tc.fallbacks, llm.DefaultRetryPolicy()); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestFallbackGroupSequence(t *testing.T) {
	t.Parallel()
	busy := llm.ErrorFromHTTPStatus("openai", 503, "busy", nil, nil)
	for _, tc := range []struct {
		name   string
		result GroupResult
		want   GroupAction
	}{
		{"answered", GroupResult{}, UseFallback},
		{"compact on the fallback", GroupResult{Err: busy, ProviderContextLength: true}, UseFallback},
		{"recover images on the fallback", GroupResult{Err: busy, ToolImageRejected: true}, UseFallback},
		{"halt on unhealthy", GroupResult{Err: &llm.ProviderUnhealthyError{LastErr: busy}}, FinishSequence},
		{"keep walking after transient failure", GroupResult{Err: busy}, TryFallback},
	} {
		if got := tc.result.AfterFallback(); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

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

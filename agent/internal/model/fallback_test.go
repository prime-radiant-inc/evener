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
	missing := llm.ErrorFromHTTPStatus("openai", 404, "previous_response resp_anchor not found", nil, nil)
	delta := continuationRecoveryRequest()
	delta.Messages = append(delta.Messages, toolImageMessage())
	rejected := GroupResult{Err: missing, Request: &delta}
	denial := GroupResult{Err: denied, Request: &delta}
	tooLarge := llm.ErrorFromHTTPStatus("openai", 413, "previous_response resp_anchor not found", nil, nil)
	unsupported := llm.ErrorFromHTTPStatus("openai", 400, "image input unsupported", nil, nil)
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
		{"context before recovery", GroupResult{Err: tooLarge, Request: &delta}, true, chain, FinishSequence},
		{"primary image recovery", GroupResult{Err: unsupported, Request: &delta}, true, chain, FinishSequence},
		{"no primary image to recover", GroupResult{Err: unsupported, Request: &llm.Request{}}, false, chain, TryFallback},
		{"retry failed permanently", denial, false, chain, TryFallback},
		{"retry failed transiently", GroupResult{Err: busy, Request: &delta}, false, chain, FinishSequence},
		{"no fallback", denial, false, nil, FinishSequence},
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
	req := llm.Request{Messages: []llm.Message{toolImageMessage()}}
	tooLarge := llm.ErrorFromHTTPStatus("openai", 413, "payload too large", nil, nil)
	capErr := llm.ErrorFromHTTPStatus("openai", 400, "too many images", nil, nil)
	for _, tc := range []struct {
		name   string
		result GroupResult
		want   GroupAction
	}{
		{"answered", GroupResult{}, UseFallback},
		{"compact on the fallback", GroupResult{Err: tooLarge, Request: &req}, UseFallback},
		{"recover images on the fallback", GroupResult{Err: capErr, Request: &req}, UseFallback},
		{"no fallback image to recover", GroupResult{Err: capErr, Request: &llm.Request{}}, TryFallback},
		{"halt on unhealthy", GroupResult{Err: &llm.ProviderUnhealthyError{LastErr: busy}, Request: &req}, FinishSequence},
		{"keep walking after transient failure", GroupResult{Err: busy, Request: &req}, TryFallback},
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

package model

import (
	"errors"

	"primeradiant.com/evener/llm"
)

// FallbackEligible reports whether a failed primary model call may walk on to
// the configured fallback chain.
func FallbackEligible(err error, policy llm.RetryPolicy) bool {
	// An unhealthy verdict settles the round: it indicts the provider's endpoint
	// and transport, which every same-provider fallback entry shares. Decided
	// here rather than left to llm.Classify, which would walk into the wrapped
	// attempt error and land wherever that happens to classify.
	if _, ok := errors.AsType[*llm.ProviderUnhealthyError](err); ok {
		return false
	}
	// A response discarded by the per-response tool-call cap indicts the shape
	// of that one response. Replaying the same request against a fallback model
	// would let the runaway loose again.
	if _, ok := errors.AsType[*ResponseToolCallLimitError](err); ok {
		return false
	}
	switch llm.Classify(err) {
	case llm.ErrorClassPermanent:
		return true
	case llm.ErrorClassRetryable:
		return retryLoopDeclined(err, policy)
	default:
		return false
	}
}

// retryLoopDeclined reports whether the retry chain refused to retry err at all
// because the server asked for a longer wait than the backoff cap allows.
//
// Attempt-counted policies retain the unified-llm-spec refusal for a long
// Retry-After. Wall-budgeted rate limits deliberately honor the provider's
// longer wait in llm.retry_util, so they must not be redirected to a fallback
// immediately by this helper.
func retryLoopDeclined(err error, policy llm.RetryPolicy) bool {
	if policy.WallBudgetedRateLimit(err) {
		return false
	}
	if policy.MaxDelay <= 0 {
		return false
	}
	var le llm.Error
	if !errors.As(err, &le) {
		return false
	}
	retryAfter := le.RetryAfter()
	return retryAfter != nil && *retryAfter > policy.MaxDelay
}

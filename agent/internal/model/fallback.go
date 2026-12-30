package model

import (
	"errors"

	"primeradiant.com/evener/llm"
)

// GroupResult pairs a retry group's outcome with facts about the dispatched
// request that cannot be inferred from the provider error alone.
type GroupResult struct {
	Err                   error
	ProviderContextLength bool
	// Inspect the error and request only if neither compaction nor replay wins.
	ToolImageRejected func() bool
}

type GroupAction int

const (
	FinishSequence GroupAction = iota
	RetryFullHistory
	TryFallback
	UseFallback // Finish with this fallback's request and profile.
)

// AfterPrimary applies to both the initial request and its full-history retry.
// Context disagreement belongs to the outer compaction loop. A rejected delta
// needs a nonempty history to replay; only the replay's own failure can then
// open the fallback chain. Recover tool images on the primary before switching.
func (r GroupResult) AfterPrimary(req *llm.Request, hasFullHistory bool, fallbacks []string, policy llm.RetryPolicy) GroupAction {
	if r.Err == nil || r.ProviderContextLength {
		return FinishSequence
	}
	if hasFullHistory && ShouldRetryContinuationAsFullHistory(*req, r.Err) {
		return RetryFullHistory
	}
	if !r.ToolImageRejected() && len(fallbacks) > 0 && FallbackEligible(r.Err, policy) {
		return TryFallback
	}
	return FinishSequence
}

// AfterFallback keeps the answering model or the one that needs recovery.
// Once the walk starts, ordinary failures advance regardless of retry class.
// An unhealthy verdict must survive as the round's terminal error.
func (r GroupResult) AfterFallback() GroupAction {
	if r.Err == nil || r.ProviderContextLength || r.ToolImageRejected() {
		return UseFallback
	}
	if _, ok := errors.AsType[*llm.ProviderUnhealthyError](r.Err); ok {
		return FinishSequence
	}
	return TryFallback
}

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

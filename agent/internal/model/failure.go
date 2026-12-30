package model

import (
	"errors"

	"primeradiant.com/evener/llm"
)

// Recovery tracks retry claims that last for one input.
type Recovery struct {
	contentFilterRetried     bool
	documentRejectRetried    bool
	localAdmissionCompacted  bool
	providerContextRecovered bool
}

// ErrorAction names the turn's response to a failed model call.
type ErrorAction int

const (
	ErrorCancel ErrorAction = iota
	ErrorContentFilterRetry
	ErrorTerminal
)

type ErrorDecision struct {
	Action             ErrorAction
	EmitContextLenWarn bool
}

// ClassifyError gives cancellation precedence over recovery. Content-filter
// recovery needs a context manager to compact and can run only once.
func (r *Recovery) ClassifyError(isCancellation bool, kind llm.ErrorKind, haveContextMgr bool) ErrorDecision {
	if isCancellation {
		return ErrorDecision{Action: ErrorCancel}
	}
	if kind == llm.KindContentFilter && !r.contentFilterRetried && haveContextMgr {
		r.contentFilterRetried = true
		return ErrorDecision{Action: ErrorContentFilterRetry}
	}
	return ErrorDecision{
		Action:             ErrorTerminal,
		EmitContextLenWarn: kind == llm.KindContextLength && !r.providerContextRecovered,
	}
}

// NeedsPreviewContextRetry reports whether a request carrying an overlaid
// one-turn tool preview hit a context-length or payload-size rejection and
// should retry with the compact digest already in history.
func NeedsPreviewContextRetry(err error, req llm.Request) bool {
	return (IsProviderContextLengthError(err) || IsDocumentPayloadSizeRejection(err)) && req.UncachedTailMessages > 0
}

func (r *Recovery) ClaimLocalAdmissionCompaction(err error, haveContextMgr bool) bool {
	if isLocalContextCompactionError(err) && !r.localAdmissionCompacted && haveContextMgr {
		r.localAdmissionCompacted = true
		return true
	}
	return false
}

// ClaimDocumentRetry claims the input's one document-stripped retry when the
// caller's error predicate matches and the request carries tool-result
// documents.
func (r *Recovery) ClaimDocumentRetry(matches bool, req llm.Request) ([]string, bool) {
	if !matches || r.documentRejectRetried {
		return nil, false
	}
	ids := toolResultDocumentCallIDs(req)
	if len(ids) == 0 {
		return nil, false
	}
	r.documentRejectRetried = true
	return ids, true
}

func (r *Recovery) ClaimProviderContextRecovery(err error, haveContextMgr bool) bool {
	if !IsProviderContextLengthError(err) || r.providerContextRecovered || !haveContextMgr {
		return false
	}
	r.providerContextRecovered = true
	return true
}

// maxImageCapRecoveryRetries bounds same-round image-cap retries. Each retry
// evicts at least one tool-result image and stops when none remain, so the
// bound backs up a malformed rejection rather than defining termination.
const maxImageCapRecoveryRetries = 64

// ImageCapRetries bounds evictions within one model recovery loop. A server
// continuation starts a fresh loop even when the tool round index is unchanged.
type ImageCapRetries struct {
	used int
}

// Claim returns the oldest tool-result images to evict, or nil if the
// request cannot recover by omitting images.
func (r *ImageCapRetries) Claim(err error, req llm.Request) []string {
	if r.used >= maxImageCapRecoveryRetries {
		return nil
	}
	maxImages, ok := imageCountLimit(err)
	if !ok {
		return nil
	}
	total, toolIDs := RequestImageSummary(req)
	if len(toolIDs) == 0 {
		return nil
	}
	drop := max(1, len(toolIDs)/2)
	if maxImages > 0 {
		// A stated cap leaves room for exactly maxImages images; evict at least
		// one so a provider counting differently still makes progress.
		drop = max(1, total-maxImages)
	}
	r.used++
	return toolIDs[:min(drop, len(toolIDs))]
}

func IsLocalContextBudgetError(err error) bool {
	var budgetErr *llm.ContextBudgetError
	return errors.As(err, &budgetErr)
}

func isLocalContextCompactionError(err error) bool {
	var budgetErr *llm.ContextBudgetError
	if !errors.As(err, &budgetErr) {
		return false
	}
	return budgetErr.Limit == "max_input" || budgetErr.Limit == "context_window"
}

func IsProviderContextLengthError(err error) bool {
	return !IsLocalContextBudgetError(err) && llm.Kind(err) == llm.KindContextLength
}

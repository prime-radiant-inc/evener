package model

import (
	"errors"

	"primeradiant.com/evener/llm"
)

// IsAbortError reports whether err's chain contains an *llm.AbortError — the
// `var abort *llm.AbortError; errors.As(err, &abort)` fragment that
// roundWasCancelled, isTurnCancellation and interruptDrainConfig each
// reimplemented independently. It answers only that narrow question; each
// caller then decides what the abort means for its own path.
func IsAbortError(err error) bool {
	var abort *llm.AbortError
	return errors.As(err, &abort)
}

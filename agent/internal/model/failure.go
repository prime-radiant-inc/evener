package model

import "primeradiant.com/evener/llm"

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
func ClassifyError(isCancellation bool, kind llm.ErrorKind, contentFilterAlreadyRetried bool, haveContextMgr bool) ErrorDecision {
	if isCancellation {
		return ErrorDecision{Action: ErrorCancel}
	}
	if kind == llm.KindContentFilter && !contentFilterAlreadyRetried && haveContextMgr {
		return ErrorDecision{Action: ErrorContentFilterRetry}
	}
	return ErrorDecision{
		Action:             ErrorTerminal,
		EmitContextLenWarn: kind == llm.KindContextLength,
	}
}

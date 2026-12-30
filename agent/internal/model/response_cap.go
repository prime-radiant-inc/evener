package model

// MaxToolCallsPerResponse bounds one streamed assistant response. A model that
// emits more calls than this is a runaway, not a productive response: the
// stream is cut, none of the calls execute, and the turn fails. Read-only calls
// count too, because a read-only batch fans out one goroutine per call.
const MaxToolCallsPerResponse = 100

// ResponseToolCallLimitError reports a response discarded by
// MaxToolCallsPerResponse. It is non-retryable and model-fallback-ineligible:
// the same request against another model replays the runaway.
type ResponseToolCallLimitError struct {
	Cause error
}

func (e *ResponseToolCallLimitError) Error() string { return e.Cause.Error() }
func (e *ResponseToolCallLimitError) Unwrap() error { return e.Cause }

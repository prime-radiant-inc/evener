package delivery

import (
	"errors"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/llm"
)

// RetryEventData builds the measurements shared by ordinary retry events and
// quota-wait announcements: the retry attempt, the raw delay before the next
// try, the error's class, HTTP status and message, the model, and the group's
// elapsed time. Callers add their own budget or quota-wait fields; a quota
// start clamps a delay below one millisecond before calling so zero remains
// the wake's meaning.
func RetryEventData(err error, model string, attempt int, delay, elapsed time.Duration) events.ModelRetryData {
	data := events.ModelRetryData{
		Attempt:        attempt,
		DelayMS:        delay.Milliseconds(),
		ErrorClass:     llm.Kind(err).String(),
		Model:          model,
		GroupElapsedMS: elapsed.Milliseconds(),
	}
	if err != nil {
		data.Message = err.Error()
	}
	if le, ok := errors.AsType[llm.Error](err); ok {
		data.StatusCode = le.StatusCode()
	}
	return data
}

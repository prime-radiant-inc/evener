package delivery

import (
	"errors"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// QuotaWaitFacts are the provider facts of a model call waiting out a usage
// limit: the failure that met the limit, the model it asked, the absolute
// instant the allowance returns, and the elapsed time of the call that met
// it. The wait's identity is the stamp carried on its own failure summary
// (ThreadFailure.WaitStartedAt), so the start and wake announcements read one
// identity from the live summary they are paired with.
type QuotaWaitFacts struct {
	Err     error
	Model   string
	ResetAt time.Time
	Elapsed time.Duration
}

// Failure is the row summary of a call waiting out the limit: the failure's
// headline and cause, as a failed turn's summary carries them, and when the
// call resumes by itself.
func (f QuotaWaitFacts) Failure() appwire.ThreadFailure {
	failure := appwire.ThreadFailure{
		Title:     appwire.Excerpt(ErrorDataFromError(f.Err).Title, appwire.MaxFailureTitleRunes),
		ResumesAt: f.ResetAt.UnixMilli(),
	}
	if cause := ProviderCauseFromError(f.Err, f.Model); cause != nil {
		failure.Cause = &appwire.DiagnosticCause{Kind: cause.Kind, Provider: cause.Provider, Model: cause.Model, Status: cause.Status}
	}
	return failure
}

// RetryStart is the retry payload announcing the wait beginning at now: a
// model retry whose delay runs to the reset, the same failure summary the
// row serves, and the absolute reset instant. failure is the wait's own
// summary, whose WaitStartedAt is the wait's identity; the payload carries
// that same pointer. The encoded delay is at least 1ms because zero is the
// wake's meaning alone: a client reading a zero-delay start would clear a
// countdown for a call still waiting out its sub-millisecond remainder.
func (f QuotaWaitFacts) RetryStart(now time.Time, failure *appwire.ThreadFailure) events.ModelRetryData {
	data := f.retry(failure.WaitStartedAt, resetDelay(f.ResetAt.Sub(now)))
	data.ResumesAt = f.ResetAt.UnixMilli()
	data.WaitFailure = failure
	return data
}

// RetryWake is the retry payload announcing the zero-delay retry that ends
// the wait: the same identity stamp and call facts as its start, no delay,
// no resume instant and no failure summary. failure is the wait's own
// summary, read only for its identity stamp.
func (f QuotaWaitFacts) RetryWake(failure *appwire.ThreadFailure) events.ModelRetryData {
	return f.retry(failure.WaitStartedAt, 0)
}

// resetDelay keeps a start's encoded delay at least 1ms so a start never
// encodes the wake's zero delay; the exact reset instant rides ResumesAt
// regardless.
func resetDelay(delay time.Duration) time.Duration {
	if delay < time.Millisecond {
		return time.Millisecond
	}
	return delay
}

// retry builds the fields both announcements share: attempt 1 (a
// wall-budgeted limit counts no attempts against a retry budget), the
// provider's error class, message and status, the model, the call's elapsed
// time and the wait's identity.
func (f QuotaWaitFacts) retry(waitStartedAt uint64, delay time.Duration) events.ModelRetryData {
	data := events.ModelRetryData{
		Attempt:        1,
		DelayMS:        delay.Milliseconds(),
		ErrorClass:     llm.Kind(f.Err).String(),
		Message:        f.Err.Error(),
		Model:          f.Model,
		GroupElapsedMS: f.Elapsed.Milliseconds(),
		WaitStartedAt:  waitStartedAt,
	}
	if le, ok := errors.AsType[llm.Error](f.Err); ok {
		data.StatusCode = le.StatusCode()
	}
	return data
}

package acplaunch

import (
	"errors"

	"primeradiant.com/evener/internal/acpdiag"
)

// DiagnosedError is a launch failure that carries the diagnostic built for it.
// It adds no text to the message and keeps the error chain, so lookups for the
// wrapped error see through it.
type DiagnosedError struct {
	err        error
	diagnostic acpdiag.Diagnostic
}

func (e DiagnosedError) Error() string { return e.err.Error() }
func (e DiagnosedError) Unwrap() error { return e.err }

// WithDiagnostic attaches d to err. It returns err unchanged when there is no
// diagnostic.
func WithDiagnostic(err error, d acpdiag.Diagnostic, ok bool) error {
	if !ok {
		return err
	}
	return DiagnosedError{err: err, diagnostic: d}
}

// DiagnosticOf returns the diagnostic attached to err or anything it wraps.
func DiagnosticOf(err error) (acpdiag.Diagnostic, bool) {
	e, ok := errors.AsType[DiagnosedError](err)
	if !ok {
		return acpdiag.Diagnostic{}, false
	}
	return e.diagnostic, true
}

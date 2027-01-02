package hubcore

import "primeradiant.com/evener/appwire"

// CausedWireError is a wire refusal that keeps the hub error it reports. The
// RPC layer resolves the WireError through errors.AsType and answers with it
// unchanged, while callers and tests can still match the cause with errors.Is
// or errors.As.
type CausedWireError struct {
	Wire  appwire.WireError
	Cause error
}

func (e CausedWireError) Error() string   { return e.Wire.Message }
func (e CausedWireError) Unwrap() []error { return []error{e.Wire, e.Cause} }

// WireRefusal is the refusal newWire builds from cause's text, keeping cause
// in the error chain.
func WireRefusal(newWire func(message string) appwire.WireError, cause error) error {
	return CausedWireError{Wire: newWire(cause.Error()), Cause: cause}
}

// InvalidParamsFor is appwire.InvalidParams with cause's text, keeping cause
// in the error chain.
func InvalidParamsFor(cause error) error {
	return WireRefusal(appwire.InvalidParams, cause)
}

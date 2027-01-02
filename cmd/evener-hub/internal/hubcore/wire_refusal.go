package hubcore

import (
	"encoding/json"
	"errors"

	"primeradiant.com/evener/appwire"
)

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

// WireErrorFromError extracts an appwire.WireError from err's error chain.
func WireErrorFromError(err error) (appwire.WireError, bool) {
	if wire, ok := errors.AsType[appwire.WireError](err); ok {
		return wire, true
	}
	return appwire.WireError{}, false
}

// TypedWireErrorData returns the error data carried by a wire error. The wire
// client decodes Data as the typed appwire.ErrorData on some paths and as
// map[string]any on others, so a shape that is not already typed is
// re-marshaled rather than asserted.
func TypedWireErrorData(err error) (appwire.ErrorData, bool) {
	wireErr, ok := WireErrorFromError(err)
	if !ok || wireErr.Data == nil {
		return appwire.ErrorData{}, false
	}
	data, ok := wireErr.Data.(appwire.ErrorData)
	if !ok {
		raw, merr := json.Marshal(wireErr.Data)
		if merr != nil {
			return appwire.ErrorData{}, false
		}
		if json.Unmarshal(raw, &data) != nil {
			return appwire.ErrorData{}, false
		}
	}
	return data, true
}

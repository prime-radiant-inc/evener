package appsource

import (
	"errors"
	"net"
	"testing"

	"primeradiant.com/evener/appwire"
)

// requireWireError asserts err carries an appwire wire error of the wanted
// code, failing the test when it does not, and returns the error for
// follow-up assertions on its other fields.
func requireWireError(t *testing.T, err error, want int) appwire.WireError {
	t.Helper()
	var wire appwire.WireError
	if !errors.As(err, &wire) || wire.Code != want {
		t.Fatalf("error = %v, want wire error code %d", err, want)
	}
	return wire
}

// fakeTimeoutError must satisfy net.Error so the transport-loss mapping sees
// its Timeout method.
var _ net.Error = fakeTimeoutError{}

// internalTransportFailure builds the provenance-marked failure the client
// returns when its read loop is gone, so the mapping tests exercise the
// synthesized-transport branch rather than an intact InternalError.
func internalTransportFailure(message string) appwire.TransportFailureError {
	wire := appwire.WireError{Code: appwire.CodeInternalError, Message: message}
	return appwire.TransportFailureError{WireError: wire}
}

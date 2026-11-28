package appsource

import (
	"errors"
	"testing"

	"primeradiant.com/evener/appwire"
)

// A stream write timeout is the one transport failure the chunked shared stream
// introduces: the peer stopped reading, this end's write side is gone. Reads
// must report host unavailability, and a mutation must keep its request outcome
// unknown rather than leaking the raw deadline as a semantic refusal.
func TestRemoteStreamWriteTimeout(t *testing.T) {
	t.Parallel()
	if !isTransportLoss(appwire.ErrStreamWriteTimeout) {
		t.Fatal("isTransportLoss does not recognize appwire.ErrStreamWriteTimeout")
	}
	source := &RemoteHubSource{id: "h1"}
	mapped := source.mapCallError(appwire.ErrStreamWriteTimeout)
	wire, ok := errors.AsType[appwire.WireError](mapped)
	if !ok || wire.Code != appwire.CodeUnavailable {
		t.Fatalf("mapCallError(ErrStreamWriteTimeout) = %v, want unavailable", mapped)
	}
	if errors.Is(mapped, appwire.ErrStreamWriteTimeout) {
		t.Fatal("mapCallError leaked the raw stream write timeout")
	}
	mutation := source.remoteHubMutationError("cm_stream", appwire.ErrStreamWriteTimeout, false)
	mutationWire, ok := errors.AsType[appwire.WireError](mutation)
	if !ok {
		t.Fatalf("remoteHubMutationError = %v, want a wire error", mutation)
	}
	data, ok := appwire.ErrorDataOf(mutationWire.Data)
	if !ok || data.EvenerErrorInfo != appwire.ErrorMutationOutcomeUnknown ||
		data.RetryDisposition != appwire.RetryDispositionAutomatic {
		t.Fatalf("mutation outcome = %+v, want unknown with automatic replay", mutationWire.Data)
	}
}

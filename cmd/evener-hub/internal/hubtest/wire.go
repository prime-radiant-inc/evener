package hubtest

import (
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
)

// AssertWireCode fails unless err carries an appwire.WireError with code want.
func AssertWireCode(t *testing.T, err error, want int) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected a wire error with code %d, got nil", want)
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("error = %T %v, want appwire.WireError", err, err)
	}
	if wire.Code != want {
		t.Fatalf("wire code = %d (%s), want %d", wire.Code, wire.Message, want)
	}
}

// WriteRendezvous writes e into dir, failing the test on error.
func WriteRendezvous(t testing.TB, dir string, e rendezvous.Entry) {
	t.Helper()
	if _, err := rendezvous.Write(dir, e); err != nil {
		t.Fatalf("write rendezvous: %v", err)
	}
}

// ResidentEntry builds discovery input for one daemon: a minted session id,
// fixture directories, a loopback endpoint, the current protocol and a fixed
// start instant.
func ResidentEntry(t *testing.T, pid int) rendezvous.Entry {
	t.Helper()
	sessionID := SessionID(t)
	return rendezvous.Entry{
		PID:          pid,
		Protocol:     appwire.ProtocolVersion,
		Endpoint:     "ws://127.0.0.1:1/rpc",
		SourceID:     "local",
		ThreadID:     sessionID,
		SessionID:    sessionID,
		WorkspaceRef: "local:" + sessionID,
		WorkingDir:   t.TempDir(),
		StateDir:     t.TempDir(),
		StartedAt:    time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC),
	}
}

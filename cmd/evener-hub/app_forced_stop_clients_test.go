package hub

import (
	"net/http/httptest"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/daemonprocess"
)

// newForceStoppableSession is a session whose daemon answers the hub and ends
// when the hub ends its process.
func newForceStoppableSession(t *testing.T) *crashedSession {
	t.Helper()
	s := newCrashedSession(t, true, time.Minute)
	s.serve(s.first.PID)
	s.cfg.Roster.Refresh()
	s.cfg.DaemonProcesses = forceStopControllerFunc(func(target daemonprocess.Target) (daemonprocess.Process, error) {
		var events []string
		return &forceStopProcess{events: &events, onWait: func() { s.setAlive(target.PID, false) }}, nil
	})
	return s
}

// forceStop ends the session's daemon by force, on a connection of its own as
// the apps do.
func (s *crashedSession) forceStop(t *testing.T, hub *httptest.Server) {
	t.Helper()
	if err := dialHubRPCInitialized(t, hub).Request(t.Context(), appwire.MethodEvenerThreadForceStop, appwire.ThreadForceStopParams{Ref: s.ref}, nil); err != nil {
		t.Fatalf("end the daemon by force: %v", err)
	}
	if s.served() {
		t.Fatal("the daemon serves the session after its forced stop")
	}
}

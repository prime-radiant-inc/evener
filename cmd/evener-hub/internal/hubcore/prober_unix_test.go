//go:build linux || darwin

package hubcore

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/server"
)

// startUnixProbeDaemon serves a fixture daemon on a Unix socket the way a
// hub-spawned daemon does, and returns the entry it would publish.
func startUnixProbeDaemon(t *testing.T, sessionID string) rendezvous.Entry {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "evr-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "daemon.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	srv := server.NewServer(server.ServerConfig{HubToken: probeDaemonTestToken})
	setAppIdentity(t, srv, "local", sessionID)
	srv.SetState(appwire.ThreadStatusIdle)
	srv.RefreshThreadEnvelope()
	httpSrv := &http.Server{Handler: srv, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = httpSrv.Serve(listener) }()
	t.Cleanup(func() { _ = httpSrv.Close() })
	return rendezvous.Entry{Endpoint: rendezvous.UnixEndpoint(path), HubToken: probeDaemonTestToken}
}

func TestProbeReachesADaemonOnItsUnixSocket(t *testing.T) {
	entry := startUnixProbeDaemon(t, "root")
	prober := &StatusProber{}
	drainProberPoolAtCleanup(t, prober)
	if got := prober.Probe(entry); !got.OK || got.Status != appwire.ThreadStatusIdle {
		t.Fatalf("probe over the daemon socket = %+v, want the idle daemon's answer", got)
	}
}

func TestProbeMissesADaemonWhoseSocketIsGone(t *testing.T) {
	entry := rendezvous.Entry{Endpoint: rendezvous.UnixEndpoint(filepath.Join(t.TempDir(), "gone.sock")), HubToken: probeDaemonTestToken}
	prober := &StatusProber{}
	drainProberPoolAtCleanup(t, prober)
	if got := prober.Probe(entry); got.OK {
		t.Fatalf("probe of a missing socket = %+v, want a miss", got)
	}
}

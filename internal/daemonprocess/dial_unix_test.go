//go:build linux || darwin

package daemonprocess

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"primeradiant.com/evener/rendezvous"
)

// shortSocketDir is a private directory whose path fits a socket address on
// every supported platform; t.TempDir can be too deep on macOS.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "evr-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// serveAuthorizationRecorder accepts AppWire WebSockets on listener and sends
// each upgrade's Authorization header to the returned channel.
func serveAuthorizationRecorder(t *testing.T, listener net.Listener) <-chan string {
	t.Helper()
	seen := make(chan string, 4)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Get("Authorization")
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })
	return seen
}

func bearerHeader(token string) http.Header {
	header := http.Header{}
	header.Set("Authorization", "Bearer "+token)
	return header
}

func TestDialAppWireReachesOwnersUnixSocketWithAuthorization(t *testing.T) {
	path := filepath.Join(shortSocketDir(t), "daemon.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	seen := serveAuthorizationRecorder(t, listener)

	transport, err := DialAppWire(t.Context(), rendezvous.UnixEndpoint(path), nil, bearerHeader("daemon-token"))
	if err != nil {
		t.Fatalf("dial owner's socket: %v", err)
	}
	defer transport.Close() //nolint:errcheck // test cleanup
	if got := <-seen; got != "Bearer daemon-token" {
		t.Fatalf("daemon saw Authorization %q, want the entry's bearer", got)
	}
}

func TestDialAppWireWritesNothingToAnotherUsersSocket(t *testing.T) {
	path := filepath.Join(shortSocketDir(t), "daemon.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close() //nolint:errcheck // test cleanup
	received := make(chan []byte, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			received <- nil
			return
		}
		defer conn.Close() //nolint:errcheck // test cleanup
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		data, _ := io.ReadAll(conn)
		received <- data
	}()

	// No second account exists in a test, so the dial runs as if this
	// process belonged to the next uid: the listener then belongs to someone
	// else, the case a socket squatted by another account presents.
	_, err = dialAppWireAs(t.Context(), rendezvous.UnixEndpoint(path), nil, bearerHeader("daemon-token"), os.Getuid()+1)
	if err == nil {
		t.Fatal("dial succeeded against a socket another user serves")
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("dial error %v does not report the daemon as unreachable", err)
	}
	if data := <-received; len(data) != 0 {
		t.Fatalf("another user's socket received %d bytes: %q", len(data), data)
	}
}

func TestDialAppWireReportsAMissingSocketAsUnreachable(t *testing.T) {
	path := filepath.Join(shortSocketDir(t), "gone.sock")
	_, err := DialAppWire(t.Context(), rendezvous.UnixEndpoint(path), nil, bearerHeader("daemon-token"))
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("dial error %v does not report the daemon as unreachable", err)
	}
}

func TestDialAppWireDoesNotReportItsOwnFailureAsAStoppedDaemon(t *testing.T) {
	path := filepath.Join(shortSocketDir(t), "daemon.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close() //nolint:errcheck // test cleanup
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = dialOwnedSocket(ctx, path, os.Getuid())
	if err == nil || errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("a dial its caller cancelled reported %v, want an error that leaves the daemon running", err)
	}
}

func TestDialAppWireClosesTheSocketOfARefusedHandshake(t *testing.T) {
	path := filepath.Join(shortSocketDir(t), "daemon.sock")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{}, 1)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }),
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				closed <- struct{}{}
			}
		},
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(func() { _ = srv.Close() })

	if _, err := DialAppWire(t.Context(), rendezvous.UnixEndpoint(path), nil, bearerHeader("stale-token")); err == nil {
		t.Fatal("dial succeeded against a daemon that refused the token")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the refused connection stayed open")
	}
}

func TestDialAppWireKeepsDialingTCPEndpoints(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	seen := serveAuthorizationRecorder(t, listener)
	endpoint := "ws://" + listener.Addr().String() + "/rpc"

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	transport, err := DialAppWire(ctx, endpoint, nil, bearerHeader("serve-token"))
	if err != nil {
		t.Fatalf("dial TCP endpoint: %v", err)
	}
	defer transport.Close() //nolint:errcheck // test cleanup
	if got := <-seen; !strings.HasSuffix(got, "serve-token") {
		t.Fatalf("TCP daemon saw Authorization %q, want the entry's bearer", got)
	}
}

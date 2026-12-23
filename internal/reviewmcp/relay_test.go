//go:build unix

package reviewmcp

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// TestRelayCallClosesConnectionAfterResponse pins that a per-call transport
// never leaves idle Unix descriptors open after Call consumes the reply.
func TestRelayCallClosesConnectionAfterResponse(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "evr-relay-")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "m")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer func() { _ = ln.Close() }()

	var closed atomic.Int32
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(Answer{Code: -32010, Message: "ok"})
		}),
		ConnState: func(_ net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				closed.Add(1)
			}
		},
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	relay := Relay{addr: sock, grant: "g"}
	for range 3 {
		if _, err := relay.Call(t.Context(), CallRequest{Tool: "notes_read", Arguments: json.RawMessage(`{}`)}, nil); err != nil {
			t.Fatalf("relay.Call: %v", err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for closed.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := closed.Load(); got < 3 {
		t.Fatalf("closed server connections = %d after 3 calls, want 3 (idle descriptors leaked)", got)
	}
}

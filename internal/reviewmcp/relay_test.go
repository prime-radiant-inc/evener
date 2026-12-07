package reviewmcp

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// TestRelayCallDoesNotRedispatchAfterLostReply pins the helper's single-
// dispatch contract: one tools/call is one HTTP request. A worker that reads
// the request and closes the connection without answering leaves the helper
// with its own transport error, and the helper must not re-dispatch the call
// on its own — a retry it cannot deduplicate could duplicate the tool's
// effect.
func TestRelayCallDoesNotRedispatchAfterLostReply(t *testing.T) {
	dir, err := os.MkdirTemp("", "evener-relay-test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "m")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen on the stub worker: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	type heldRequest struct {
		tool      string
		grantSeen bool
	}
	requests := make(chan heldRequest, 4)
	var accepted atomic.Int32
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			req, err := http.ReadRequest(bufio.NewReader(conn))
			if err == nil {
				var call struct {
					Tool string `json:"tool"`
				}
				_ = json.NewDecoder(req.Body).Decode(&call)
				requests <- heldRequest{tool: call.Tool, grantSeen: req.Header.Get(GrantHeader) != ""}
			}
			// Read the request, then close without answering: the reply is lost.
			_ = conn.Close()
		}
	}()

	relay := Relay{addr: socketPath, grant: "stub-grant-never-printed"}
	answer, callErr := relay.Call(context.Background(), "notes_read", json.RawMessage(`{}`))
	if callErr == nil {
		t.Fatalf("relay.Call over a lost reply returned no error (answer code=%d, result=%t)", answer.Code, answer.Result != nil)
	}

	select {
	case held := <-requests:
		if held.tool != "notes_read" {
			t.Fatalf("relayed tool name = %q, want notes_read", held.tool)
		}
		if !held.grantSeen {
			t.Fatalf("relayed request carried no grant header")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the stub worker received no request")
	}

	// Drain any queued connection before closing: the relay's failure has
	// already returned, so anything still waiting to be accepted would be a
	// dispatch the helper made on its own.
	if unixListener, ok := listener.(*net.UnixListener); ok {
		_ = unixListener.SetDeadline(time.Now().Add(250 * time.Millisecond))
	}
	<-serveDone
	if got := accepted.Load(); got != 1 {
		t.Fatalf("the stub worker accepted %d connection(s), want exactly 1: the relay must not re-dispatch after a lost reply", got)
	}
}

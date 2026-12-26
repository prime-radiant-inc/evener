//go:build unix

package reviewmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/internal/testwait"
)

func startRelayServer(t *testing.T, prefix string, handler http.HandlerFunc, connState func(net.Conn, http.ConnState)) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "m")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler:           handler,
		ConnState:         connState,
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

func TestRelayRPCCases(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T)
	}{
		{"closes the connection after the response", testRelayClosesConnectionAfterResponse},
		{"streams progress and image content over stdio", testRelayStreamsProgressAndImageContentOverStdio},
		{"cancels the in-flight worker request", testRelayCancelsInFlightWorkerRequest},
	} {
		t.Run(tc.name, tc.run)
	}
}

func testRelayClosesConnectionAfterResponse(t *testing.T) {
	var closed atomic.Int32
	sock := startRelayServer(t, "evr-relay-", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(Answer{Code: -32010, Message: "ok"})
	}), func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed.Add(1)
		}
	})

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

func testRelayStreamsProgressAndImageContentOverStdio(t *testing.T) {
	pngStub := []byte{0x89, 0x50, 0x4e, 0x47}
	var gotReq CallRequest
	var reqMu sync.Mutex
	sock := startRelayServer(t, "evr-stream-", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var cr CallRequest
		if err := json.NewDecoder(r.Body).Decode(&cr); err != nil {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		reqMu.Lock()
		gotReq = cr
		reqMu.Unlock()

		w.Header().Set("Content-Type", StreamContentType)
		flusher, _ := w.(http.Flusher)
		enc := json.NewEncoder(w)
		_ = enc.Encode(StreamFrame{Progress: &ProgressUpdate{Progress: 1, Total: 2, Message: "running"}})
		if flusher != nil {
			flusher.Flush()
		}
		_ = enc.Encode(StreamFrame{Progress: &ProgressUpdate{Progress: 2, Total: 2, Message: "finishing"}})
		if flusher != nil {
			flusher.Flush()
		}
		_ = enc.Encode(StreamFrame{Answer: &Answer{
			Result: &mcp.CallToolResult{
				Content: []mcp.Content{
					&mcp.TextContent{Text: "READ_OK"},
					&mcp.ImageContent{Data: pngStub, MIMEType: "image/png"},
				},
			},
		}})
		if flusher != nil {
			flusher.Flush()
		}
	}), nil)

	relay := Relay{addr: sock, grant: "grant-1"}

	// Wire ServeStdioWithMeta over in-process pipes and speak real MCP JSON-RPC.
	srvInR, srvInW := io.Pipe()
	srvOutR, srvOutW := io.Pipe()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var progressMu sync.Mutex
	var receivedProgress []*mcp.ProgressNotificationParams
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
			progressMu.Lock()
			receivedProgress = append(receivedProgress, req.Params)
			progressMu.Unlock()
		},
	})

	serverDone := make(chan error, 1)
	go func() {
		serverDone <- ServeStdio(ctx, srvInR, srvOutW, []Tool{{
			Name:        "read_file",
			Description: "Read a file",
			InputSchema: map[string]any{"type": "object"},
		}}, func(callCtx context.Context, tool string, arguments json.RawMessage, metaCtx CallContext) (*mcp.CallToolResult, error) {
			ans, err := relay.Call(callCtx, CallRequest{
				Tool:      tool,
				Arguments: arguments,
				Meta:      metaCtx.Meta,
			}, metaCtx.Progress)
			if err != nil {
				return nil, err
			}
			return ans.Result, nil
		})
	}()

	session, err := client.Connect(ctx, &mcp.IOTransport{Reader: srvOutR, Writer: srvInW}, nil)
	if err != nil {
		t.Fatalf("mcp client Connect: %v", err)
	}
	defer func() { _ = session.Close() }()

	params := &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: map[string]any{"file_path": "pixel.png"},
		Meta: mcp.Meta{
			"claudecode/toolUseId": "toolu_abc123",
		},
	}
	params.SetProgressToken("tok-77")

	res, err := session.CallTool(ctx, params)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}

	reqMu.Lock()
	forwardedToolUseID := gotReq.Meta["claudecode/toolUseId"]
	reqMu.Unlock()
	if forwardedToolUseID != "toolu_abc123" {
		t.Fatalf("forwarded claudecode/toolUseId = %v, want toolu_abc123", forwardedToolUseID)
	}

	if len(res.Content) != 2 {
		t.Fatalf("content count = %d, want 2 (text + image)", len(res.Content))
	}
	txt, ok := res.Content[0].(*mcp.TextContent)
	if !ok || txt.Text != "READ_OK" {
		t.Fatalf("content[0] = %#v, want TextContent READ_OK", res.Content[0])
	}
	img, ok := res.Content[1].(*mcp.ImageContent)
	if !ok || img.MIMEType != "image/png" || !bytes.Equal(img.Data, pngStub) {
		t.Fatalf("content[1] = %#v, want ImageContent pngStub", res.Content[1])
	}

	testwait.Until(t, "both MCP progress notifications delivered", func() bool {
		progressMu.Lock()
		defer progressMu.Unlock()
		return len(receivedProgress) == 2
	})
	progressMu.Lock()
	gotProgress := append([]*mcp.ProgressNotificationParams(nil), receivedProgress...)
	progressMu.Unlock()
	if gotProgress[0].ProgressToken != "tok-77" || gotProgress[0].Progress != 1 || gotProgress[1].Progress != 2 {
		t.Fatalf("unexpected progress notifications: %+v", gotProgress)
	}

	cancel()
	_ = srvInW.Close()
	_ = srvOutR.Close()
	<-serverDone
}

func testRelayCancelsInFlightWorkerRequest(t *testing.T) {
	entered := make(chan struct{})
	canceled := make(chan struct{})
	sock := startRelayServer(t, "evr-cancel-", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(entered)
		<-r.Context().Done()
		close(canceled)
	}), nil)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := (Relay{addr: sock, grant: "g"}).Call(ctx, CallRequest{Tool: "shell", Arguments: json.RawMessage(`{}`)}, nil)
		done <- err
	}()

	<-entered
	cancel()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("worker request context did not cancel after client cancel")
	}
	if err := <-done; err == nil {
		t.Fatal("expected CallWithMeta to return error on cancel")
	}
}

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

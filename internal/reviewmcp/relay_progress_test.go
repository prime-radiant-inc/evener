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
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/internal/testwait"
)

// TestRelayStreamingProgressAndImageContentOverStdio verifies that NDJSON
// progress frames from the worker emit MCP notifications/progress with the
// client's progressToken, request _meta reaches the worker, and ImageContent
// blocks round-trip cleanly over the stdio MCP boundary.
func TestRelayStreamingProgressAndImageContentOverStdio(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "evr-stream-")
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

	pngStub := []byte{0x89, 0x50, 0x4e, 0x47}
	var gotReq CallRequest
	var reqMu sync.Mutex
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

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

// TestRelayCallWithMetaCancelsInFlightWorkerRequest verifies that cancelling
// the MCP call context aborts the in-flight Unix socket HTTP request cleanly.
func TestRelayCallWithMetaCancelsInFlightWorkerRequest(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "evr-cancel-")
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

	entered := make(chan struct{})
	canceled := make(chan struct{})
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			close(entered)
			<-r.Context().Done()
			close(canceled)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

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

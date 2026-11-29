package appwire

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestWSTransportRoundTrip(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")

		_, data, err := conn.Read(r.Context())
		if err != nil {
			t.Errorf("read: %v", err)
			return
		}
		var msg Message
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Errorf("decode: %v", err)
			return
		}
		if msg.Request == nil || msg.Request.Method != MethodThreadList {
			t.Errorf("message=%+v", msg)
			return
		}
		out, err := json.Marshal(ResponseMessage(msg.Request.ID, ThreadListResponse{}))
		if err != nil {
			t.Errorf("marshal: %v", err)
			return
		}
		if err := conn.Write(r.Context(), websocket.MessageText, out); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer server.Close()

	ctx := context.Background()
	transport, err := DialWebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), server.Client())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer transport.Close()

	if err := transport.Send(ctx, RequestMessage(NewIntID(1), MethodThreadList, ThreadListParams{})); err != nil {
		t.Fatalf("send: %v", err)
	}
	resp, err := transport.Recv(ctx)
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	if resp.Response == nil || resp.Response.ID.Int64() != 1 {
		t.Fatalf("resp=%+v", resp)
	}
}

// TestDialWebSocketWithHeadersOffersPerMessageDeflate pins the dial-side
// transport compression defaults: the upgrade request advertises RFC 7692
// permessage-deflate, and both a below-threshold and an above-threshold
// response round-trip cleanly against a server that negotiated compression.
func TestDialWebSocketWithHeadersOffersPerMessageDeflate(t *testing.T) {
	const compressionThreshold = 512
	largePreview := strings.Repeat("compressed transcript page ", 256)
	if len(largePreview) <= 2*compressionThreshold {
		t.Fatalf("test payload (%d bytes) must exceed twice the compression threshold (%d bytes)", len(largePreview), compressionThreshold)
	}

	offered := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case offered <- r.Header.Get("Sec-WebSocket-Extensions"):
		default:
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			CompressionMode:      websocket.CompressionNoContextTakeover,
			CompressionThreshold: compressionThreshold,
		})
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var msg Message
			if err := json.Unmarshal(data, &msg); err != nil {
				t.Errorf("decode: %v", err)
				return
			}
			if msg.Request == nil {
				t.Errorf("request frame has no request: %+v", msg)
				return
			}
			resp := ThreadListResponse{Data: []Thread{{ID: "th_small"}}}
			if msg.Request.ID.Int64() == 2 {
				resp = ThreadListResponse{Data: []Thread{{ID: "th_large", Preview: largePreview}}}
			}
			out, err := json.Marshal(ResponseMessage(msg.Request.ID, resp))
			if err != nil {
				t.Errorf("marshal: %v", err)
				return
			}
			if err := conn.Write(r.Context(), websocket.MessageText, out); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	ctx := context.Background()
	transport, err := DialWebSocketWithHeaders(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), server.Client(), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer transport.Close()

	select {
	case exts := <-offered:
		if !strings.Contains(exts, "permessage-deflate") {
			t.Fatalf("upgrade Sec-WebSocket-Extensions = %q, want it to offer permessage-deflate", exts)
		}
	case <-time.After(time.Second):
		t.Fatal("the server never observed the upgrade request")
	}

	if err := transport.Send(ctx, RequestMessage(NewIntID(1), MethodThreadList, ThreadListParams{})); err != nil {
		t.Fatalf("send small: %v", err)
	}
	small, err := transport.Recv(ctx)
	if err != nil {
		t.Fatalf("recv small: %v", err)
	}
	if small.Response == nil {
		t.Fatalf("small response frame = %+v", small)
	}
	smallRaw, ok := small.Response.Result.(json.RawMessage)
	if !ok {
		t.Fatalf("small response result = %T, want the wire bytes", small.Response.Result)
	}
	var smallResp ThreadListResponse
	if err := json.Unmarshal(smallRaw, &smallResp); err != nil {
		t.Fatalf("decode small result: %v", err)
	}
	if len(smallResp.Data) != 1 || smallResp.Data[0].ID != "th_small" {
		t.Fatalf("small response = %+v", smallResp)
	}

	if err := transport.Send(ctx, RequestMessage(NewIntID(2), MethodThreadList, ThreadListParams{})); err != nil {
		t.Fatalf("send large: %v", err)
	}
	large, err := transport.Recv(ctx)
	if err != nil {
		t.Fatalf("recv large: %v", err)
	}
	if large.Response == nil {
		t.Fatalf("large response frame = %+v", large)
	}
	largeRaw, ok := large.Response.Result.(json.RawMessage)
	if !ok {
		t.Fatalf("large response result = %T, want the wire bytes", large.Response.Result)
	}
	var largeResp ThreadListResponse
	if err := json.Unmarshal(largeRaw, &largeResp); err != nil {
		t.Fatalf("decode large result: %v", err)
	}
	if len(largeResp.Data) != 1 || largeResp.Data[0].Preview != largePreview {
		t.Fatalf("large response payload differs: %+v, want %d bytes", largeResp.Data, len(largePreview))
	}
}

// TestWSTransportReceivesLargeAppWireMessage sends a response larger than the
// WebSocket library's built-in default read limit (32 KiB) and asserts that
// the transport delivers it correctly. This implicitly validates that
// NewWSTransport called SetReadLimit on the underlying connection; without that
// call, the read would fail with ErrMessageTooBig.
//
// Combined with TestWSTransportReadLimitCoversMaxComposerImages (which validates
// the constant's arithmetic), the two tests together verify that the limit is
// (a) set at all and (b) large enough for the expected payload sizes.
//
// Remaining gap: if NewWSTransport hardcodes a limit of the same order of
// magnitude as appWireWebSocketReadLimit (e.g. 64 MiB instead of 128 MiB), the
// discrepancy is not caught here. Closing that gap would require either a
// payload >64 MiB (impractical in a unit test) or an exported getter on
// WSTransport, neither of which is worth the cost at this risk level.
func TestWSTransportReceivesLargeAppWireMessage(t *testing.T) {
	// websocket default read limit; payload must exceed this to exercise SetReadLimit.
	const wsDefaultReadLimit = 32768

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")

		_, data, err := conn.Read(r.Context())
		if err != nil {
			t.Errorf("read: %v", err)
			return
		}
		var msg Message
		if err := json.Unmarshal(data, &msg); err != nil {
			t.Errorf("decode: %v", err)
			return
		}

		largePreview := strings.Repeat("large session preview ", 4096)
		if len(largePreview) <= wsDefaultReadLimit {
			// Guard: keep the payload above the library default so the test
			// stays meaningful if Repeat's argument is ever reduced.
			t.Errorf("test payload (%d bytes) must exceed WebSocket default read limit (%d bytes)",
				len(largePreview), wsDefaultReadLimit)
			return
		}
		out, err := json.Marshal(ResponseMessage(msg.Request.ID, ThreadListResponse{Data: []Thread{{
			ID:      "th_large",
			Preview: largePreview,
		}}}))
		if err != nil {
			t.Errorf("marshal: %v", err)
			return
		}
		if err := conn.Write(r.Context(), websocket.MessageText, out); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer server.Close()

	ctx := context.Background()
	transport, err := DialWebSocket(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), server.Client())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer transport.Close()

	if err := transport.Send(ctx, RequestMessage(NewIntID(1), MethodThreadList, ThreadListParams{})); err != nil {
		t.Fatalf("send: %v", err)
	}
	resp, err := transport.Recv(ctx)
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	if resp.Response == nil || resp.Response.ID.Int64() != 1 {
		t.Fatalf("resp=%+v", resp)
	}
}

// TestWSTransportReadLimitCoversMaxComposerImages validates that the
// appWireWebSocketReadLimit constant is arithmetically large enough to receive a
// message containing the maximum number of base64-encoded composer images.
//
// This test checks the constant's value only. TestWSTransportReceivesLargeAppWireMessage
// validates that NewWSTransport actually applies the limit to the connection.
// Together they cover both the magnitude of the limit and its application.
func TestWSTransportReadLimitCoversMaxComposerImages(t *testing.T) {
	const (
		maxImages     = 8
		maxImageBytes = 8 * 1024 * 1024
		jsonHeadroom  = 1024 * 1024
	)
	encodedImageBytes := ((maxImageBytes + 2) / 3) * 4
	encodedPayloadBytes := maxImages*encodedImageBytes + jsonHeadroom
	if appWireWebSocketReadLimit < encodedPayloadBytes {
		t.Fatalf("appWireWebSocketReadLimit=%d, want at least %d", appWireWebSocketReadLimit, encodedPayloadBytes)
	}
}

type wsTransportPingContextKey struct{}

type wsTransportPingError struct{}

func (*wsTransportPingError) Error() string { return "ping failed" }

// TestWSTransportPing pins the WebSocket boundary: Ping must pass its own
// connection and the caller's context through unchanged, and return the
// boundary error unchanged.
func TestWSTransportPing(t *testing.T) {
	oldPing := pingWebSocket
	t.Cleanup(func() { pingWebSocket = oldPing })

	conn := &websocket.Conn{}
	successCtx := context.WithValue(t.Context(), wsTransportPingContextKey{}, "success")
	errorCtx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	wantErr := &wsTransportPingError{}
	wantContexts := []context.Context{successCtx, errorCtx}
	calls := 0
	pingWebSocket = func(gotConn *websocket.Conn, gotCtx context.Context) error {
		if gotConn != conn {
			t.Fatalf("ping receiver = %p, want %p", gotConn, conn)
		}
		if calls >= len(wantContexts) {
			t.Fatalf("unexpected ping call %d", calls+1)
		}
		if gotCtx != wantContexts[calls] {
			t.Fatalf("ping context on call %d was replaced", calls+1)
		}
		calls++
		if gotCtx == errorCtx {
			return wantErr
		}
		return nil
	}

	tr := &WSTransport{conn: conn}
	if err := tr.Ping(successCtx); err != nil {
		t.Fatalf("Ping success: unexpected error: %v", err)
	}
	err := tr.Ping(errorCtx)
	if reflect.TypeOf(err) != reflect.TypeOf(wantErr) || reflect.ValueOf(err).Pointer() != reflect.ValueOf(wantErr).Pointer() {
		t.Fatalf("Ping error = %T %v, want exact input error %p", err, err, wantErr)
	}
	if calls != 2 {
		t.Fatalf("ping calls = %d, want 2", calls)
	}
}

// TestWSTransportSendCancellationPolicy pins both halves of the cancellation
// policy Send must keep, because a fix for either half is how the other
// regresses.
//
// A write already in flight must survive its caller's cancellation:
// coder/websocket registers a context.AfterFunc on each write's context and
// closes the whole connection when that context ends (conn.go's
// setupWriteTimeout). A transport carries many callers' frames over one
// connection, so a write that kept one caller's cancellation would let that
// caller's cancel close the shared socket and fail every other caller's next
// frame on a connection nobody closed.
//
// A caller that is already gone must not get its frame written at all. attach's
// pumpTransport reads a frame from stdin and forwards it even after Ctrl-C
// ended the bridge, so a pre-canceled frame that Send still wrote would apply a
// mutation the person cancelled, during shutdown.
//
// Both kinds of caller are covered, because the policy must hold whatever the
// caller's context carries: one with a deadline, and one without. The seam is
// the exact context handed to the library write, so these assertions are about
// what the library is told to watch, not about this package's own bookkeeping.
func TestWSTransportSendCancellationPolicy(t *testing.T) {
	t.Run("in flight survives its caller's cancellation", func(t *testing.T) {
		deadline := time.Now().Add(time.Minute)
		// A caller that carries a deadline is not the only kind. A detach that
		// held only for deadline-bearing callers would still let every other
		// caller's cancellation close the shared socket, so both kinds run the
		// same gated assertion.
		for _, tc := range []struct {
			name      string
			newCaller func(t *testing.T) (context.Context, context.CancelFunc)
			verify    func(t *testing.T, writeCtx context.Context)
		}{
			{
				name: "with a deadline",
				newCaller: func(t *testing.T) (context.Context, context.CancelFunc) {
					return context.WithDeadline(context.WithValue(t.Context(), wsTransportPingContextKey{}, "value"), deadline)
				},
				verify: func(t *testing.T, writeCtx context.Context) {
					t.Helper()
					if got := writeCtx.Value(wsTransportPingContextKey{}); got != "value" {
						t.Fatalf("write context value = %v, want the caller's value carried through", got)
					}
					gotDeadline, ok := writeCtx.Deadline()
					if !ok || !gotDeadline.Equal(deadline) {
						t.Fatalf("write context deadline = %v (%t), want the caller's deadline %v kept", gotDeadline, ok, deadline)
					}
				},
			},
			{
				name: "without a deadline",
				newCaller: func(t *testing.T) (context.Context, context.CancelFunc) {
					return context.WithCancel(t.Context())
				},
				verify: func(t *testing.T, writeCtx context.Context) {
					t.Helper()
					if gotDeadline, ok := writeCtx.Deadline(); ok {
						t.Fatalf("write context deadline = %v, want none for a caller that set none", gotDeadline)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				entered, release := make(chan context.Context, 1), make(chan struct{})
				var releaseOnce sync.Once
				releaseWrite := func() { releaseOnce.Do(func() { close(release) }) }
				var senders sync.WaitGroup
				restoreWrite := installWriteWebSocket(t, func(_ *websocket.Conn, ctx context.Context, _ websocket.MessageType, _ []byte) error {
					entered <- ctx
					<-release
					return nil
				})
				// Release the parked write and wait for its sender before the seam
				// is restored: an assertion that fails here must not leave a
				// goroutine inside this test's replacement for the rest of the
				// process.
				t.Cleanup(func() {
					releaseWrite()
					senders.Wait()
					restoreWrite()
				})
				transport := &WSTransport{conn: &websocket.Conn{}}

				callerCtx, cancelCaller := tc.newCaller(t)
				defer cancelCaller()
				senders.Add(1)
				done := make(chan error, 1)
				go func() {
					defer senders.Done()
					done <- transport.Send(callerCtx, RequestMessage(NewIntID(1), MethodThreadList, ThreadListParams{}))
				}()
				var writeCtx context.Context
				select {
				case writeCtx = <-entered:
				case <-time.After(5 * time.Second):
					t.Fatal("the write never reached the transport")
				}
				if writeCtx == callerCtx {
					t.Fatal("the write ran on the caller's own context: its cancellation would close the shared connection")
				}
				cancelCaller()
				if err := writeCtx.Err(); err != nil {
					t.Fatalf("the in-flight write context ended with the caller's cancellation: %v", err)
				}
				tc.verify(t, writeCtx)
				releaseWrite()
				if err := <-done; err != nil {
					t.Fatalf("send: %v", err)
				}
			})
		}
	})

	t.Run("a caller that is already gone writes nothing", func(t *testing.T) {
		writeCalls := 0
		restoreWrite := installWriteWebSocket(t, func(_ *websocket.Conn, _ context.Context, _ websocket.MessageType, _ []byte) error {
			writeCalls++
			return nil
		})
		t.Cleanup(restoreWrite)
		transport := &WSTransport{conn: &websocket.Conn{}}

		callerCtx, cancelCaller := context.WithCancel(t.Context())
		cancelCaller()
		err := transport.Send(callerCtx, RequestMessage(NewIntID(2), MethodThreadList, ThreadListParams{}))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("send error = %v, want context.Canceled", err)
		}
		if writeCalls != 0 {
			t.Fatalf("the library write ran %d times for a frame whose caller had already gone, want 0", writeCalls)
		}
	})
}

// installWriteWebSocket replaces the library write with fn and returns the
// restore. The transport's write seam is process-wide, so a test that swaps it
// must put it back before another test sends anything.
func installWriteWebSocket(t *testing.T, fn func(*websocket.Conn, context.Context, websocket.MessageType, []byte) error) func() {
	t.Helper()
	previous := writeWebSocket
	writeWebSocket = fn
	var once sync.Once
	return func() { once.Do(func() { writeWebSocket = previous }) }
}

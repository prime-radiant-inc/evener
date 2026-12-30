package appwire

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"

	"primeradiant.com/evener/internal/testwait"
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

func TestDialWebSocketWithHeadersRejectsInvalidURL(t *testing.T) {
	transport, err := DialWebSocketWithHeaders(t.Context(), "://bad", nil, nil)
	if err == nil {
		_ = transport.Close()
		t.Fatal("dial of an invalid URL succeeded")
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

	exts := testwait.Receive(t, "the server's observation of the upgrade request", offered)
	if !strings.Contains(exts, "permessage-deflate") {
		t.Fatalf("upgrade Sec-WebSocket-Extensions = %q, want it to offer permessage-deflate", exts)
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

// gatedWriteFloor separates a frame's payload write from a frame header, a
// write-buffer flush, or a control frame. coder/websocket writes an unmasked
// payload as one large Write once its 4 KiB write buffer flushes, so a write
// above this floor is a frame payload; holding it holds the connection's write
// lock.
const gatedWriteFloor = 16 << 10

// gatedConnGate holds each frame-payload write of a connection until the test
// admits it, and reports the payload size as it enters.
type gatedConnGate struct {
	entered  chan int
	release  chan struct{}
	once     sync.Once
	mu       sync.Mutex
	failNext error
}

func newGatedConnGate() *gatedConnGate {
	return &gatedConnGate{entered: make(chan int, 16), release: make(chan struct{})}
}

// pipeListener is an in-memory net.Listener backed by net.Pipe so websocket
// tests can run inside testing/synctest with fully durable blocking.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn, 1), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		_ = client.Close()
		_ = server.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = client.Close()
		_ = server.Close()
		return nil, ctx.Err()
	}
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// admit releases one held payload write.
func (g *gatedConnGate) admit() { g.release <- struct{}{} }

// admitAll releases every held and future payload write.
func (g *gatedConnGate) admitAll() { g.once.Do(func() { close(g.release) }) }

// failWith makes the next admitted payload write report err instead of
// reaching the socket.
func (g *gatedConnGate) failWith(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failNext = err
}

func (g *gatedConnGate) takeFailure() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	err := g.failNext
	g.failNext = nil
	return err
}

type gatedConnListener struct {
	net.Listener
	gate *gatedConnGate
}

func (l *gatedConnListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &gatedWriteConn{Conn: conn, gate: l.gate}, nil
}

type gatedWriteConn struct {
	net.Conn
	gate *gatedConnGate
}

func (c *gatedWriteConn) Write(p []byte) (int, error) {
	if len(p) > gatedWriteFloor {
		select {
		case c.gate.entered <- len(p):
		default:
		}
		<-c.gate.release
		if err := c.gate.takeFailure(); err != nil {
			return 0, err
		}
	}
	return c.Conn.Write(p)
}

// TestWSTransportSendFragmentsLargePayloadAndAllowsPing pins both halves of the
// large-write behavior. coder/websocket holds the connection's write lock for a
// whole frame, so one unfragmented multi-megabyte message would block a peer
// ping's pong past its 5s bound. Writing in wsSendChunkBytes frames releases
// the lock between frames while still sending one WebSocket message.
func TestWSTransportSendFragmentsLargePayloadAndAllowsPing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const payloadBytes = 3 << 20
		gate := newGatedConnGate()
		sendResult := make(chan error, 1)
		recvDone := make(chan struct{})
		want := ResponseMessage(NewIntID(7), json.RawMessage(`{"pad":"`+strings.Repeat("x", payloadBytes)+`"}`))

		pipes := newPipeListener()
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				sendResult <- err
				close(recvDone)
				return
			}
			transport := NewWSTransport(conn)
			// The client's ping is answered by this read loop's pong, which needs
			// the connection's write lock.
			go func() {
				defer close(recvDone)
				for {
					if _, err := transport.Recv(context.Background()); err != nil {
						return
					}
				}
			}()
			sendResult <- transport.Send(context.Background(), want)
		}))
		server.Listener = &gatedConnListener{Listener: pipes, gate: gate}
		server.Start()
		defer func() {
			server.Close()
			<-recvDone
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		httpClient := &http.Client{Transport: &http.Transport{DialContext: pipes.dial, DisableKeepAlives: true}}
		clientConn, _, err := websocket.Dial(ctx, "ws://pipe", &websocket.DialOptions{HTTPClient: httpClient})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		clientConn.SetReadLimit(appWireWebSocketReadLimit)
		defer func() {
			gate.admitAll()
			_ = clientConn.CloseNow()
		}()

		readDone := make(chan []byte, 1)
		readErr := make(chan error, 1)
		go func() {
			// Read drains the unbuffered pipe so the initial header flush reaches
			// the payload write gate, and also processes the pong for Ping.
			_, data, err := clientConn.Read(ctx)
			if err != nil {
				readErr <- err
				return
			}
			readDone <- data
		}()

		// The first frame's payload is inside the connection's write lock here.
		var firstFrame int
		select {
		case firstFrame = <-gate.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("the transport never started writing the message")
		}
		if firstFrame >= wsSendChunkBytes {
			t.Fatalf("one frame carried %d payload bytes, want at most one %d-byte chunk: the message was not fragmented", firstFrame, wsSendChunkBytes)
		}

		pingCtx, cancelPing := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancelPing()
		pingDone := make(chan error, 1)
		go func() { pingDone <- clientConn.Ping(pingCtx) }()

		// Wait until every goroutine in the bubble is durably blocked: the first
		// fragment is held on gate.release, the server's read loop has read the
		// ping, and its pong is queued on coder/websocket's writeFrameLock.
		synctest.Wait()
		select {
		case err := <-pingDone:
			t.Fatalf("the peer ping completed while one frame still held the write lock: %v", err)
		default:
		}

		// Admit exactly one frame. The queued pong takes the write lock ahead of
		// the next frame, so the ping completes while the message is still being
		// written.
		gate.admit()
		select {
		case err := <-pingDone:
			if err != nil {
				t.Fatalf("peer ping during a fragmented write: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the peer ping did not complete between frame writes: the write lock was held for the whole message")
		}
		select {
		case err := <-sendResult:
			t.Fatalf("the send completed before the ping: %v", err)
		default:
		}

		gate.admitAll()
		select {
		case err := <-sendResult:
			if err != nil {
				t.Fatalf("send: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("send did not complete")
		}
		select {
		case data := <-readDone:
			var got struct {
				ID     int64 `json:"id"`
				Result struct {
					Pad string `json:"pad"`
				} `json:"result"`
			}
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if got.ID != 7 {
				t.Fatalf("client got a %d-byte frame with id %d, want the one sent response", len(data), got.ID)
			}
			if len(got.Result.Pad) != payloadBytes {
				t.Fatalf("client read %d payload bytes, want the whole %d", len(got.Result.Pad), payloadBytes)
			}
		case err := <-readErr:
			t.Fatalf("client read: %v", err)
		case <-time.After(10 * time.Second):
			t.Fatal("the client never read the message")
		}
	})
}

// TestWSTransportSendClosesConnectionAfterAFailedChunkedWrite pins the
// recovery from a fragment write that fails partway through a chunked message.
// coder/websocket holds the connection's message-writer lock for the whole
// message and only a successful Close releases it, so a transport that keeps
// the connection after a failed fragment looks healthy while every later Send
// blocks on that lock. The failed send must close the connection instead.
func TestWSTransportSendClosesConnectionAfterAFailedChunkedWrite(t *testing.T) {
	// Two fragments, the second large enough that the write buffer passes it
	// straight through to the gated connection.
	const payloadBytes = 300 << 10
	gate := newGatedConnGate()
	sendResult := make(chan error, 1)
	transportReady := make(chan *WSTransport, 1)
	want := ResponseMessage(NewIntID(9), json.RawMessage(`{"pad":"`+strings.Repeat("x", payloadBytes)+`"}`))

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			sendResult <- err
			return
		}
		transport := NewWSTransport(conn)
		transportReady <- transport
		sendResult <- transport.Send(context.Background(), want)
	}))
	server.Listener = &gatedConnListener{Listener: server.Listener, gate: gate}
	server.Start()
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clientConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	clientConn.SetReadLimit(appWireWebSocketReadLimit)
	defer func() {
		gate.admitAll()
		_ = clientConn.Close(websocket.StatusNormalClosure, "")
	}()
	// Drain the socket so the admitted first fragment cannot stall on a full
	// receive buffer. The read never completes: the message is left unterminated.
	go func() { _, _, _ = clientConn.Read(ctx) }()

	transport := <-transportReady

	// Admit the first fragment so the send reaches the second one.
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the transport never started writing the message")
	}
	gate.admit()

	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the transport never wrote the second fragment")
	}
	injected := errors.New("injected fragment write failure")
	gate.failWith(injected)
	gate.admit()

	select {
	case err := <-sendResult:
		if !errors.Is(err, injected) {
			t.Fatalf("chunked send err = %v, want the injected write failure", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the chunked send did not return after a fragment write failed")
	}

	later := make(chan error, 1)
	go func() {
		later <- transport.Send(context.Background(), ResponseMessage(NewIntID(10), json.RawMessage(`{"ok":true}`)))
	}()
	select {
	case err := <-later:
		if err == nil {
			t.Fatal("a send after a failed chunked write succeeded on the dead connection")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a send after a failed chunked write blocked instead of failing")
	}
}

type capturedFrameObserver struct {
	sent     [][]byte
	received [][]byte
}

func (o *capturedFrameObserver) RecordSend(data []byte) {
	o.sent = append(o.sent, append([]byte(nil), data...))
}

func (o *capturedFrameObserver) RecordRecv(data []byte) {
	o.received = append(o.received, append([]byte(nil), data...))
}

func dialObservedSocket(t *testing.T, ctx context.Context, server *httptest.Server) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), &websocket.DialOptions{HTTPClient: server.Client()})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return conn
}

func TestObservedWSTransportReportsExactWireBytes(t *testing.T) {
	const response = `{ "id": 7, "result": {} }`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "") //nolint:errcheck // test cleanup
		if _, _, err := conn.Read(r.Context()); err != nil {
			t.Errorf("read: %v", err)
			return
		}
		if err := conn.Write(r.Context(), websocket.MessageText, []byte(response)); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer server.Close()

	ctx := context.Background()
	conn := dialObservedSocket(t, ctx, server)
	observer := &capturedFrameObserver{}
	transport := NewObservedWSTransport(conn, observer)
	defer transport.Close() //nolint:errcheck // test cleanup

	if err := transport.Send(ctx, RequestMessage(NewIntID(7), MethodPing, EmptyParams{})); err != nil {
		t.Fatalf("send: %v", err)
	}
	if _, err := transport.Recv(ctx); err != nil {
		t.Fatalf("recv: %v", err)
	}

	if len(observer.sent) != 1 || string(observer.sent[0]) != `{"id":7,"method":"ping","params":{}}` {
		t.Fatalf("observed sends = %q, want exact marshaled request", observer.sent)
	}
	if len(observer.received) != 1 || string(observer.received[0]) != response {
		t.Fatalf("observed receives = %q, want exact response %q", observer.received, response)
	}
}

func TestObservedWSTransportDoesNotReportFailedSend(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		_, _, _ = conn.Read(r.Context())
	}))
	defer server.Close()

	ctx := context.Background()
	conn := dialObservedSocket(t, ctx, server)
	observer := &capturedFrameObserver{}
	transport := NewObservedWSTransport(conn, observer)
	conn.CloseNow()

	if err := transport.Send(ctx, RequestMessage(NewIntID(8), MethodPing, EmptyParams{})); err == nil {
		t.Fatal("Send succeeded after the WebSocket was closed")
	}
	if len(observer.sent) != 0 {
		t.Fatalf("observed sends = %q, want none for failed write", observer.sent)
	}
}

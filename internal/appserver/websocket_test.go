package appserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"primeradiant.com/evener/appwire"
)

// runWebSocketKeepalive pings the peer every interval and cancels the
// connection if a ping is not answered within timeout. A dead peer thus
// surfaces to the recv/send loops as context cancellation rather than an
// indefinite block.
func runWebSocketKeepalive(ctx context.Context, conn wsPinger, cancel context.CancelFunc, gate *webSocketReadGate, interval, timeout time.Duration) {
	runWebSocketKeepaliveWithTicker(ctx, conn, cancel, gate, timeout, realWebSocketKeepaliveTicker{ticker: time.NewTicker(interval)}, nil)
}

func runWebSocketSendLoop(ctx context.Context, transport webSocketSender, send <-chan appwire.Message) {
	runWebSocketSendLoopWithTimeout(ctx, transport, send, webSocketWriteTimeout, nil, nil)
}

func TestServeWebSocketHandlesAppWire(t *testing.T) {
	server := NewServer(ServerConfig{ServerName: "test-server", Version: "test", SourceID: "local"})
	HandleTyped(server.Router(), appwire.MethodThreadList, func(_ context.Context, _ appwire.ThreadListParams) (appwire.ThreadListResponse, error) {
		return appwire.ThreadListResponse{Data: []appwire.Thread{{ID: "th_1"}}}, nil
	})
	httpServer := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	defer httpServer.Close()

	ctx := context.Background()
	transport, err := appwire.DialWebSocket(ctx, "ws"+httpServer.URL[len("http"):], httpServer.Client())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer transport.Close()
	client := appwire.NewClient(transport)
	client.Start(ctx)

	if _, err := client.ThreadList(ctx, appwire.ThreadListParams{}); err == nil {
		t.Fatal("ThreadList before initialize succeeded")
	}
	if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	resp, err := client.ThreadList(ctx, appwire.ThreadListParams{})
	if err != nil {
		t.Fatalf("ThreadList: %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0].ID != "th_1" {
		t.Fatalf("resp=%+v", resp)
	}
}

// TestServeWebSocketNegotiatesPerMessageDeflate pins the server's transport
// compression defaults: a peer that offers RFC 7692 permessage-deflate gets a
// negotiated extension with no context takeover in either direction, and a
// peer that offers nothing keeps an uncompressed connection. Both peers
// round-trip a payload larger than the compression threshold, so the assertion
// covers the negotiated transport rather than whichever bytes a frame carried.
func TestServeWebSocketNegotiatesPerMessageDeflate(t *testing.T) {
	const compressionThreshold = 512
	largePreview := strings.Repeat("compressed scrollback line ", 256)
	if len(largePreview) <= 2*compressionThreshold {
		t.Fatalf("test payload (%d bytes) must exceed twice the compression threshold (%d bytes)", len(largePreview), compressionThreshold)
	}

	server := NewServer(ServerConfig{ServerName: "test-server", Version: "test", SourceID: "local"})
	HandleTyped(server.Router(), appwire.MethodThreadRead, func(_ context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{Thread: appwire.Thread{ID: "th_large", Preview: largePreview}}, nil
	})
	httpServer := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	defer httpServer.Close()
	url := "ws" + httpServer.URL[len("http"):]

	roundTrip := func(t *testing.T, wsConn *websocket.Conn) {
		t.Helper()
		ctx := context.Background()
		transport := appwire.NewWSTransport(wsConn)
		client := appwire.NewClient(transport)
		client.Start(ctx)
		defer transport.Close() //nolint:errcheck // test cleanup

		if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		resp, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: "local:th_large"})
		if err != nil {
			t.Fatalf("ThreadRead: %v", err)
		}
		if resp.Thread.Preview != largePreview {
			t.Fatalf("round-tripped preview differs: %d bytes, want %d", len(resp.Thread.Preview), len(largePreview))
		}
	}

	t.Run("offering permessage-deflate", func(t *testing.T) {
		ctx := context.Background()
		wsConn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{
			HTTPClient:      httpServer.Client(),
			CompressionMode: websocket.CompressionNoContextTakeover,
		})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		ext := resp.Header.Get("Sec-WebSocket-Extensions")
		for _, want := range []string{"permessage-deflate", "server_no_context_takeover", "client_no_context_takeover"} {
			if !strings.Contains(ext, want) {
				t.Fatalf("Sec-WebSocket-Extensions = %q, want it to contain %q", ext, want)
			}
		}
		roundTrip(t, wsConn)
	})

	t.Run("without permessage-deflate", func(t *testing.T) {
		ctx := context.Background()
		wsConn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{
			HTTPClient:      httpServer.Client(),
			CompressionMode: websocket.CompressionDisabled,
		})
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		if ext := resp.Header.Get("Sec-WebSocket-Extensions"); ext != "" {
			t.Fatalf("Sec-WebSocket-Extensions = %q, want none for a peer that offered none", ext)
		}
		roundTrip(t, wsConn)
	})
}

func TestServeWebSocketPingsIdleReaderWhileBusyRPCHandlerRuns(t *testing.T) {
	server := NewServer(ServerConfig{ServerName: "test-server", Version: "test", SourceID: "local"})
	ticker := newControlledKeepaliveTicker()
	decision := make(chan bool, 2)
	server.keepaliveTickerFactory = func(time.Duration) webSocketKeepaliveTicker { return ticker }
	server.keepaliveDecision = func(ok bool) { decision <- ok }

	handlerStarted := make(chan struct{})
	releaseHandler := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHandler) }) }
	defer release()
	HandleTyped(server.Router(), appwire.MethodThreadRead, func(ctx context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		close(handlerStarted)
		<-releaseHandler
		return appwire.ThreadReadResponse{Thread: appwire.Thread{ID: "th_held"}}, nil
	})
	httpServer := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	defer httpServer.Close()

	idlePingSeen := make(chan struct{}, 1)
	ctx := context.Background()
	wsConn, _, err := websocket.Dial(ctx, "ws"+httpServer.URL[len("http"):], &websocket.DialOptions{
		HTTPClient: httpServer.Client(),
		OnPingReceived: func(context.Context, []byte) bool {
			select {
			case idlePingSeen <- struct{}{}:
			default:
			}
			return true
		},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	transport := appwire.NewWSTransport(wsConn)
	client := appwire.NewClient(transport)
	client.Start(ctx)
	defer transport.Close() //nolint:errcheck // test cleanup

	if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	result := make(chan error, 1)
	go func() {
		_, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: "local:th_held"})
		result <- err
	}()
	select {
	case <-handlerStarted:
	case <-time.After(time.Second):
		t.Fatal("ordinary RPC handler did not become ready")
	}

	// Drive the actual ServeWebSocket keepalive goroutine while HandleMessage is
	// held busy in a handler goroutine. A slow read dispatches on its own
	// goroutine, which keeps the receive loop reading, so the gate observes an
	// available reader and the keepalive pings even while the RPC handler is
	// still held.
	//
	// The receive loop's transition back to an available reader is not ordered
	// against the handler goroutine reaching handlerStarted: dispatchMessage
	// runs a slow-read handler on its own goroutine, so a tick can land while
	// the loop is still between readerUnavailable() and its next
	// readerAvailable(). Each tick reports one gate decision, so the condition
	// under test is the first attempted decision, not the decision from the
	// first tick. The receive loop deterministically parks in Recv with the
	// reader available while the handler is held, so this wait terminates
	// rather than polling a window.
	busyPingDeadline := time.NewTimer(time.Minute)
	defer busyPingDeadline.Stop()
	released := false
	for !released {
		ticker.Tick()
		select {
		case attempted := <-decision:
			if attempted {
				release()
				released = true
			}
		case <-idlePingSeen:
			release()
			released = true
		case <-busyPingDeadline.C:
			t.Fatal("keepalive never attempted a ping while the receive loop was free and the RPC handler was busy")
		}
	}

	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("held RPC failed after exact release: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("held RPC did not complete after exact release")
	}
	// Receiving the RPC response does not order the send goroutine against the
	// receive loop's next readerAvailable transition, so drive controlled ticks
	// until the keepalive observes that transition and pings the idle peer.
	//
	// Under concurrent dispatch the ping is what proves the fix this test was
	// renamed around: the heartbeat answers while the held handler is busy.
	sawAvailablePing := false
	availableDeadline := time.NewTimer(time.Second)
	defer availableDeadline.Stop()
	for !sawAvailablePing {
		ticker.Tick()
		select {
		case attempted := <-decision:
			if attempted {
				sawAvailablePing = true
			}
		case <-availableDeadline.C:
			t.Fatal("keepalive did not observe the available reader")
		}
	}

	select {
	case <-idlePingSeen:
	case <-time.After(time.Second):
		t.Fatal("idle keepalive never attempted a native ping")
	}
}

func TestServeWebSocketPushesNotificationsToSubscribedThread(t *testing.T) {
	server := NewServer(ServerConfig{ServerName: "test-server", Version: "test", SourceID: "local"})
	HandleTyped(server.Router(), appwire.MethodThreadRead, func(ctx context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		Subscribe(ctx, "th_1")
		return appwire.ThreadReadResponse{Thread: appwire.Thread{ID: "th_1"}}, nil
	})
	httpServer := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	defer httpServer.Close()

	ctx := context.Background()
	transport, err := appwire.DialWebSocket(ctx, "ws"+httpServer.URL[len("http"):], httpServer.Client())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer transport.Close()
	client := appwire.NewClient(transport)
	client.Start(ctx)

	if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if _, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: "local:th_1"}); err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}

	server.Broadcast("th_1", appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{
		ThreadID: "th_1",
		Status:   appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
	})

	select {
	case got := <-client.Notifications():
		if got.Method != appwire.NotifyThreadStatusChanged {
			t.Fatalf("method=%q", got.Method)
		}
		var params appwire.ThreadStatusChangedParams
		if err := json.Unmarshal(got.Params, &params); err != nil {
			t.Fatalf("unmarshal params: %v", err)
		}
		if params.ThreadID != "th_1" {
			t.Fatalf("params.ThreadID=%q, want %q", params.ThreadID, "th_1")
		}
		if params.Status.Type != appwire.ThreadStatusActive {
			t.Fatalf("params.Status.Type=%q, want %q", params.Status.Type, appwire.ThreadStatusActive)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for notification")
	}
}

func TestServeWebSocketUnsubscribeStopsThreadDelivery(t *testing.T) {
	server := NewServer(ServerConfig{ServerName: "test-server", Version: "test", SourceID: "local"})
	HandleTyped(server.Router(), appwire.MethodThreadRead, func(ctx context.Context, _ appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		Subscribe(ctx, "th_1")
		return appwire.ThreadReadResponse{Thread: appwire.Thread{ID: "th_1"}}, nil
	})
	HandleTyped(server.Router(), appwire.MethodThreadUnsubscribe, func(ctx context.Context, params appwire.ThreadUnsubscribeParams) (appwire.EmptyResponse, error) {
		Unsubscribe(ctx, params.ThreadID)
		return appwire.EmptyResponse{}, nil
	})
	httpServer := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
	defer httpServer.Close()

	ctx := context.Background()
	transport, err := appwire.DialWebSocket(ctx, "ws"+httpServer.URL[len("http"):], httpServer.Client())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer transport.Close()
	client := appwire.NewClient(transport)
	client.Start(ctx)

	if _, err := client.Initialize(ctx, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	if _, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: "local:th_1"}); err != nil {
		t.Fatalf("ThreadRead: %v", err)
	}
	if server.SubscriberCount("th_1") != 1 {
		t.Fatalf("subscriber count after read = %d, want 1", server.SubscriberCount("th_1"))
	}

	if _, err := client.ThreadUnsubscribe(ctx, appwire.ThreadUnsubscribeParams{ThreadID: "th_1"}); err != nil {
		t.Fatalf("ThreadUnsubscribe: %v", err)
	}
	if server.SubscriberCount("th_1") != 0 {
		t.Fatalf("subscriber count after unsubscribe = %d, want 0", server.SubscriberCount("th_1"))
	}

	// After the unsubscribe the connection must no longer receive the
	// thread's notifications.
	server.Broadcast("th_1", appwire.NotifyThreadStatusChanged, appwire.ThreadStatusChangedParams{
		ThreadID: "th_1",
		Status:   appwire.ThreadStatus{Type: appwire.ThreadStatusActive},
	})
	select {
	case got := <-client.Notifications():
		t.Fatalf("notification delivered after unsubscribe: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}

	// Unsubscribe is idempotent: a second call still succeeds.
	if _, err := client.ThreadUnsubscribe(ctx, appwire.ThreadUnsubscribeParams{ThreadID: "th_1"}); err != nil {
		t.Fatalf("second ThreadUnsubscribe: %v", err)
	}
}

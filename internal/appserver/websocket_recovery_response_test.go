package appserver

import (
	"context"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

// TestServeWebSocketForceStopClearsRecoveryBeforeResponseIsSent pins the fix
// for a production race: recoveryRunning, the guard that refuses a second
// concurrent force-stop request on a connection, used to clear in a defer
// once the force-stop handler goroutine returned. That raced the same
// response's delivery to the client — the send loop still had to dequeue and
// transmit the frame, and nothing ordered that against the goroutine's
// trivial deferred cleanup — so a client sending a second, fully sequential
// force stop right behind the first could have it arrive and be checked
// before the defer ran, and be refused with "force stop is already running"
// for a recovery that had already finished
// (TestDaemonActionRefusesStaleRenderedIdentity's flake).
//
// The fix clears the flag before the response is enqueued rather than after
// the handler goroutine returns, which gives a real ordering guarantee
// instead of a race: a channel send happens before the corresponding receive
// completes, so the send loop can never dequeue (and so never transmit) the
// force-stop response before the flag is already false. This test proves
// exactly that ordering, deterministically: it gates the transport so the
// send loop parks the instant it tries to write the force-stop response, and
// asserts recoveryRunning is already false at that point — before the
// client could possibly have received the response and issued another
// request.
func TestServeWebSocketForceStopClearsRecoveryBeforeResponseIsSent(t *testing.T) {
	server := NewServer(ServerConfig{ServerName: "test-server", Version: "test", SourceID: "local"})
	gate := &gatedSendTransport{blocked: make(chan struct{}, 1), release: make(chan struct{})}
	server.wrapWebSocketTransport = func(inner webSocketTransport) webSocketTransport {
		gate.webSocketTransport = inner
		return gate
	}
	HandleTyped(server.Router(), appwire.MethodEvenerThreadForceStop, func(context.Context, appwire.ThreadForceStopParams) (appwire.EmptyResponse, error) {
		return appwire.EmptyResponse{}, nil
	})
	httpServer := serveWebSocketHTTP(t, server)
	transport := dialRawAppWire(t, httpServer)
	initializeRaw(t, transport)
	conn := registeredConnection(t, server)

	gate.gated.Store(true)
	sendRaw(t, transport, rawRequest(t, 2, appwire.MethodEvenerThreadForceStop, appwire.ThreadForceStopParams{Ref: "local:owner"}))
	waitFor(t, "send loop to park writing the force-stop response", gate.blocked)

	conn.mu.RLock()
	busy := conn.recoveryRunning
	conn.mu.RUnlock()
	if busy {
		t.Fatal("recoveryRunning was still true while the force-stop response was gated for delivery: a client that received this response and immediately sent another force stop would have been wrongly refused")
	}
	close(gate.release)
}

// withGatedForceStopServer builds a real-WebSocket server whose transport Send
// parks after the gate is armed, with a force-stop handler that succeeds.
func withGatedForceStopServer(t *testing.T, run func(*testing.T, *Connection, *appwire.WSTransport, *gatedSendTransport)) {
	t.Helper()
	server := NewServer(ServerConfig{ServerName: "test-server", Version: "test", SourceID: "local"})
	gate := &gatedSendTransport{blocked: make(chan struct{}, 1), release: make(chan struct{})}
	server.wrapWebSocketTransport = func(inner webSocketTransport) webSocketTransport {
		gate.webSocketTransport = inner
		return gate
	}
	HandleTyped(server.Router(), appwire.MethodEvenerThreadForceStop, func(context.Context, appwire.ThreadForceStopParams) (appwire.EmptyResponse, error) {
		return appwire.EmptyResponse{}, nil
	})
	httpServer := serveWebSocketHTTP(t, server)
	transport := dialRawAppWire(t, httpServer)
	initializeRaw(t, transport)
	conn := registeredConnection(t, server)
	run(t, conn, transport, gate)
}

// TestServeWebSocketForceStopRecoveryClearBeforeResponseDelivery pins the
// ordering of recoveryRunning against response delivery and the narrower
// recoveryClearID backpressure gate across a blocked transport Send.
func TestServeWebSocketForceStopRecoveryClearBeforeResponseDelivery(t *testing.T) {
	cases := []struct {
		name string
		run  func(*testing.T, *Connection, *appwire.WSTransport, *gatedSendTransport)
	}{
		{
			name: "clears recovery before response is sent",
			run: func(t *testing.T, conn *Connection, transport *appwire.WSTransport, gate *gatedSendTransport) {
				gate.gated.Store(true)
				sendRaw(t, transport, rawRequest(t, 2, appwire.MethodEvenerThreadForceStop, appwire.ThreadForceStopParams{Ref: "local:owner"}))
				waitFor(t, "send loop to park writing the force-stop response", gate.blocked)

				conn.mu.RLock()
				busy := conn.recoveryRunning
				conn.mu.RUnlock()
				if busy {
					t.Fatal("recoveryRunning was still true while the force-stop response was gated for delivery: a client that received this response and immediately sent another force stop would have been wrongly refused")
				}
				close(gate.release)
			},
		},
		{
			name: "holds backpressure across transport send",
			run: func(t *testing.T, conn *Connection, transport *appwire.WSTransport, gate *gatedSendTransport) {
				frames := collectFrames(transport)

				gate.gated.Store(true)
				sendRaw(t, transport, rawRequest(t, 2, appwire.MethodEvenerThreadForceStop, appwire.ThreadForceStopParams{Ref: "local:owner"}))
				waitFor(t, "send loop to park writing the force-stop response", gate.blocked)

				conn.mu.RLock()
				stillRunning := conn.recoveryRunning
				conn.mu.RUnlock()
				if stillRunning {
					t.Fatal("recoveryRunning was still true while the response was gated for delivery: the #2469 guarantee regressed")
				}

				sendRaw(t, transport, rawRequest(t, 3, appwire.MethodEvenerThreadForceStop, appwire.ThreadForceStopParams{Ref: "local:owner"}))
				testwait.Until(t, "the second force stop's response to be enqueued (proving the server decided its fate before the transport gate is released)", func() bool {
					return len(conn.send) > 0
				})

				close(gate.release)
				var sawBusyRefusal, sawFirstSuccess bool
				deadline := time.After(5 * time.Second)
				for !sawBusyRefusal || !sawFirstSuccess {
					select {
					case msg := <-frames:
						switch {
						case msg.Error != nil && msg.Error.ID.Int64() == 3:
							if msg.Error.Error.Code != appwire.CodeUnavailable {
								t.Fatalf("second force stop error code = %d, want CodeUnavailable", msg.Error.Error.Code)
							}
							sawBusyRefusal = true
						case msg.Response != nil && msg.Response.ID.Int64() == 2:
							sawFirstSuccess = true
						}
					case <-deadline:
						t.Fatalf("timed out waiting for both frames: busyRefusal=%v firstSuccess=%v", sawBusyRefusal, sawFirstSuccess)
					}
				}

				sendRaw(t, transport, rawRequest(t, 4, appwire.MethodEvenerThreadForceStop, appwire.ThreadForceStopParams{Ref: "local:owner"}))
				deadline = time.After(5 * time.Second)
				for {
					select {
					case msg := <-frames:
						if msg.Response != nil && msg.Response.ID.Int64() == 4 {
							return
						}
						if msg.Error != nil && msg.Error.ID.Int64() == 4 {
							t.Fatalf("third force stop, sent after the first's send completed, was refused: %+v", msg.Error)
						}
					case <-deadline:
						t.Fatal("timed out waiting for the third force stop to succeed once the send-pending gate cleared")
					}
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withGatedForceStopServer(t, tc.run)
		})
	}
}

package server

import (
	"context"
	"testing"

	"primeradiant.com/evener/appwire"
)

type appWireMessageConn interface {
	HandleMessage(context.Context, appwire.Message) appwire.Message
}

// appWireTestConn is an initialized in-process AppWire connection. Requests
// still travel through HandleMessage, so admission, mutation bookkeeping and
// error encoding run exactly as they do over a socket.
type appWireTestConn struct {
	t       testing.TB
	conn    appWireMessageConn
	ctx     context.Context
	nextID  int64
	initMsg appwire.Message
}

func newAppWireTestConn(t testing.TB, srv *Server) *appWireTestConn {
	return newAppWireTestConnContext(context.Background(), t, srv)
}

func newAppWireTestConnContext(ctx context.Context, t testing.TB, srv *Server) *appWireTestConn {
	t.Helper()
	c := &appWireTestConn{t: t, conn: srv.AppServer().NewConnection("test"), ctx: ctx, nextID: 1}
	c.initMsg = initializeAppWireConn(t, c.conn, ctx)
	return c
}

// initializeAppWireConn performs the handshake every in-process request needs
// and returns the raw initialize reply for tests that inspect it.
func initializeAppWireConn(t testing.TB, conn appWireMessageConn, ctx context.Context) appwire.Message {
	t.Helper()
	msg := conn.HandleMessage(ctx, appwire.RequestMessage(appwire.NewIntID(1), appwire.MethodInitialize, appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}))
	if msg.Kind() != appwire.MessageResponse {
		t.Fatalf("initialize: got %v (%+v), want response", msg.Kind(), msg.Error)
	}
	return msg
}

// send advances the request id and returns the raw reply.
func (c *appWireTestConn) send(method string, params any) appwire.Message {
	c.nextID++
	return c.conn.HandleMessage(c.ctx, appwire.RequestMessage(appwire.NewIntID(c.nextID), method, params))
}

// appWireResponse sends one request and returns the raw reply after checking it
// is a successful response.
func appWireResponse(t testing.TB, c *appWireTestConn, method string, params any) appwire.Message {
	t.Helper()
	msg := c.send(method, params)
	if msg.Kind() != appwire.MessageResponse {
		t.Fatalf("%s: got %v (%+v), want response", method, msg.Kind(), msg.Error)
	}
	return msg
}

// appWireCall sends one request and returns its response result after checking
// the reply is a successful response of the requested type.
func appWireCall[T any](t testing.TB, c *appWireTestConn, method string, params any) T {
	t.Helper()
	return appWireResult[T](t, method, appWireResponse(t, c, method, params))
}

// appWireCallError sends one request and returns its wire error after checking
// the reply is an error response.
func appWireCallError(t testing.TB, c *appWireTestConn, method string, params any) appwire.WireError {
	t.Helper()
	msg := c.send(method, params)
	if msg.Kind() != appwire.MessageError {
		t.Fatalf("%s: got %v (%+v), want error", method, msg.Kind(), msg.Response)
	}
	return msg.Error.Error
}

func appWireResult[T any](t testing.TB, method string, msg appwire.Message) T {
	t.Helper()
	if msg.Kind() != appwire.MessageResponse {
		t.Fatalf("%s: got %v (%+v), want response", method, msg.Kind(), msg.Error)
	}
	out, ok := msg.Response.Result.(T)
	if !ok {
		t.Fatalf("%s result=%T (%+v)", method, msg.Response.Result, msg)
	}
	return out
}

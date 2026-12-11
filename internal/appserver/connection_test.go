package appserver

import (
	"context"
	"testing"

	"primeradiant.com/evener/appwire"
)

// TestNotify pins that a handler's notification reaches the connection its
// context carries, and that a context without a usable connection, or an
// empty method, sends nothing and does not panic.
func TestNotify(t *testing.T) {
	server := NewServer(ServerConfig{})
	conn := server.NewConnection("conn-notify")
	server.registerConnection(conn)
	withConn := context.WithValue(context.Background(), connectionContextKey{}, conn)
	for _, tc := range []struct {
		name         string
		ctx          context.Context
		method       string
		wantEnqueued bool
	}{
		{name: "connection in context", ctx: withConn, method: "test/method", wantEnqueued: true},
		{name: "empty method", ctx: withConn, method: ""},
		{name: "no connection in context", ctx: context.Background(), method: "test/method"},
		{name: "nil connection in context", ctx: context.WithValue(context.Background(), connectionContextKey{}, (*Connection)(nil)), method: "test/method"},
		{name: "context value is not a connection", ctx: context.WithValue(context.Background(), connectionContextKey{}, "not a connection"), method: "test/method"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			Notify(tc.ctx, tc.method, map[string]string{"key": "value"})
			select {
			case msg := <-conn.send:
				if !tc.wantEnqueued {
					t.Fatalf("Notify enqueued %+v, want nothing", msg)
				}
				if msg.Notification == nil || msg.Notification.Method != tc.method {
					t.Fatalf("Notify enqueued %+v, want a %q notification", msg, tc.method)
				}
			default:
				if tc.wantEnqueued {
					t.Fatal("Notify enqueued nothing for the context's connection")
				}
			}
		})
	}
}

func TestWithoutConnectionDetachesSubscriptionAndPreservesValues(t *testing.T) {
	server := NewServer(ServerConfig{})
	conn := server.NewConnection("conn-detach")
	server.registerConnection(conn)

	type markerKey struct{}
	baseCtx, cancel := context.WithCancel(context.WithValue(context.Background(), markerKey{}, "keep"))
	defer cancel()
	withConn := context.WithValue(baseCtx, connectionContextKey{}, conn)
	withConn = context.WithValue(withConn, requestIDContextKey{}, "req-1")

	detached := WithoutConnection(withConn)
	if got, _ := detached.Value(markerKey{}).(string); got != "keep" {
		t.Fatalf("marker value = %q, want keep", got)
	}
	if err := SubscribeWithAdmission(detached, "local:thread-1", false); err != nil {
		t.Fatalf("SubscribeWithAdmission(detached) = %v, want nil", err)
	}
	if got := server.SubscriberCount("local:thread-1"); got != 0 {
		t.Fatalf("SubscriberCount = %d, want 0 after WithoutConnection", got)
	}
	cancel()
	if detached.Err() == nil {
		t.Fatal("detached context did not inherit cancellation")
	}
}

func TestScheduleMethodsUseConcurrentDispatch(t *testing.T) {
	for _, method := range []string{
		appwire.MethodEvenerHubScheduleList,
		appwire.MethodEvenerHubScheduleRuns,
		appwire.MethodEvenerHubScheduleSetEnabled,
		appwire.MethodEvenerHubScheduleRunNow,
		appwire.MethodEvenerHubScheduleDelete,
	} {
		if !concurrentDispatchMethod(method) {
			t.Fatalf("concurrentDispatchMethod(%q) = false, want true", method)
		}
	}
}

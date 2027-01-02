package mcp

import (
	"context"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestConnectAndAdmit_NilTransportReturnsError(t *testing.T) {
	ctx := context.Background()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "evener", Version: "v1"}, nil)

	cases := []struct {
		name      string
		transport mcpsdk.Transport
	}{
		{name: "untyped nil", transport: nil},
		{name: "typed nil CommandTransport", transport: (*mcpsdk.CommandTransport)(nil)},
		{name: "typed nil StreamableClientTransport", transport: (*mcpsdk.StreamableClientTransport)(nil)},
		{name: "typed nil SSEClientTransport", transport: (*mcpsdk.SSEClientTransport)(nil)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess, err := connectAndAdmit(ctx, client, tc.transport)
			if err == nil {
				t.Fatalf("expected error for %s, got nil (sess=%v)", tc.name, sess)
			}
			if sess != nil {
				t.Fatalf("expected nil session for %s, got %v", tc.name, sess)
			}
		})
	}
}

func TestReconnect_NilTransportDoesNotPanic(t *testing.T) {
	ctx := context.Background()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "evener", Version: "v1"}, nil)

	cases := []struct {
		name      string
		transport mcpsdk.Transport
	}{
		{name: "untyped nil", transport: nil},
		{name: "typed nil CommandTransport", transport: (*mcpsdk.CommandTransport)(nil)},
		{name: "typed nil StreamableClientTransport", transport: (*mcpsdk.StreamableClientTransport)(nil)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &conn{
				name:   "s",
				status: "connected",
				client: client,
				dial: func(context.Context) (mcpsdk.Transport, error) {
					return tc.transport, nil
				},
			}
			sess, ok := c.reconnect(ctx)
			if ok || sess != nil {
				t.Fatalf("expected reconnect failure for %s, got ok=%v sess=%v", tc.name, ok, sess)
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			if c.reconnecting {
				t.Fatal("reconnecting flag should be cleared after nil transport failure")
			}
			if c.lastErr == nil {
				t.Fatal("expected non-nil lastErr after nil transport failure")
			}
		})
	}
}

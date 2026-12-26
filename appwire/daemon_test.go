package appwire

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// daemonRoundTrip drives one typed client call against the in-memory
// transport, asserts the requested method, answers with result, and returns
// the decoded typed response plus the written request frame.
func daemonRoundTrip[Resp any](t *testing.T, wantMethod string, result any, call func(context.Context, *Client) (Resp, error)) (Resp, Message) {
	t.Helper()
	transport := newMemoryTransport()
	client := NewClient(transport)
	ctx := t.Context()
	client.Start(ctx)
	type outcome struct {
		resp Resp
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		resp, err := call(ctx, client)
		done <- outcome{resp, err}
	}()
	var written Message
	select {
	case written = <-transport.writes:
	case <-time.After(time.Second):
		t.Fatal("request was not written")
	}
	if written.Request.Method != wantMethod {
		t.Fatalf("method=%q, want %q", written.Request.Method, wantMethod)
	}
	transport.reads <- ResponseMessage(written.Request.ID, result)
	select {
	case out := <-done:
		if out.err != nil {
			t.Fatalf("%s: %v", wantMethod, out.err)
		}
		return out.resp, written
	case <-time.After(time.Second):
		t.Fatal("response was not routed")
	}
	var zero Resp
	return zero, written
}

func TestClientDaemonStatusRoundTrip(t *testing.T) {
	resp, _ := daemonRoundTrip(t, MethodEvenerDaemonStatus,
		DaemonStatusResponse{Lifecycle: DaemonLifecycle{Phase: "resident", TimeoutMillis: 0, Blockers: []DaemonBlocker{}}},
		func(ctx context.Context, c *Client) (DaemonStatusResponse, error) {
			return c.DaemonStatus(ctx, DaemonStatusParams{})
		})
	if resp.Lifecycle.Phase != "resident" || resp.Lifecycle.Blockers == nil {
		t.Fatalf("resp=%+v", resp)
	}
}

func TestClientDaemonRetireRoundTrip(t *testing.T) {
	identity := DaemonIdentity{Ref: "local:root", PID: 4242, StartedAt: "2026-09-12T10:00:00Z", Generation: "9f86d081"}
	resp, written := daemonRoundTrip(t, MethodEvenerDaemonRetire,
		DaemonRetireResponse{Accepted: true, Lifecycle: DaemonLifecycle{Phase: "preparing", TimeoutMillis: 900000, Blockers: []DaemonBlocker{}}},
		func(ctx context.Context, c *Client) (DaemonRetireResponse, error) {
			return c.DaemonRetire(ctx, DaemonRetireParams{Identity: identity})
		})
	if !resp.Accepted || resp.Lifecycle.Phase != "preparing" {
		t.Fatalf("resp=%+v", resp)
	}
	var params DaemonRetireParams
	if err := json.Unmarshal(written.Request.Params, &params); err != nil {
		t.Fatalf("params decode: %v", err)
	}
	if params.Identity != identity {
		t.Fatalf("identity on wire = %+v, want %+v", params.Identity, identity)
	}
}

func TestClientDaemonListRoundTrip(t *testing.T) {
	resp, _ := daemonRoundTrip(t, MethodEvenerDaemonList,
		DaemonListResponse{DefaultTimeoutMillis: 900000, Daemons: []DaemonResident{{
			Identity: DaemonIdentity{Ref: "local:root", PID: 4242}, Compatibility: "compatible", ProbeState: "current",
		}}},
		func(ctx context.Context, c *Client) (DaemonListResponse, error) {
			return c.DaemonList(ctx, DaemonListParams{})
		})
	if resp.DefaultTimeoutMillis != 900000 || len(resp.Daemons) != 1 || resp.Daemons[0].Identity.PID != 4242 {
		t.Fatalf("resp=%+v", resp)
	}
}

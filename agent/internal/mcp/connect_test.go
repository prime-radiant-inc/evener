package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// These tests cover RegisterTools' per-server register-stage outcomes: a
// server whose tools fail validation or collide with an existing name is
// demoted to "failed" and reported in the returned []ServerOutcome, but the
// batch keeps going. Two properties are load-bearing and easy to get subtly
// wrong, so each gets its own test:
//
//   - Rollback must remove ONLY the names the failing server itself
//     registered before hitting the failure — never a name that belongs to
//     an earlier server that already won that name.
//   - ToolDefinitions() must reflect the post-register state: a server
//     demoted to "failed" during RegisterTools contributes no definitions.

// newRollbackTestServer builds an in-memory MCP server named name, exposing
// one no-op tool per entry in toolNames, and returns the client-side
// transport ready for NewManager. The handler is never invoked by these
// tests; only tool discovery and namespaced-name registration are exercised.
func newRollbackTestServer(t *testing.T, name string, toolNames ...string) mcpsdk.Transport {
	t.Helper()
	_, ct := newManagerInMemoryToolsServer(t, name, toolNames...)
	return ct
}

// TestMCPManager_RegisterTools_RollbackSparesWinner is the I3 contract test.
// Server configs "foo_bar" and "foo-bar" sanitize to the same namespaced
// prefix ("foo_bar__..."), so their "y" tools collide once both are
// discovered. "foo_bar" registers first (the winner) and its two tools
// ("foo_bar__x", "foo_bar__y") succeed outright. "foo-bar" (the loser)
// registers its own non-colliding tool ("foo_bar__w") first, then hits the
// collision on "foo_bar__y" — which already belongs to the winner. Only
// "foo-bar"'s own "foo_bar__w" must be rolled back; "foo_bar__y" must
// survive untouched because it was never in "foo-bar"'s own added list.
func TestMCPManager_RegisterTools_RollbackSparesWinner(t *testing.T) {
	ctx := context.Background()

	ctWinner := newRollbackTestServer(t, "winner", "x", "y")
	ctLoser := newRollbackTestServer(t, "loser", "w", "y")

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "foo_bar", Type: "stdio"},
		{Name: "foo-bar", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ctWinner), staticDial(ctLoser)})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	regOutcomes := mgr.RegisterTools(reg)

	if len(regOutcomes) != 1 || regOutcomes[0].Name != "foo-bar" || regOutcomes[0].Stage != "register" {
		t.Fatalf("want one register outcome for server %q, got %+v", "foo-bar", regOutcomes)
	}
	if regOutcomes[0].Err == nil || !strings.Contains(regOutcomes[0].Err.Error(), "foo_bar__y") {
		t.Errorf("outcome error %v does not mention the colliding name foo_bar__y", regOutcomes[0].Err)
	}

	// The winner's tools survive untouched, including the colliding name.
	if reg.Get("foo_bar__x") == nil {
		t.Error("winner's foo_bar__x should survive")
	}
	if reg.Get("foo_bar__y") == nil {
		t.Error("winner's foo_bar__y (the collision winner) should survive")
	}
	// The loser's own, previously-successful registration must be rolled back.
	if reg.Get("foo_bar__w") != nil {
		t.Error("loser's own foo_bar__w should have been rolled back")
	}

	servers := mgr.Servers()
	byName := make(map[string]mcpconfig.ServerInfo, len(servers))
	for _, s := range servers {
		byName[s.Name] = s
	}
	if got := byName["foo-bar"]; got.Status != "failed" {
		t.Errorf("loser server status = %q, want failed (%+v)", got.Status, got)
	}
	if got := byName["foo_bar"]; got.Status != "connected" {
		t.Errorf("winner server status = %q, want connected (%+v)", got.Status, got)
	}
}

// TestMCPManager_ToolDefinitions_DefinitionsRebuiltAfterRegisterFailure is the
// I1 contract test: ToolDefinitions() must be rebuilt from the registered
// set, not the connected set. A server whose one tool fails name validation
// contributes zero entries once RegisterTools has run, while a healthy
// sibling's tool remains present.
func TestMCPManager_ToolDefinitions_DefinitionsRebuiltAfterRegisterFailure(t *testing.T) {
	ctx := context.Background()

	// "longservername__" (16 chars) + a 60-char tool name = 76 chars, over
	// the 64-char provider limit — fails validation at register time.
	longToolName := strings.Repeat("a", 60)
	ctLong := newRollbackTestServer(t, "longservername_src", longToolName)
	ctHealthy := newRollbackTestServer(t, "healthy_src", "ping")

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "longservername", Type: "stdio"},
		{Name: "healthy", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ctLong), staticDial(ctHealthy)})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	regOutcomes := mgr.RegisterTools(reg)
	if len(regOutcomes) != 1 || regOutcomes[0].Name != "longservername" || regOutcomes[0].Stage != "register" {
		t.Fatalf("want one register outcome for server %q, got %+v", "longservername", regOutcomes)
	}

	defs := mgr.ToolDefinitions()
	if len(defs) != 1 || defs[0].Name != "healthy__ping" {
		names := make([]string, len(defs))
		for i, d := range defs {
			names[i] = d.Name
		}
		t.Fatalf("ToolDefinitions() = %v, want exactly [healthy__ping]", names)
	}
	if reg.Get("healthy__ping") == nil {
		t.Error("healthy sibling's tool should be registered")
	}
}

// These tests cover NewManager's per-server failure arms that the happy-path
// in-memory and real-server tests never reach: a config whose transport can't
// be built, a transport whose Connect fails, and a connected server whose
// tools/list call returns an error. NewManager treats each of
// these as a non-fatal per-server connect outcome rather than aborting the
// whole batch: the manager is always returned (never nil, for a non-empty
// config list) and the offending server is recorded in the returned
// []ServerOutcome and in Servers() as status "failed". All three are
// deterministic and hermetic (no subprocess, no network).

// intg_failConnectTransport is an mcpsdk.Transport whose Connect always fails,
// exercising the NewManager Connect-error arm.
type intg_failConnectTransport struct{ err error }

func (t intg_failConnectTransport) Connect(context.Context) (mcpsdk.Connection, error) {
	return nil, t.err
}

func TestNewManager_TransportBuildError(t *testing.T) {
	// nil transports forces NewManager to build one from the config; a stdio
	// config with no command is invalid, so transportForConfig fails.
	mgr, outcomes := NewManager(context.Background(), []mcpconfig.ServerConfig{
		{Name: "nocmd", Type: "stdio"},
	}, nil)
	if mgr == nil {
		t.Fatal("expected a non-nil manager even when a server fails to build its transport")
	}
	defer mgr.Close()
	if len(outcomes) != 1 || outcomes[0].Name != "nocmd" || outcomes[0].Stage != "connect" {
		t.Fatalf("want one connect outcome for %q, got %+v", "nocmd", outcomes)
	}
	if outcomes[0].Err == nil {
		t.Error("outcome error is nil, want the failed transport build")
	}
	if got := mgr.Servers(); len(got) != 1 || got[0].Status != "failed" {
		t.Errorf("failed server must still appear in Servers() as failed, got %+v", got)
	}
}

func TestNewManager_ConnectError(t *testing.T) {
	sentinel := errors.New("intg: connect refused")
	mgr, outcomes := NewManager(context.Background(),
		[]mcpconfig.ServerConfig{{Name: "unreachable", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){staticDial(intg_failConnectTransport{err: sentinel})})
	if mgr == nil {
		t.Fatal("expected a non-nil manager even when a server fails to connect")
	}
	defer mgr.Close()
	if len(outcomes) != 1 || outcomes[0].Name != "unreachable" || outcomes[0].Stage != "connect" {
		t.Fatalf("want one connect outcome for %q, got %+v", "unreachable", outcomes)
	}
	if !errors.Is(outcomes[0].Err, sentinel) {
		t.Errorf("outcome error %v does not wrap the sentinel", outcomes[0].Err)
	}
	if got := mgr.Servers(); len(got) != 1 || got[0].Status != "failed" {
		t.Errorf("failed server must still appear in Servers() as failed, got %+v", got)
	}
}

func TestNewManager_ListToolsError(t *testing.T) {
	ctx := context.Background()

	// A real in-memory server whose receiving middleware rejects tools/list:
	// the initialize handshake (Connect) succeeds, but the subsequent
	// tools/list round-trip fails, exercising NewManager's ListTools-error arm.
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "s", Version: "v1"}, nil)
	server.AddReceivingMiddleware(func(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
		return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
			if method == "tools/list" {
				return nil, errors.New("intg: tools/list disabled")
			}
			return next(ctx, method, req)
		}
	})

	st, ct := mcpsdk.NewInMemoryTransports()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "s", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ct)})
	if mgr == nil {
		t.Fatal("expected a non-nil manager even when a server's tools/list fails")
	}
	defer mgr.Close()
	if len(outcomes) != 1 || outcomes[0].Name != "s" || outcomes[0].Stage != "connect" {
		t.Fatalf("want one connect outcome for %q, got %+v", "s", outcomes)
	}
	if outcomes[0].Err == nil {
		t.Error("expected a non-nil outcome error for the list-tools failure")
	}
	if got := mgr.Servers(); len(got) != 1 || got[0].Status != "failed" {
		t.Errorf("failed server must still appear in Servers() as failed, got %+v", got)
	}
}

// TestNewManager_SiblingSurvivesFailure is the core two-stage assembly
// contract test: server "a" fails at the connect stage (its tools/list call is
// rejected, same failure arm as TestNewManager_ListToolsError) while
// sibling server "b" is healthy. NewManager must still connect and discover
// "b"'s tools, and RegisterTools/ExecuteCall must still be able to invoke them
// — "a"'s failure must not poison the batch.
func TestNewManager_SiblingSurvivesFailure(t *testing.T) {
	ctx := context.Background()

	// Server "a": initialize succeeds but tools/list is rejected by middleware.
	_, ctA := connectManagerInMemoryServer(t, newManagerListFailServer("a", errors.New("intg: tools/list disabled")))

	// Server "b": a normal healthy server with one "echo" tool.
	healthyServer := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "b", Version: "v1"}, nil)
	healthyServer.AddTool(&mcpsdk.Tool{
		Name:        "echo",
		Description: "Echoes the input message",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"message": map[string]any{"type": "string"},
			},
			"required": []string{"message"},
		},
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		var args map[string]any
		if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
			return nil, err
		}
		msg := args["message"].(string)
		return &mcpsdk.CallToolResult{
			Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "echo: " + msg}},
		}, nil
	})
	_, ctB := connectManagerInMemoryServer(t, healthyServer)

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "a", Type: "stdio"},
		{Name: "b", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ctA), staticDial(ctB)})
	if mgr == nil {
		t.Fatal("expected a non-nil manager when only one of two servers fails")
	}
	defer mgr.Close()

	if len(outcomes) != 1 || outcomes[0].Name != "a" || outcomes[0].Stage != "connect" {
		t.Fatalf("want exactly one connect outcome for %q, got %+v", "a", outcomes)
	}

	servers := mgr.Servers()
	byName := make(map[string]mcpconfig.ServerInfo, len(servers))
	for _, s := range servers {
		byName[s.Name] = s
	}
	if got := byName["a"]; got.Status != "failed" {
		t.Errorf("server a status = %q, want failed (%+v)", got.Status, got)
	}
	if got := byName["b"]; got.Status != "connected" {
		t.Errorf("server b status = %q, want connected (%+v)", got.Status, got)
	}

	// b's tool must be discoverable...
	const wantTool = "b__echo"
	found := false
	for _, td := range mgr.ToolDefinitions() {
		if td.Name == wantTool {
			found = true
		}
	}
	if !found {
		t.Fatalf("healthy sibling's tool %q missing from ToolDefinitions: %+v", wantTool, mgr.ToolDefinitions())
	}

	// ...and registrable/callable, proving that "a"'s failure didn't poison "b".
	reg := tool.NewRegistry()
	if err := mgr.RegisterTools(reg); err != nil {
		t.Fatalf("RegisterTools: %v", err)
	}
	res := reg.ExecuteCall(ctx, &agenttest.FakeEnv{WorkDir: t.TempDir()}, llm.ToolCallData{
		ID:        "call_b_echo",
		Name:      wantTool,
		Arguments: json.RawMessage(`{"message":"hi"}`),
	})
	if res.IsError {
		t.Fatalf("%s call errored: %s", wantTool, res.Output)
	}
	if res.Output != "echo: hi" {
		t.Errorf("%s output = %q, want %q", wantTool, res.Output, "echo: hi")
	}
}

// These tests cover NewManager's parallel per-server connects: every server's
// transport-build/Connect/ListTools runs in its own goroutine, so two
// properties are load-bearing and easy to get subtly wrong:
//
//   - Determinism: the final conns/outcomes must land in CONFIG order, not
//     completion order, however the goroutines happen to interleave.
//   - Concurrency: servers must actually connect at the same time, not just
//     "in some order" — a per-server 10s timeout only bounds a slow server
//     if slow servers aren't also serialized behind each other.

// parallel_sleepTransport wraps an mcpsdk.Transport, sleeping for a fixed
// duration before delegating Connect to inner. It lets a test control, from
// the outside, how long a given server's connect takes — independent of
// config order — without touching NewManager itself.
type parallel_sleepTransport struct {
	inner mcpsdk.Transport
	sleep time.Duration
}

func (s parallel_sleepTransport) Connect(ctx context.Context) (mcpsdk.Connection, error) {
	select {
	case <-time.After(s.sleep):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return s.inner.Connect(ctx)
}

// newParallelTestServer builds an in-memory MCP server named name, exposing
// one no-op tool, and returns the client-side transport ready for NewManager.
func newParallelTestServer(t *testing.T, name, toolName string) mcpsdk.Transport {
	t.Helper()
	_, ct := newManagerInMemoryToolsServer(t, name, toolName)
	return ct
}

// TestParallelMCP_ConfigOrder_Deterministic is the config-order-determinism
// contract test. Three servers are configured in order s1, s2, s3, but s1 and
// s2 are wrapped to sleep in REVERSE of that order (s1 longest, s2 shorter)
// while s3 is left unwrapped (fastest) — so connects actually complete in the
// order s3, s2, s1, the exact reverse of config order. A correct
// index-preserving implementation must still report s1, s2, s3 everywhere; an
// implementation that assembled conns/outcomes in completion order (e.g. via
// a naive fan-in channel) would instead report s3, s2, s1, and this test
// would catch that.
func TestParallelMCP_ConfigOrder_Deterministic(t *testing.T) {
	ctx := context.Background()

	ct1 := parallel_sleepTransport{inner: newParallelTestServer(t, "s1", "t1"), sleep: 80 * time.Millisecond}
	ct2 := parallel_sleepTransport{inner: newParallelTestServer(t, "s2", "t2"), sleep: 40 * time.Millisecond}
	ct3 := newParallelTestServer(t, "s3", "t3") // unwrapped: completes fastest

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "s1", Type: "stdio"},
		{Name: "s2", Type: "stdio"},
		{Name: "s3", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ct1), staticDial(ct2), staticDial(ct3)})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	servers := mgr.Servers()
	if len(servers) != 3 {
		t.Fatalf("expected 3 servers, got %d: %+v", len(servers), servers)
	}
	wantNames := []string{"s1", "s2", "s3"}
	for i, want := range wantNames {
		if servers[i].Name != want {
			t.Errorf("Servers()[%d].Name = %q, want %q (full: %+v)", i, servers[i].Name, want, servers)
		}
	}

	defs := mgr.ToolDefinitions()
	wantTools := []string{"s1__t1", "s2__t2", "s3__t3"}
	if len(defs) != len(wantTools) {
		names := make([]string, len(defs))
		for i, d := range defs {
			names[i] = d.Name
		}
		t.Fatalf("ToolDefinitions() = %v, want %v", names, wantTools)
	}
	for i, want := range wantTools {
		if defs[i].Name != want {
			t.Errorf("ToolDefinitions()[%d].Name = %q, want %q", i, defs[i].Name, want)
		}
	}
}

// TestParallelMCP_ParallelBound is the concurrency contract test: two
// servers each delay Connect by sleepEach, so a serial NewManager (one
// server's whole connect at a time) takes roughly 2*sleepEach, while a
// parallel one takes roughly sleepEach. bound sits well above the parallel
// expectation and well below the serial one, so ordinary scheduling jitter
// on a loaded CI box doesn't make this flaky in either direction.
func TestParallelMCP_ParallelBound(t *testing.T) {
	ctx := context.Background()
	const sleepEach = 200 * time.Millisecond
	const bound = 350 * time.Millisecond // > sleepEach, well below 2*sleepEach (400ms)

	ct1 := parallel_sleepTransport{inner: newParallelTestServer(t, "p1", "t1"), sleep: sleepEach}
	ct2 := parallel_sleepTransport{inner: newParallelTestServer(t, "p2", "t2"), sleep: sleepEach}

	start := time.Now()
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "p1", Type: "stdio"},
		{Name: "p2", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ct1), staticDial(ct2)})
	elapsed := time.Since(start)
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	if elapsed >= bound {
		t.Errorf("NewManager took %v, want < %v (serial would take ~%v): connects do not appear to run in parallel", elapsed, bound, 2*sleepEach)
	}
}

// TestIsDroppedConn pins the transport-drop classification that gates a lazy
// reconnect. The SDK's own taxonomy surfaces a dropped session as
// mcpsdk.ErrConnectionClosed, but a tool call that races the transport
// teardown can surface the underlying transport error FIRST — before the SDK
// marks the session closed and wraps it. Those raw errors (io.ErrClosedPipe
// from an in-memory or stdio pipe, os.ErrClosed from a real subprocess pipe,
// net.ErrClosed from an sse/http socket) mean exactly the same thing as
// ErrConnectionClosed: the transport is gone, so redial. A ctx cancellation
// or a plain JSON-RPC application error must NOT be classified as a drop.
func TestIsDroppedConn(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"sdk ErrConnectionClosed", mcpsdk.ErrConnectionClosed, true},
		{"wrapped ErrConnectionClosed", fmt.Errorf("call: %w", mcpsdk.ErrConnectionClosed), true},
		{"io.ErrClosedPipe", io.ErrClosedPipe, true},
		{"wrapped io.ErrClosedPipe", fmt.Errorf("write: %w", io.ErrClosedPipe), true},
		{"os.ErrClosed", os.ErrClosed, true},
		{"wrapped os.ErrClosed", fmt.Errorf("file: %w", os.ErrClosed), true},
		{"net.ErrClosed", net.ErrClosed, true},
		{"wrapped net.ErrClosed", fmt.Errorf("conn: %w", net.ErrClosed), true},
		{"io.EOF", io.EOF, true},
		{"wrapped io.EOF (jsonrpc read after peer hangup)", fmt.Errorf(`calling "tools/call": %w`, io.EOF), true},
		{"io.ErrUnexpectedEOF", io.ErrUnexpectedEOF, true},
		{"wrapped io.ErrUnexpectedEOF", fmt.Errorf("decode: %w", io.ErrUnexpectedEOF), true},
		{"plain JSON-RPC error", errors.New("boom: rpc-level failure"), false},
		{"ctx canceled", context.Canceled, false},
		{"ctx deadline exceeded", context.DeadlineExceeded, false},
		{"ctx canceled joined with io.EOF stays not-a-drop", errors.Join(context.Canceled, io.EOF), false},
		{"ctx deadline joined with closed pipe stays not-a-drop", errors.Join(context.DeadlineExceeded, io.ErrClosedPipe), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDroppedConn(tc.err); got != tc.want {
				t.Errorf("isDroppedConn(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestRetryFailed_FirstConnectFailureRecovers pins the recovery contract #6126
// asks for: a server whose FIRST connect fails registers no tools, so the lazy
// reconnect inside a registered tool's closure can never run for it. Retrying
// the dial through RetryFailed must connect the server, register its tools into
// the caller's registry, and report the recovery — all without a new manager.
func TestRetryFailed_FirstConnectFailureRecovers(t *testing.T) {
	ctx := context.Background()

	// The transport the second dial hands back. Built before NewManager so the
	// dial factory itself never calls into the test's *testing.T from the
	// manager's own goroutine.
	_, ct := newReconnectTestServer(t, "s", "probe", "recovered-reply")
	startupErr := errors.New("first connect: server not ready")

	var dialCalls atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		dialCalls.Add(1)
		if dialCalls.Load() == 1 {
			return nil, startupErr
		}
		return ct, nil
	}

	// A fixed clock: the failed retry below must suppress an immediate second
	// attempt deterministically, not by racing the real 30s window.
	now := time.Unix(1000, 0)
	mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial},
		func() time.Time { return now })
	if len(outcomes) != 1 || outcomes[0].Stage != "connect" {
		t.Fatalf("NewManager outcomes = %+v, want one connect-stage failure", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	if outs := mgr.RegisterTools(reg); len(outs) != 0 {
		t.Fatalf("RegisterTools = %+v, want nothing registered for a failed conn", outs)
	}
	if reg.Get("s__probe") != nil {
		t.Fatal("a server that failed its first connect registered a tool")
	}

	recovered, outs := mgr.RetryFailed(ctx, reg)
	if len(outs) != 0 {
		t.Fatalf("RetryFailed outcomes = %+v, want none", outs)
	}
	if len(recovered) != 1 || recovered[0].Name != "s" {
		t.Fatalf("RetryFailed recovered = %+v, want the one server", recovered)
	}
	if len(recovered[0].Tools) != 1 || recovered[0].Tools[0] != "s__probe" {
		t.Fatalf("RetryFailed recovery tools = %v, want [s__probe]", recovered[0].Tools)
	}
	if reg.Get("s__probe") == nil {
		t.Fatal("the recovered server's tool is missing from the registry")
	}
	if out, isErr := execProbe(ctx, reg, t); isErr || out != "recovered-reply" {
		t.Fatalf("recovered tool = (%q, isErr=%v), want (%q, false)", out, isErr, "recovered-reply")
	}

	// The conn is connected now: a second retry has nothing to do and must not
	// dial again.
	callsAfterRecovery := dialCalls.Load()
	if recovered, outs := mgr.RetryFailed(ctx, reg); len(recovered) != 0 || len(outs) != 0 {
		t.Fatalf("second RetryFailed = (%+v, %+v), want no work", recovered, outs)
	}
	if got := dialCalls.Load(); got != callsAfterRecovery {
		t.Fatalf("second RetryFailed dialed: %d calls, want %d", got, callsAfterRecovery)
	}
}

// TestRetryFailed_FailedRetryBacksOff pins that a retry which fails keeps the
// server retryable and starts the same backoff window a failed lazy reconnect
// starts, so a caller retrying once per round does not pay a dial timeout every
// round against a server that is still down — and recovers once it answers.
func TestRetryFailed_FailedRetryBacksOff(t *testing.T) {
	ctx := context.Background()

	_, ct := newReconnectTestServer(t, "s", "probe", "late-reply")

	var dialCalls atomic.Int32
	var serverUp bool
	dial := func(context.Context) (mcpsdk.Transport, error) {
		dialCalls.Add(1)
		if !serverUp {
			return nil, errors.New("connect: still down")
		}
		return ct, nil
	}

	now := time.Unix(1000, 0)
	mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial},
		func() time.Time { return now })
	if len(outcomes) != 1 {
		t.Fatalf("NewManager outcomes = %+v, want one connect-stage failure", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	if outs := mgr.RegisterTools(reg); len(outs) != 0 {
		t.Fatalf("RegisterTools = %+v, want nothing registered for a failed conn", outs)
	}

	// First retry: the server is still down, so the attempt fails and is
	// reported as a connect-stage outcome.
	recovered, outs := mgr.RetryFailed(ctx, reg)
	if len(recovered) != 0 || len(outs) != 1 || outs[0].Stage != "connect" {
		t.Fatalf("RetryFailed while down = (%+v, %+v), want one connect-stage outcome", recovered, outs)
	}
	callsAfterFirstRetry := dialCalls.Load()

	// Inside the backoff window: no dial, no outcome, still nothing registered.
	if recovered, outs := mgr.RetryFailed(ctx, reg); len(recovered) != 0 || len(outs) != 0 {
		t.Fatalf("RetryFailed inside backoff = (%+v, %+v), want no attempt", recovered, outs)
	}
	if got := dialCalls.Load(); got != callsAfterFirstRetry {
		t.Fatalf("RetryFailed inside backoff dialed: %d calls, want %d", got, callsAfterFirstRetry)
	}
	if reg.Get("s__probe") != nil {
		t.Fatal("a server that is still down registered a tool")
	}

	// The cause clears and the backoff elapses: the next retry connects the
	// server and registers its tool.
	serverUp = true
	now = now.Add(reconnectBackoff + time.Second)
	recovered, outs = mgr.RetryFailed(ctx, reg)
	if len(outs) != 0 {
		t.Fatalf("RetryFailed after recovery outcomes = %+v, want none", outs)
	}
	if len(recovered) != 1 || recovered[0].Name != "s" {
		t.Fatalf("RetryFailed after recovery = %+v, want the one server", recovered)
	}
	if reg.Get("s__probe") == nil {
		t.Fatal("the recovered server's tool is missing from the registry")
	}
	if out, isErr := execProbe(ctx, reg, t); isErr || out != "late-reply" {
		t.Fatalf("recovered tool = (%q, isErr=%v), want (%q, false)", out, isErr, "late-reply")
	}
}

// TestRetryFailed_RecoveredConnSurvivesLaterDrop pins that a recovered conn is
// as complete as one that connected at init: after its connection drops, the
// lazy reconnect in the registered tool's closure must redial it. A conn built
// from a failed first connect has no client, so recovery must install the
// manager's shared one along with the session.
func TestRetryFailed_RecoveredConnSurvivesLaterDrop(t *testing.T) {
	ctx := context.Background()

	ss1, ct1 := newReconnectTestServer(t, "s", "probe", "first-reply")
	ss2, ct2 := newReconnectTestServer(t, "s", "probe", "second-reply")
	transports := []mcpsdk.Transport{ct1, ct2}
	var dialCalls atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		n := dialCalls.Add(1)
		if n == 1 {
			return nil, errors.New("first connect: server not ready")
		}
		if int(n)-2 >= len(transports) {
			return nil, errors.New("redial refused")
		}
		return transports[n-2], nil
	}

	now := time.Unix(1000, 0)
	mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial},
		func() time.Time { return now })
	if len(outcomes) != 1 {
		t.Fatalf("NewManager outcomes = %+v, want one connect-stage failure", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	if outs := mgr.RegisterTools(reg); len(outs) != 0 {
		t.Fatalf("RegisterTools = %+v, want nothing registered for a failed conn", outs)
	}
	recovered, outs := mgr.RetryFailed(ctx, reg)
	if len(recovered) != 1 || len(outs) != 0 {
		t.Fatalf("RetryFailed = (%+v, %+v), want one recovery", recovered, outs)
	}
	if out, isErr := execProbe(ctx, reg, t); isErr || out != "first-reply" {
		t.Fatalf("recovered tool = (%q, isErr=%v), want (%q, false)", out, isErr, "first-reply")
	}

	// Drop the recovered connection. The next call must redial through the same
	// lazy path an init-connected server uses, and reach the NEW session.
	if err := ss1.Close(); err != nil {
		t.Fatalf("server-side close: %v", err)
	}
	now = now.Add(reconnectBackoff + time.Second)
	out, isErr := execProbe(ctx, reg, t)
	if isErr || out != "second-reply" {
		t.Fatalf("post-drop call = (%q, isErr=%v), want (%q, false) via a lazy reconnect", out, isErr, "second-reply")
	}
	if got := dialCalls.Load(); got != 3 {
		t.Fatalf("dial factory called %d times, want 3 (first connect, retry, lazy reconnect)", got)
	}
	_ = ss2 // the second server's session exists only to serve the redial
}

// TestRetryFailed_DialsConcurrently pins the batch's cost invariant: its total
// dial time is ONE reconnectDialTimeout, not one per server. The caller runs it
// on the turn path, so a serial batch of stalled servers would delay every
// round — and, once the batch outlasts reconnectBackoff, would find the earlier
// servers' windows already elapsed and pay the whole batch again each round.
//
// The proof is overlap rather than elapsed wall time: every dial announces
// itself before blocking, and the test releases the batch only after all of them
// have arrived. A serial loop deadlocks here until the test's own timeout, so
// there is no duration assertion to flake in CI.
func TestRetryFailed_DialsConcurrently(t *testing.T) {
	const servers = 4
	var arrived atomic.Int32
	var calls [4]atomic.Int32
	arrivedAll := make(chan struct{})
	release := make(chan struct{})
	dials := make([]func(context.Context) (mcpsdk.Transport, error), servers)
	for i := range servers {
		dials[i] = func(ctx context.Context) (mcpsdk.Transport, error) {
			// The initial connect fails fast; only the retry dial blocks, so the
			// batch under test is the only thing waiting on release.
			if calls[i].Add(1) == 1 {
				return nil, errors.New("first connect: server not ready")
			}
			if arrived.Add(1) == servers {
				close(arrivedAll)
			}
			select {
			case <-release:
				return nil, errors.New("released without a server")
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	configs := make([]mcpconfig.ServerConfig, servers)
	for i := range configs {
		configs[i] = mcpconfig.ServerConfig{Name: fmt.Sprintf("s%d", i), Type: "stdio"}
	}
	mgr, outcomes := NewManager(context.Background(), configs, dials)
	if len(outcomes) != servers {
		t.Fatalf("NewManager outcomes = %+v, want every server failing its first connect", outcomes)
	}
	defer mgr.Close()
	now := time.Unix(1000, 0)
	for i := range mgr.conns {
		mgr.conns[i].now = func() time.Time { return now }
	}
	if outs := mgr.RegisterTools(tool.NewRegistry()); len(outs) != 0 {
		t.Fatalf("RegisterTools = %+v, want nothing registered", outs)
	}

	retried := make(chan struct{})
	go func() {
		defer close(retried)
		mgr.RetryFailed(context.Background(), tool.NewRegistry())
	}()

	// Every dial must be in flight at once. A serial batch never closes
	// arrivedAll, because its first dial blocks until the test releases it.
	select {
	case <-arrivedAll:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatalf("only %d of %d dials started together; the batch is serial", arrived.Load(), servers)
	}
	close(release)
	select {
	case <-retried:
	case <-time.After(30 * time.Second):
		t.Fatal("RetryFailed did not return after the dials were released")
	}
}

// TestRetryFailed_CancellationBoundsTheBatch pins the two cancellation
// contracts the concurrent batch must keep: ctx ending releases a stalled dial
// without waiting out reconnectDialTimeout, and a cancelled attempt opens no
// backoff window, because a cancellation says nothing about the server's
// health.
func TestRetryFailed_CancellationBoundsTheBatch(t *testing.T) {
	var stalledCalls atomic.Int32
	dial := func(ctx context.Context) (mcpsdk.Transport, error) {
		if stalledCalls.Add(1) == 1 {
			return nil, errors.New("first connect: server not ready")
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	mgr, outcomes := NewManager(context.Background(), []mcpconfig.ServerConfig{{Name: "stalled", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial})
	if len(outcomes) != 1 {
		t.Fatalf("NewManager outcomes = %+v, want one connect-stage failure", outcomes)
	}
	defer mgr.Close()
	now := time.Unix(1000, 0)
	mgr.conns[0].now = func() time.Time { return now }
	reg := tool.NewRegistry()
	if outs := mgr.RegisterTools(reg); len(outs) != 0 {
		t.Fatalf("RegisterTools = %+v, want nothing registered", outs)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var recovered []ServerRecovery
	var outs []ServerOutcome
	retried := make(chan struct{})
	go func() {
		defer close(retried)
		recovered, outs = mgr.RetryFailed(ctx, reg)
	}()
	// Cancel only once the retry's dial is in flight, so the cancellation lands
	// on the attempt rather than before it.
	testwait.Until(t, "the retry's dial to start", func() bool { return stalledCalls.Load() >= 2 })
	cancel()
	testwait.Until(t, "RetryFailed to return after cancellation", func() bool {
		select {
		case <-retried:
			return true
		default:
			return false
		}
	})
	if len(recovered) != 0 || len(outs) != 1 || outs[0].Stage != "connect" {
		t.Fatalf("RetryFailed = (%+v, %+v), want one connect-stage outcome and no recovery", recovered, outs)
	}
	mgr.conns[0].mu.Lock()
	windowOpen := mgr.conns[0].clock().Before(mgr.conns[0].backoffUntil)
	mgr.conns[0].mu.Unlock()
	if windowOpen {
		t.Fatal("a cancelled retry opened a backoff window, which would delay the next turn's attempt")
	}
}

// newReconnectTestServer builds an in-memory MCP server named name, exposing
// one tool (toolName) that always replies with reply, and returns both the
// server's own *mcpsdk.ServerSession (so a test can force-close the server
// side of the connection) and the client-side transport ready for dial.
func newReconnectTestServer(t *testing.T, name, toolName, reply string) (*mcpsdk.ServerSession, mcpsdk.Transport) {
	t.Helper()
	return newManagerInMemoryServer(t, name, map[string]string{toolName: reply})
}

// spyCloseConnection wraps an mcpsdk.Connection, counting Close calls via
// closes so a test can observe whether (and how many times) the underlying
// transport-level connection was torn down.
type spyCloseConnection struct {
	mcpsdk.Connection
	closes *int32
}

func (s spyCloseConnection) Close() error {
	atomic.AddInt32(s.closes, 1)
	return s.Connection.Close()
}

// spyCloseTransport wraps an mcpsdk.Transport so every Connection it
// produces counts its Close calls into closes.
type spyCloseTransport struct {
	inner  mcpsdk.Transport
	closes *int32
}

func (t spyCloseTransport) Connect(ctx context.Context) (mcpsdk.Connection, error) {
	conn, err := t.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return spyCloseConnection{Connection: conn, closes: t.closes}, nil
}

// execTool executes the named tool via reg.ExecuteCall with empty arguments,
// returning (Output, IsError). It's a small helper shared by every case below
// to keep the setup/assert boilerplate down.
func execTool(ctx context.Context, reg *tool.Registry, t *testing.T, name string) (string, bool) {
	t.Helper()
	env := &agenttest.FakeEnv{WorkDir: t.TempDir()}
	res := reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID: "c", Name: name, Arguments: json.RawMessage(`{}`),
	})
	return res.Output, res.IsError
}

// execProbe is execTool fixed to the "s__probe" tool name used by every case
// whose server exposes a single "probe" tool.
func execProbe(ctx context.Context, reg *tool.Registry, t *testing.T) (string, bool) {
	t.Helper()
	return execTool(ctx, reg, t, "s__probe")
}

// TestReconnect_ClosureReachesNewSession_ZeroInitBackoff is the primary
// reconnect-matrix case: dial #1 works, gets dropped from the server side,
// and the VERY NEXT call (backoff starts at zero) redials and succeeds
// against dial #2 — proven by dial #2's distinct reply reaching the caller,
// as a retry-once success rather than an error.
func TestReconnect_ClosureReachesNewSession_ZeroInitBackoff(t *testing.T) {
	ctx := context.Background()

	ss1, ct1 := newReconnectTestServer(t, "s", "probe", "dial1-reply")
	_, ct2 := newReconnectTestServer(t, "s", "probe", "dial2-reply")

	var dialCalls atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		n := dialCalls.Add(1)
		if n == 1 {
			return ct1, nil
		}
		return ct2, nil
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	if outs := mgr.RegisterTools(reg); len(outs) != 0 {
		t.Fatalf("RegisterTools: %+v", outs)
	}

	// First call succeeds against dial #1.
	out, isErr := execProbe(ctx, reg, t)
	if isErr || out != "dial1-reply" {
		t.Fatalf("first call: IsError=%v Output=%q, want dial1-reply", isErr, out)
	}

	// Force the connection closed from the SERVER side.
	if err := ss1.Close(); err != nil {
		t.Fatalf("server-side close: %v", err)
	}

	// The very next call must trigger a lazy reconnect (backoff zero) and
	// succeed against dial #2 via the retry-once — not surface an error.
	out, isErr = execProbe(ctx, reg, t)
	if isErr {
		t.Fatalf("expected retry-once success after reconnect, got error output: %s", out)
	}
	if out != "dial2-reply" {
		t.Errorf("Output = %q, want dial #2's distinct reply %q", out, "dial2-reply")
	}
	if got := dialCalls.Load(); got != 2 {
		t.Errorf("dial factory called %d times, want exactly 2 (initial connect + one reconnect)", got)
	}
	if got := mgr.conns[0].status; got != "connected" {
		t.Errorf("conn.status = %q, want connected after a successful reconnect", got)
	}
}

// TestReconnect_Discrimination_PlainJSONRPCError_NoRedial proves the
// discrimination half of the matrix (J1/Decision 4): a tool handler that
// fails at the RPC-application level (a Go error returned from the handler,
// not a dropped transport) must never be mistaken for a dropped connection.
func TestReconnect_Discrimination_PlainJSONRPCError_NoRedial(t *testing.T) {
	ctx := context.Background()

	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "s", Version: "v1"}, nil)
	server.AddTool(&mcpsdk.Tool{
		Name:        "boom",
		Description: "always fails at the RPC-application level",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		return nil, errors.New("boom: rpc-level failure")
	})
	_, ct := connectManagerInMemoryServer(t, server)

	var dialCalls atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		dialCalls.Add(1)
		return ct, nil
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	if outs := mgr.RegisterTools(reg); len(outs) != 0 {
		t.Fatalf("RegisterTools: %+v", outs)
	}

	_, isErr := execTool(ctx, reg, t, "s__boom")
	if !isErr {
		t.Fatal("expected an error result for a plain RPC-application error, got success")
	}
	if got := dialCalls.Load(); got != 1 {
		t.Errorf("dial factory called %d times, want exactly 1 (no redial for a plain RPC error)", got)
	}
	if got := mgr.conns[0].status; got != "connected" {
		t.Errorf("conn.status = %q, want connected (a plain RPC error must not degrade the conn)", got)
	}
}

// TestReconnect_Discrimination_CtxCancelled_NoRedial proves the other half
// of the discrimination matrix: a call whose ctx is cancelled must never be
// mistaken for a dropped connection either, even though the server-side
// handler observes the SAME cancellation (via the SDK's own
// cancelled-notification forwarding) and returns ctx.Err().
func TestReconnect_Discrimination_CtxCancelled_NoRedial(t *testing.T) {
	ctx := context.Background()

	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "s", Version: "v1"}, nil)
	server.AddTool(&mcpsdk.Tool{
		Name:        "slow",
		Description: "blocks until the caller gives up",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	_, ct := connectManagerInMemoryServer(t, server)

	var dialCalls atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		dialCalls.Add(1)
		return ct, nil
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	if outs := mgr.RegisterTools(reg); len(outs) != 0 {
		t.Fatalf("RegisterTools: %+v", outs)
	}

	callCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, isErr := execTool(callCtx, reg, t, "s__slow")
	if !isErr {
		t.Fatal("expected an error result for a ctx-cancelled call, got success")
	}
	if got := dialCalls.Load(); got != 1 {
		t.Errorf("dial factory called %d times, want exactly 1 (no redial on ctx cancellation)", got)
	}
	if got := mgr.conns[0].status; got != "connected" {
		t.Errorf("conn.status = %q, want connected (ctx cancellation must not degrade the conn)", got)
	}
}

// TestReconnect_BackoffWindow_SkipsRedialUntilElapsed locks in the behavior
// of the backoffUntil "else" branch: after a successful reconnect sets
// backoffUntil to now+30s, a SECOND drop within that window must not trigger
// a second redial — the call simply fails fast with the connection-closed
// error, rather than each paying a fresh dial attempt.
func TestReconnect_BackoffWindow_SkipsRedialUntilElapsed(t *testing.T) {
	ctx := context.Background()

	ss1, ct1 := newReconnectTestServer(t, "s", "probe", "dial1-reply")
	ss2, ct2 := newReconnectTestServer(t, "s", "probe", "dial2-reply")

	var dialCalls atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		n := dialCalls.Add(1)
		if n == 1 {
			return ct1, nil
		}
		if n == 2 {
			return ct2, nil
		}
		t.Errorf("dial factory called a 3rd time; the backoff window should have suppressed this redial")
		return ct2, nil
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	if outs := mgr.RegisterTools(reg); len(outs) != 0 {
		t.Fatalf("RegisterTools: %+v", outs)
	}

	// Prime dial #1, drop it, and let the first reconnect (zero backoff)
	// swap in dial #2.
	if _, isErr := execProbe(ctx, reg, t); isErr {
		t.Fatal("priming call against dial #1 unexpectedly failed")
	}
	if err := ss1.Close(); err != nil {
		t.Fatalf("server-side close (dial #1): %v", err)
	}
	out, isErr := execProbe(ctx, reg, t)
	if isErr || out != "dial2-reply" {
		t.Fatalf("first reconnect: IsError=%v Output=%q, want success with dial2-reply", isErr, out)
	}
	if got := dialCalls.Load(); got != 2 {
		t.Fatalf("dial factory called %d times after the first reconnect, want 2", got)
	}

	// Drop dial #2 immediately (well within the 30s backoff window the
	// first reconnect just set) and confirm the NEXT call fails fast
	// without attempting a third dial.
	if err := ss2.Close(); err != nil {
		t.Fatalf("server-side close (dial #2): %v", err)
	}
	_, isErr = execProbe(ctx, reg, t)
	if !isErr {
		t.Fatal("expected the call to fail while backoff is active (no server to serve it), got success")
	}
	if got := dialCalls.Load(); got != 2 {
		t.Errorf("dial factory called %d times, want still 2 (backoff window should suppress the 3rd redial)", got)
	}
	if got := mgr.conns[0].status; got != "degraded" {
		t.Errorf("conn.status = %q, want degraded (dropped again, but backoff suppressed recovery)", got)
	}
}

// TestReconnect_FailedConn_NeverGetsExecClosure pins the structural
// invariant: a conn that never leaves "failed" at startup has session == nil
// and contributes no tools, so RegisterTools never builds an exec closure
// for it — meaning reconnect is never invoked for a conn that was never
// healthy in the first place.
func TestReconnect_FailedConn_NeverGetsExecClosure(t *testing.T) {
	ctx := context.Background()
	sentinel := errors.New("reconnect: dial refused")

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "down", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){
			func(context.Context) (mcpsdk.Transport, error) { return nil, sentinel },
		})
	if len(outcomes) != 1 || outcomes[0].Name != "down" || outcomes[0].Stage != "connect" {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	if mgr.conns[0].session != nil {
		t.Error("a startup-failed conn must have a nil session")
	}
	if mgr.conns[0].status != "failed" {
		t.Errorf("conn.status = %q, want failed", mgr.conns[0].status)
	}

	reg := tool.NewRegistry()
	regOutcomes := mgr.RegisterTools(reg)
	if len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools should have nothing to do for an all-failed manager, got %+v", regOutcomes)
	}
	if names := reg.Names(); len(names) != 0 {
		t.Errorf("expected zero registered tools for an all-failed manager, got %v", names)
	}
}

// TestReconnect_CloseVsSwapRace checks that Close() aborts and joins a
// reconnect dial while it is in flight: the dial is canceled before it can
// connect its transport, so no session is leaked or published as the conn's
// live session. The interleaving is forced by signaling dialStarted inside
// conn.dial (after reconnect unlocked c.mu) and calling Close while the dial
// is still blocked.
func TestReconnect_CloseVsSwapRace(t *testing.T) {
	ctx := context.Background()

	_, ct1 := newReconnectTestServer(t, "s", "probe", "dial1-reply")
	_, ct2 := newReconnectTestServer(t, "s2", "probe", "dial2-reply")

	var dial2Closes int32
	spiedCt2 := spyCloseTransport{inner: ct2, closes: &dial2Closes}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){staticDial(ct1)})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}

	dialStarted := make(chan struct{})
	proceedDial := make(chan struct{})
	c := &mgr.conns[0]
	c.mu.Lock()
	c.dial = func(dialCtx context.Context) (mcpsdk.Transport, error) {
		close(dialStarted)
		select {
		case <-proceedDial:
			return spiedCt2, nil
		case <-dialCtx.Done():
			return nil, dialCtx.Err()
		}
	}
	c.mu.Unlock()

	var newSess *mcpsdk.ClientSession
	var ok bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		newSess, ok = c.reconnect(ctx)
	}()

	<-dialStarted // reconnect has unlocked c.mu and is blocked inside the dial
	mgr.Close()   // aborts the flight and waits for its dial goroutine
	close(proceedDial)
	<-done

	if ok || newSess != nil {
		t.Errorf("reconnect should report failure with a nil session when Close() wins the race, got ok=%v, newSess=%v", ok, newSess)
	}
	if !c.closed {
		t.Error("conn.closed should be true after Close()")
	}
	if got := atomic.LoadInt32(&dial2Closes); got != 0 {
		t.Errorf("post-Close dial's session Close() called %d times, want 0 (dial aborted before connecting)", got)
	}
}

// TestReconnect_ConcurrentSameConn_NoClobberedSession: reconnect's own doc
// comment promises "the new session and true" on success, which the exec
// closure trusts for its retry-once. Two calls that each observed
// ErrConnectionClosed at nearly the same moment could both pass the
// closed/backoffUntil gate — backoffUntil is only updated once a dial
// finishes, so a second concurrent caller sees the SAME gate state the first
// one did — and both dial and swap. The second commit then treats the
// first's freshly-committed session as displaced and closes it, silently
// invalidating a session the first caller was already told ok=true to retry
// against.
//
// This test drives conn.reconnect directly (not through a triggering
// CallTool — more reliable to force concurrently) from two goroutines at
// once, with the dial itself artificially slowed well beyond the nanosecond
// cost of the gate's lock/check/unlock, so both goroutines are guaranteed to
// reach the gate before either could possibly have finished a dial —
// reproducing the race deterministically rather than leaving it to
// scheduler luck. It asserts the property the reconnect contract requires,
// regardless of mechanism: every caller that gets ok=true back has a session
// that is STILL c's live session once both attempts have finished — i.e., no
// caller is ever handed a session that a concurrent sibling then clobbers.
func TestReconnect_ConcurrentSameConn_NoClobberedSession(t *testing.T) {
	ctx := context.Background()

	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "evener", Version: "v1"}, nil)
	_, ct0 := newReconnectTestServer(t, "s0", "probe", "dial0-reply")
	sess0, err := client.Connect(ctx, ct0, nil)
	if err != nil {
		t.Fatalf("initial connect: %v", err)
	}

	_, ctA := newReconnectTestServer(t, "sA", "probe", "dialA-reply")
	_, ctB := newReconnectTestServer(t, "sB", "probe", "dialB-reply")

	c := &conn{name: "s", client: client, session: sess0}
	var dialN atomic.Int32
	c.dial = func(context.Context) (mcpsdk.Transport, error) {
		n := dialN.Add(1)
		// Widen the race window far beyond the nanosecond cost of the gate's
		// lock/check/unlock, so both goroutines are guaranteed to have
		// passed the gate before either of them gets here.
		time.Sleep(10 * time.Millisecond)
		if n == 1 {
			return ctA, nil
		}
		return ctB, nil
	}

	const goroutines = 2
	start := make(chan struct{})
	sessions := make([]*mcpsdk.ClientSession, goroutines)
	oks := make([]bool, goroutines)
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := range goroutines {
		go func(i int) {
			defer wg.Done()
			<-start
			sessions[i], oks[i] = c.reconnect(ctx)
		}(i)
	}
	close(start)
	wg.Wait()

	c.mu.Lock()
	final := c.session
	c.mu.Unlock()
	defer func() {
		if final != nil {
			_ = final.Close()
		}
	}()

	successes := 0
	for i := range goroutines {
		if !oks[i] {
			continue
		}
		successes++
		if sessions[i] != final {
			t.Errorf("goroutine %d: reconnect() returned ok=true, but its session is no longer c's live session — a concurrent sibling clobbered it after telling this caller it could retry", i)
		}
	}
	if successes == 0 {
		t.Fatal("expected at least one of the concurrent reconnect attempts to succeed")
	}
}

// TestReconnect_DisplacedSessionClosedByReconnectItself pins that reconnect
// closes the session it displaces, once. The SDK closes a dropped connection's
// transport by itself, so a test that drops the connection cannot tell whose
// Close it saw. Here neither transport is ever dropped and reconnect is called
// directly, so only its own close of the old session can reach the spy.
func TestReconnect_DisplacedSessionClosedByReconnectItself(t *testing.T) {
	ctx := context.Background()

	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "evener", Version: "v1"}, nil)

	_, ctOld := newReconnectTestServer(t, "old", "probe", "old-reply")
	var oldCloses int32
	oldSess, err := client.Connect(ctx, spyCloseTransport{inner: ctOld, closes: &oldCloses}, nil)
	if err != nil {
		t.Fatalf("connect old session (healthy, never dropped): %v", err)
	}

	_, ctNew := newReconnectTestServer(t, "new", "probe", "new-reply")

	c := &conn{name: "s", client: client, session: oldSess, dial: staticDial(ctNew)}

	newSess, ok := c.reconnect(ctx)
	if !ok || newSess == nil {
		t.Fatalf("reconnect() = (%v, %v), want a non-nil session and ok=true — both the old and new transports are healthy, so there is no reason for this to fail", newSess, ok)
	}
	defer func() { _ = newSess.Close() }()

	if got := atomic.LoadInt32(&oldCloses); got != 1 {
		t.Errorf("displaced (old) session's underlying connection Close() called %d times, want exactly 1 — neither transport was ever dropped, so only reconnect's own old.Close() call can have done this", got)
	}
}

// TestReconnect_FailedReconnect_BackoffSuppressesImmediateRetry checks that
// backoffUntil is set not only after a SUCCESSFUL reconnect (see
// TestReconnect_BackoffWindow_SkipsRedialUntilElapsed) but also after a
// FAILED one, on the reasoning that a persistently-dead server shouldn't
// force every subsequent call to eat a fresh reconnectDialTimeout: after a
// reconnect attempt's dial itself fails, a SECOND call within the backoff
// window must not attempt a second redial — it must fail fast, surfacing its
// own error, exactly as the successful-reconnect backoff case already does.
func TestReconnect_FailedReconnect_BackoffSuppressesImmediateRetry(t *testing.T) {
	ctx := context.Background()

	ss1, ct1 := newReconnectTestServer(t, "s", "probe", "dial1-reply")
	dialErr := errors.New("reconnect: dial refused (server permanently down)")

	var dialCalls atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		n := dialCalls.Add(1)
		if n == 1 {
			return ct1, nil
		}
		// Every reconnect attempt after the initial connect fails, as if the
		// server died and never came back.
		return nil, dialErr
	}

	// A fixed, non-advancing fake clock: the failure branch sets
	// backoffUntil = fakeNow + reconnectBackoff, and since fakeNow never
	// moves, a subsequent clock() read is ALWAYS strictly before that
	// deadline — deterministic regardless of real elapsed wall-clock time
	// under parallel test load. Replaces the previous reliance on real
	// wall-clock time staying well inside the 30s backoff window between
	// calls, which occasionally eroded under heavy CI/test parallelism
	// (see docs/superpowers/agent-handoff-notes.md).
	fakeNow := time.Unix(0, 0)
	clock := func() time.Time { return fakeNow }

	mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial}, clock)
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	if outs := mgr.RegisterTools(reg); len(outs) != 0 {
		t.Fatalf("RegisterTools: %+v", outs)
	}

	if _, isErr := execProbe(ctx, reg, t); isErr {
		t.Fatal("priming call against dial #1 unexpectedly failed")
	}
	if err := ss1.Close(); err != nil {
		t.Fatalf("server-side close: %v", err)
	}

	// First post-drop call: triggers a reconnect attempt (dial #2), which
	// fails outright (dead server). The call must surface an error either way.
	if _, isErr := execProbe(ctx, reg, t); !isErr {
		t.Fatal("expected the call to fail: the server is down and reconnect's own dial fails too")
	}
	if got := dialCalls.Load(); got != 2 {
		t.Fatalf("dial factory called %d times after the first failed reconnect, want 2", got)
	}

	// Second post-drop call, still well within the failure-branch backoff
	// window: must NOT attempt another redial — it should fail fast without
	// paying a second dial timeout.
	if _, isErr := execProbe(ctx, reg, t); !isErr {
		t.Fatal("expected the call to still fail (dead server)")
	}
	if got := dialCalls.Load(); got != 2 {
		t.Errorf("dial factory called %d times, want still 2 — the failure-branch backoff should have suppressed this 3rd redial attempt", got)
	}
	if got := mgr.conns[0].status; got != "degraded" {
		t.Errorf("conn.status = %q, want degraded", got)
	}
}

// TestReconnect_ClearsReconnectingFlagOnFailure pins that a failed reconnect
// attempt (dial error) always leaves c.reconnecting cleared, so a future call
// is free to try again instead of wedging the conn forever.
func TestReconnect_ClearsReconnectingFlagOnFailure(t *testing.T) {
	c := &conn{status: "connected", client: nil}
	c.dial = func(context.Context) (mcpsdk.Transport, error) { return nil, errors.New("dial refused") }
	_, ok := c.reconnect(context.Background())
	if ok {
		t.Fatal("reconnect should fail when dial fails")
	}
	c.mu.Lock()
	stuck := c.reconnecting
	c.mu.Unlock()
	if stuck {
		t.Fatal("reconnecting flag left set after a failed reconnect — a future call would wedge")
	}
}

func TestReconnectNoticePrecedesFailedRetry(t *testing.T) {
	t.Parallel()
	for _, rpcError := range []bool{false, true} {
		t.Run(fmt.Sprintf("rpc-error-%v", rpcError), func(t *testing.T) {
			ctx := context.Background()
			ss1, ct1 := newReconnectTestServer(t, "s", "probe", "initial")
			t.Cleanup(func() { _ = ss1.Close() })
			var notices, retries atomic.Int32
			server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "s", Version: "v1"}, nil)
			server.AddTool(&mcpsdk.Tool{Name: "probe", InputSchema: map[string]any{"type": "object"}},
				func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
					if notices.Load() != 1 {
						t.Error("retry reached the server before the connection recovery notice")
					}
					retries.Add(1)
					if rpcError {
						return nil, errors.New("retry-failure-sentinel")
					}
					return &mcpsdk.CallToolResult{IsError: true, Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "retry-failure-sentinel"}}}, nil
				})
			ss2, ct2 := connectManagerInMemoryServer(t, server)
			t.Cleanup(func() { _ = ss2.Close() })
			var dials atomic.Int32
			mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
				[]func(context.Context) (mcpsdk.Transport, error){func(context.Context) (mcpsdk.Transport, error) {
					if dials.Add(1) == 1 {
						return ct1, nil
					}
					return ct2, nil
				}})
			if len(outcomes) != 0 {
				t.Fatal(outcomes)
			}
			t.Cleanup(mgr.Close)
			mgr.OnReconnect = func(name string) {
				if name != "s" {
					t.Errorf("recovered server = %q", name)
				}
				notices.Add(1)
			}
			reg := tool.NewRegistry()
			if outcomes := mgr.RegisterTools(reg); len(outcomes) != 0 {
				t.Fatal(outcomes)
			}
			if err := ss1.Close(); err != nil {
				t.Fatal(err)
			}
			out, isError := execProbe(ctx, reg, t)
			if !isError || !strings.Contains(out, "retry-failure-sentinel") {
				t.Fatalf("failed retry lost: IsError=%v Output=%q", isError, out)
			}
			if dials.Load() != 2 || notices.Load() != 1 || retries.Load() != 1 {
				t.Fatalf("dials=%d notices=%d retries=%d, want 2/1/1", dials.Load(), notices.Load(), retries.Load())
			}
		})
	}
}

// TestRedial_NewManager_CallsDialFactoryExactlyOnce constructs a manager via
// a factory slice and asserts the factory is called exactly once for the
// initial connect, and that the successful conn stores it.
func TestRedial_NewManager_CallsDialFactoryExactlyOnce(t *testing.T) {
	ctx := context.Background()
	ct := newParallelTestServer(t, "r1", "t1")

	var calls atomic.Int32
	spy := func(context.Context) (mcpsdk.Transport, error) {
		calls.Add(1)
		return ct, nil
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "r1", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){spy})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	if got := calls.Load(); got != 1 {
		t.Errorf("dial factory called %d times, want exactly 1", got)
	}
	if mgr.conns[0].dial == nil {
		t.Error("conn.dial should be stored after a successful connect")
	}
}

// TestRedial_FailedConn_StillStoresDial checks a conn whose initial connect
// fails must still retain its dial factory. Losing dial on failure would make
// the most-needed case (a server that's currently down) unable to ever
// recover.
func TestRedial_FailedConn_StillStoresDial(t *testing.T) {
	ctx := context.Background()
	sentinel := errors.New("redial: dial refused")

	var calls atomic.Int32
	spy := func(context.Context) (mcpsdk.Transport, error) {
		calls.Add(1)
		return nil, sentinel
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "r2", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){spy})
	if len(outcomes) != 1 || outcomes[0].Name != "r2" || outcomes[0].Stage != "connect" {
		t.Fatalf("want one connect outcome for %q, got %+v", "r2", outcomes)
	}
	defer mgr.Close()

	if got := calls.Load(); got != 1 {
		t.Errorf("dial factory called %d times, want exactly 1", got)
	}
	if mgr.conns[0].dial == nil {
		t.Error("conn.dial should be stored even when the initial connect fails")
	}
}

// TestMCPManager_ChannelBError_IsErrorTypedResult verifies that a Channel-B
// error (CallToolResult.IsError==true, e.g. a Linear 400) reaches
// tool.Registry.ExecuteCall as an error-typed ExecResult, not a green
// success carrying the error text.
func TestMCPManager_ChannelBError_IsErrorTypedResult(t *testing.T) {
	ctx := context.Background()
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "s", Version: "v1"}, nil)
	server.AddTool(&mcpsdk.Tool{
		Name:        "fail",
		Description: "Always reports a server-side error",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	}, func(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		return &mcpsdk.CallToolResult{
			IsError: true,
			Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "boom: upstream 400"}},
		}, nil
	})
	st, ct := mcpsdk.NewInMemoryTransports()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ct)})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()
	reg := tool.NewRegistry()
	if err := mgr.RegisterTools(reg); err != nil {
		t.Fatalf("RegisterTools: %v", err)
	}
	res := reg.ExecuteCall(ctx, &agenttest.FakeEnv{WorkDir: t.TempDir()}, llm.ToolCallData{
		ID: "c", Name: "s__fail", Arguments: json.RawMessage(`{}`),
	})
	if !res.IsError {
		t.Fatalf("Channel-B error rendered as success: IsError=false, output=%q", res.Output)
	}
	if !strings.Contains(res.Output, "boom: upstream 400") {
		t.Errorf("error body missing from result: %q", res.Output)
	}

	// Task 13: the conn's live Servers() snapshot must surface the
	// Channel-B failure as Error text, without demoting Status — the
	// server is still reachable and responding, just reporting an
	// application-level error for this call.
	servers := mgr.Servers()
	if len(servers) != 1 {
		t.Fatalf("expected 1 server, got %d", len(servers))
	}
	if servers[0].Status != "connected" {
		t.Errorf("status = %q, want connected (Channel-B failure must not demote)", servers[0].Status)
	}
	if !strings.Contains(servers[0].Error, "upstream 400") {
		t.Errorf("Error = %q, want it to contain %q", servers[0].Error, "upstream 400")
	}
}

// TestConnMutex_ServersAndCloseConcurrent: Servers() reads live per-conn
// state instead of copying a conn (and its mutex) by value. Servers() and
// Close() are called concurrently from two goroutines; under -race, any
// unsynchronized access to conn's session/status/closed fields must be
// caught. Afterward, Servers() must still return the server's row (status may
// read "connected" or "failed" depending on scheduling, but must never panic
// or produce a torn read), and the conn must be marked closed.
func TestConnMutex_ServersAndCloseConcurrent(t *testing.T) {
	ctx := context.Background()
	ct := newParallelTestServer(t, "s1", "t1")

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "s1", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ct)})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 50 {
			_ = mgr.Servers()
		}
	}()
	go func() {
		defer wg.Done()
		mgr.Close()
	}()
	wg.Wait()

	// Post-Close: Servers() must still return the server's row without
	// panicking or a torn read, and Close must have marked the conn closed.
	servers := mgr.Servers()
	if len(servers) != 1 || servers[0].Name != "s1" {
		t.Fatalf("Servers() after Close = %+v, want one row named s1", servers)
	}
	if servers[0].Status != "connected" && servers[0].Status != "failed" {
		t.Errorf("Servers()[0].Status = %q, want connected or failed", servers[0].Status)
	}
	if !mgr.conns[0].closed {
		t.Error("conn.closed should be true after Close()")
	}
}

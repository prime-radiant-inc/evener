package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpconfig"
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
	if outcomes[0].Err == nil || !strings.Contains(outcomes[0].Err.Error(), "command") {
		t.Errorf("outcome error %v does not mention the missing command", outcomes[0].Err)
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

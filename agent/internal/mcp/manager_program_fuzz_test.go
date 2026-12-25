package mcp

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/llm"
)

// FuzzMCPManagerProgram drives Manager through its real in-memory MCP boundary.
// It deliberately keeps every transport in-process: no stdio command, HTTP
// client, listener, or wall-clock retry is involved. The program covers the
// manager contracts that matter after connection setup:
//
//   - a startup failure remains visible without suppressing a healthy sibling;
//   - discovered names are sanitized, registered, and routed to the owning MCP
//     server through Registry.ExecuteCall;
//   - a server-level (Channel B) error is an error-typed tool result but leaves
//     a reachable connection connected;
//   - a dropped first session reconnects through a scripted second transport
//     exactly once and retries the triggering call on the replacement session;
//   - register-stage rollback removes only the losing server's own names; and
//   - Close clears the live session and is idempotent.
//
// The fuzz bytes vary the request payload and the namespacing spelling. The
// oracles compare the observable registry result and Manager.Server state, not
// implementation-private transport details.
func FuzzMCPManagerProgram(f *testing.F) {
	for _, seed := range []struct {
		payload string
		variant uint8
	}{
		{payload: "hello", variant: 0},
		{payload: "spaces and punctuation !?", variant: 7},
		{payload: "", variant: 19},
		{payload: "unicode \U0001f642", variant: 25},
	} {
		f.Add(seed.payload, seed.variant)
	}

	f.Fuzz(func(t *testing.T, rawPayload string, variant uint8) {
		if len(rawPayload) > 512 {
			return
		}
		payload := mcpProgramPayload(rawPayload)
		mcpProgramLifecycle(t, payload, variant)
		mcpProgramRollback(t, payload)
	})
}

func mcpProgramLifecycle(t *testing.T, payload string, variant uint8) {
	t.Helper()
	ctx := context.Background()
	configName := fmt.Sprintf("alpha-%c", 'a'+rune(variant%26))
	toolPrefix := sanitizeToolName(configName) + "__"

	firstServer, firstTransport := mcpProgramServer(t, "first:")
	secondServer, secondTransport := mcpProgramServer(t, "second:")
	defer func() { _ = firstServer.Close() }()
	defer func() { _ = secondServer.Close() }()

	var dialCalls atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		switch dialCalls.Add(1) {
		case 1:
			return firstTransport, nil
		case 2:
			return secondTransport, nil
		default:
			return nil, errors.New("unexpected MCP redial")
		}
	}
	failedDial := func(context.Context) (mcpsdk.Transport, error) {
		return nil, errors.New("scripted startup failure")
	}

	now := time.Unix(1_700_000_000, 0)
	mgr, outcomes := newManagerWithClock(ctx,
		[]mcpconfig.ServerConfig{
			{Name: configName, Type: "stdio"},
			{Name: "offline", Type: "stdio"},
		},
		[]func(context.Context) (mcpsdk.Transport, error){dial, failedDial},
		func() time.Time { return now })
	if mgr == nil {
		t.Fatal("NewManagerWithClock returned nil for non-empty configs")
	}
	defer mgr.Close()
	if len(outcomes) != 1 || outcomes[0].Name != "offline" || outcomes[0].Stage != "connect" || outcomes[0].Err == nil {
		t.Fatalf("startup outcomes = %+v, want one offline connect failure", outcomes)
	}
	if got := mgr.conns[0].clock(); !got.Equal(now) {
		t.Fatalf("manager clock = %v, want fake clock %v", got, now)
	}

	var reconnects atomic.Int32
	mgr.OnReconnect = func(name string) {
		if name != configName {
			t.Errorf("OnReconnect name = %q, want %q", name, configName)
		}
		reconnects.Add(1)
	}

	defs := mgr.ToolDefinitions()
	if len(defs) != 2 || !mcpProgramHasDefinition(defs, toolPrefix+"echo") || !mcpProgramHasDefinition(defs, toolPrefix+"report_error") {
		t.Fatalf("ToolDefinitions = %#v, want namespaced echo and report_error", defs)
	}

	reg := tool.NewRegistry()
	if got := mgr.RegisterTools(reg); len(got) != 0 {
		t.Fatalf("RegisterTools outcomes = %+v", got)
	}
	if reg.Get(toolPrefix+"echo") == nil || reg.Get(toolPrefix+"report_error") == nil {
		t.Fatalf("registered tools missing from registry: %v", reg.Names())
	}

	env := &agenttest.DenyEnv{WorkDir: t.TempDir(), Seed: uint64(variant)}
	first := mcpProgramExecute(ctx, t, reg, env, toolPrefix+"echo", payload)
	if first.IsError || first.Output != "first:"+payload {
		t.Fatalf("first routed call = %+v, want first server reply", first)
	}

	channelB := mcpProgramExecute(ctx, t, reg, env, toolPrefix+"report_error", payload)
	if !channelB.IsError || channelB.Err == nil || channelB.Output != "[MCP Error] upstream:"+payload {
		t.Fatalf("Channel-B result = %+v, want typed upstream error", channelB)
	}
	beforeDrop := mcpProgramServerByName(t, mgr.Servers(), configName)
	if beforeDrop.Status != "connected" || beforeDrop.Error != "[MCP Error] upstream:"+payload {
		t.Fatalf("server after Channel-B error = %+v, want connected with upstream detail", beforeDrop)
	}

	if err := firstServer.Close(); err != nil {
		t.Fatalf("close first in-memory server: %v", err)
	}
	retried := mcpProgramExecute(ctx, t, reg, env, toolPrefix+"echo", payload)
	if retried.IsError || retried.Output != "second:"+payload {
		t.Fatalf("reconnect retry = %+v, want second server reply", retried)
	}
	if got := dialCalls.Load(); got != 2 {
		t.Fatalf("dial calls = %d, want initial connection plus one redial", got)
	}
	if got := reconnects.Load(); got != 1 {
		t.Fatalf("OnReconnect calls = %d, want 1", got)
	}
	afterDrop := mcpProgramServerByName(t, mgr.Servers(), configName)
	if afterDrop.Status != "connected" {
		t.Fatalf("server after successful reconnect = %+v, want connected", afterDrop)
	}

	mgr.Close()
	mgr.Close()
	if sess := mgr.conns[0].lockedSession(); sess != nil {
		t.Fatal("Close left a live MCP session behind")
	}
}

func mcpProgramRollback(t *testing.T, payload string) {
	t.Helper()
	ctx := context.Background()
	winnerServer, winnerTransport := mcpProgramServerWithTools(t, map[string]string{
		"keep": "winner:" + payload,
		"same": "winner:" + payload,
	})
	loserServer, loserTransport := mcpProgramServerWithTools(t, map[string]string{
		"rollback": "loser:" + payload,
		"same":     "loser:" + payload,
	})
	defer func() { _ = winnerServer.Close() }()
	defer func() { _ = loserServer.Close() }()

	mgr, outcomes := NewManager(ctx,
		[]mcpconfig.ServerConfig{{Name: "foo_bar", Type: "stdio"}, {Name: "foo-bar", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){staticDial(winnerTransport), staticDial(loserTransport)},
	)
	if len(outcomes) != 0 {
		t.Fatalf("rollback manager startup outcomes = %+v", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	got := mgr.RegisterTools(reg)
	if len(got) != 1 || got[0].Name != "foo-bar" || got[0].Stage != "register" || got[0].Err == nil {
		t.Fatalf("rollback outcomes = %+v, want foo-bar register failure", got)
	}
	if reg.Get("foo_bar__keep") == nil || reg.Get("foo_bar__same") == nil {
		t.Fatalf("winner tools were not retained: %v", reg.Names())
	}
	if reg.Get("foo_bar__rollback") != nil {
		t.Fatalf("loser-owned registration survived rollback: %v", reg.Names())
	}
	if got := mcpProgramServerByName(t, mgr.Servers(), "foo-bar"); got.Status != "failed" {
		t.Fatalf("loser server state = %+v, want failed", got)
	}
	if got := mcpProgramServerByName(t, mgr.Servers(), "foo_bar"); got.Status != "connected" {
		t.Fatalf("winner server state = %+v, want connected", got)
	}
}

func mcpProgramServer(t *testing.T, prefix string) (*mcpsdk.ServerSession, mcpsdk.Transport) {
	t.Helper()
	return mcpProgramServerWithTools(t, map[string]string{
		"echo":         prefix,
		"report-error": "upstream:",
	})
}

func mcpProgramServerWithTools(t *testing.T, replies map[string]string) (*mcpsdk.ServerSession, mcpsdk.Transport) {
	t.Helper()
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "fuzz-manager", Version: "v1"}, nil)
	for name, prefix := range replies {
		server.AddTool(&mcpsdk.Tool{
			Name:        name,
			Description: "fuzz manager " + name,
			InputSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           map[string]any{"message": map[string]any{"type": "string"}},
				"required":             []string{"message"},
			},
		}, func(_ context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			var args struct {
				Message string `json:"message"`
			}
			if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
				return nil, err
			}
			return &mcpsdk.CallToolResult{
				Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: prefix + args.Message}},
				IsError: name == "report-error",
			}, nil
		})
	}
	serverTransport, clientTransport := mcpsdk.NewInMemoryTransports()
	session, err := server.Connect(context.Background(), serverTransport, nil)
	if err != nil {
		t.Fatalf("connect in-memory MCP server: %v", err)
	}
	return session, clientTransport
}

func mcpProgramExecute(ctx context.Context, t *testing.T, reg *tool.Registry, env *agenttest.DenyEnv, name, message string) tool.ExecResult {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"message": message, "intent": "fuzz manager routing"})
	if err != nil {
		t.Fatalf("marshal MCP args: %v", err)
	}
	return reg.ExecuteCall(ctx, env, llm.ToolCallData{ID: "mcp-program", Name: name, Arguments: raw})
}

func mcpProgramHasDefinition(defs []llm.ToolDefinition, want string) bool {
	for _, def := range defs {
		if def.Name == want {
			return true
		}
	}
	return false
}

func mcpProgramServerByName(t *testing.T, servers []mcpconfig.ServerInfo, want string) mcpconfig.ServerInfo {
	t.Helper()
	for _, server := range servers {
		if server.Name == want {
			return server
		}
	}
	t.Fatalf("server %q missing from %+v", want, servers)
	return mcpconfig.ServerInfo{}
}

func mcpProgramPayload(raw string) string {
	if len(raw) > 96 {
		raw = raw[:96]
	}
	return hex.EncodeToString([]byte(raw))
}

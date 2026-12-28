package mcp

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

const (
	syntheticServerCommand = "/synthetic/mcp-server"
	syntheticBwrapPath     = "/synthetic/bwrap"
)

// syntheticBwrapWrapper builds an enforcing policy by hand so a test can inspect
// the confined command without resolving a real workspace. The bwrap path is
// never executed.
func syntheticBwrapWrapper(t *testing.T) *sandbox.Wrapper {
	t.Helper()
	root := testfs.CanonicalTempDir(t)
	scope := sandbox.AccessScope{Read: sandbox.ReadAnywhere, WriteRoots: []string{root}}
	policy := sandbox.ResolvedPolicy{
		Mode:          sandbox.ModeWorkspaceWrite,
		Network:       true,
		Backend:       sandbox.BackendBwrap,
		CacheStrategy: sandbox.CacheSessionPrivate,
		FileTool:      scope,
		Spawned:       scope,
		Git:           sandbox.GitLayout{Kind: sandbox.NonGit, WorktreeRoot: root},
	}
	wrapper, err := sandbox.NewWrapper(policy, syntheticBwrapPath, sandbox.SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	return wrapper
}

// fixedEnviron stands in for the process environment, with entries that must
// reach a confined server (a plain variable) and entries that must not (an
// ambient credential and an ssh-agent handle).
func fixedEnviron() []string {
	return []string{
		"PATH=/synthetic/bin",
		"AMBIENT_PLAIN=kept",
		"EVENER_AMBIENT_API_KEY=must-not-leak",
		"SSH_AUTH_SOCK=/synthetic/agent.sock",
	}
}

func envValue(env []string, key string) (string, bool) {
	for _, entry := range env {
		if name, value, ok := strings.Cut(entry, "="); ok && name == key {
			return value, true
		}
	}
	return "", false
}

// An unconfined stdio server runs the configured command with the base
// environment and the configured entries over it.
func TestStdioTransportRunsConfiguredCommandWithMergedEnvironment(t *testing.T) {
	cfg := mcpconfig.ServerConfig{
		Type:    "stdio",
		Command: syntheticServerCommand,
		Args:    []string{"--probe"},
		Env:     map[string]string{"CONFIGURED": "value"},
	}
	for name, build := range map[string]func() (mcpsdk.Transport, error){
		"transport": func() (mcpsdk.Transport, error) { return transportForConfigWithEnv(cfg, fixedEnviron) },
		"unconfined dial": func() (mcpsdk.Transport, error) {
			return productionDialWithEnv(cfg, nil, fixedEnviron)(context.Background())
		},
	} {
		transport, err := build()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		command, ok := transport.(*mcpsdk.CommandTransport)
		if !ok || command.Command == nil {
			t.Fatalf("%s: got %T, want a command transport", name, transport)
		}
		if command.Command.Path != syntheticServerCommand || !slices.Equal(command.Command.Args, []string{syntheticServerCommand, "--probe"}) {
			t.Errorf("%s: path=%q args=%v", name, command.Command.Path, command.Command.Args)
		}
		if got, _ := envValue(command.Command.Env, "AMBIENT_PLAIN"); got != "kept" {
			t.Errorf("%s: base environment entry = %q, want kept", name, got)
		}
		if got, _ := envValue(command.Command.Env, "CONFIGURED"); got != "value" {
			t.Errorf("%s: configured entry = %q, want value", name, got)
		}
	}
}

// A confined stdio server's launcher gets no server environment at all; the
// whole environment, scrubbed of ambient credentials and the ssh-agent handle,
// plus the configured entries, rides the private child-env fd.
func TestConfinedStdioServerEnvironmentRidesThePrivateFd(t *testing.T) {
	cfg := mcpconfig.ServerConfig{
		Name:    "confined",
		Type:    "stdio",
		Command: syntheticServerCommand,
		Args:    []string{"--probe"},
		Env:     map[string]string{"CONFIGURED": "kept", "MCP_SERVER_TOKEN": "configured"},
	}
	transport, err := productionDialWithEnv(cfg, syntheticBwrapWrapper(t), fixedEnviron)(context.Background())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	command, ok := transport.(*mcpsdk.CommandTransport)
	if !ok || command.Command == nil {
		t.Fatalf("got %T, want a command transport", transport)
	}
	cmd := command.Command
	defer func() { _ = sandbox.Admit(context.Background(), cmd) }()

	if cmd.Path != syntheticBwrapPath || cmd.Args[0] != syntheticBwrapPath {
		t.Errorf("server must be spawned under bwrap: path=%q args[0]=%q", cmd.Path, cmd.Args[0])
	}
	sep := slices.Index(cmd.Args, "--")
	if sep < 0 || !slices.Equal(cmd.Args[sep+1:], []string{syntheticServerCommand, "--probe"}) {
		t.Errorf("original command must follow --: %v", cmd.Args)
	}
	if len(cmd.ExtraFiles) == 0 {
		t.Error("confined launcher must gain its private env fd")
	}
	for _, name := range []string{"AMBIENT_PLAIN", "CONFIGURED", "MCP_SERVER_TOKEN"} {
		if _, present := envValue(cmd.Env, name); present {
			t.Errorf("%s is in the sandbox launcher's environment: %v", name, cmd.Env)
		}
	}

	child := sandboxtest.ConfinedChildEnv(t, cmd)
	if child["AMBIENT_PLAIN"] != "kept" {
		t.Errorf("confined server lost a plain base entry: %v", child)
	}
	for _, name := range []string{"EVENER_AMBIENT_API_KEY", "SSH_AUTH_SOCK"} {
		if _, present := child[name]; present {
			t.Errorf("confined server sees %s", name)
		}
	}
	for name, want := range map[string]string{"CONFIGURED": "kept", "MCP_SERVER_TOKEN": "configured"} {
		if got, ok := bwrapSetenvValue(t, cmd, name); !ok || got != want {
			t.Errorf("confined server does not receive %s=%s over the private fd (got %q, present=%v)", name, want, got, ok)
		}
	}
}

// The wrapper handed to NewManager confines the dial the manager builds for a
// stdio server it was not given a transport for.
func TestNewManagerWithSandboxWrapperConfinesItsOwnDial(t *testing.T) {
	ctx := context.Background()
	wrapper := syntheticBwrapWrapper(t)
	mgr, outcomes := NewManager(ctx,
		[]mcpconfig.ServerConfig{{Name: "confined", Type: "stdio", Command: syntheticServerCommand}},
		nil, WithSandboxWrapper(wrapper))
	if mgr == nil {
		t.Fatal("NewManager returned nil")
	}
	defer mgr.Close()
	if len(outcomes) != 1 || outcomes[0].Stage != "connect" {
		t.Fatalf("outcomes = %+v, want the synthetic bwrap to fail to start", outcomes)
	}

	transport, err := mgr.conns[0].dial(ctx)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	command, ok := transport.(*mcpsdk.CommandTransport)
	if !ok || command.Command == nil || command.Command.Path != syntheticBwrapPath {
		t.Fatalf("manager-built dial = %#v, want a command run under the wrapper's bwrap", transport)
	}
	if err := sandbox.Admit(ctx, command.Command); err != nil {
		t.Errorf("releasing the never-started command: %v", err)
	}
}

func TestMergeEnvIntoReplacesOverridesAndKeepsTheRest(t *testing.T) {
	got := mergeEnvInto([]string{"A=old", "B=keep", "MALFORMED"}, map[string]string{"A": "new", "C": "add"})
	if want := []string{"A=new", "B=keep", "C=add", "MALFORMED"}; !sameSet(got, want) {
		t.Fatalf("mergeEnvInto = %v, want the entries %v", got, want)
	}
}

// A tool the registry refuses (a name over the length limit, a schema that is
// not an object) demotes its server to failed, reports a register-stage
// outcome with the cause, and advertises nothing.
func TestRegisterToolsRefusalDemotesServer(t *testing.T) {
	for name, def := range map[string]llm.ToolDefinition{
		"name too long":     {Name: strings.Repeat("x", 65), Parameters: map[string]any{"type": "object"}},
		"schema not object": {Name: "bad_schema", Description: "bad schema", Parameters: map[string]any{"type": "array"}},
	} {
		t.Run(name, func(t *testing.T) {
			mgr := &Manager{conns: []conn{{
				name:      "bad",
				status:    "connected",
				tools:     []llm.ToolDefinition{def},
				origNames: map[string]string{def.Name: def.Name},
			}}}
			outcomes := mgr.RegisterTools(tool.NewRegistry())
			if len(outcomes) != 1 || outcomes[0].Stage != "register" || outcomes[0].Err == nil {
				t.Fatalf("outcomes = %+v, want one register failure with an error", outcomes)
			}
			if got := mgr.conns[0].status; got != "failed" {
				t.Errorf("status = %q, want failed", got)
			}
			if defs := mgr.ToolDefinitions(); len(defs) != 0 {
				t.Errorf("failed registration still advertised %#v", defs)
			}
		})
	}
}

// A server whose tools/list fails is failed and holds no session.
func TestConnectOneToolsListFailureLeavesNoSession(t *testing.T) {
	ctx := context.Background()
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "list-fail", Version: "v1"}, nil)
	server.AddReceivingMiddleware(func(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
		return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
			if method == "tools/list" {
				return nil, context.DeadlineExceeded
			}
			return next(ctx, method, req)
		}
	})
	st, ct := mcpsdk.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ss.Close() }()

	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "evener", Version: "v1"}, nil)
	c := connectOne(ctx, client, mcpconfig.ServerConfig{Name: "list-fail"}, staticDial(ct))
	if c.status != "failed" || c.lastErr == nil || c.session != nil {
		t.Fatalf("status=%q err=%v session=%v, want failed with an error and no session", c.status, c.lastErr, c.session)
	}
}

// A conn that is closed, or already has a reconnect in flight, never dials.
func TestReconnectGatedConnDoesNotDial(t *testing.T) {
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "evener", Version: "v1"}, nil)
	for name, c := range map[string]*conn{
		"closed":       {closed: true},
		"reconnecting": {reconnecting: true},
	} {
		var dials atomic.Int32
		c.client = client
		c.dial = func(context.Context) (mcpsdk.Transport, error) {
			dials.Add(1)
			return nil, context.Canceled
		}
		if session, ok := c.reconnect(context.Background()); session != nil || ok {
			t.Errorf("%s: reconnect = %v, %v, want nothing", name, session, ok)
		}
		if got := dials.Load(); got != 0 {
			t.Errorf("%s: dialed %d times, want 0", name, got)
		}
	}
}

// A closed conn refuses to publish a session.
func TestConnSwapOnClosedConnCommitsNothing(t *testing.T) {
	ctx := context.Background()
	ss, ct := newReconnectTestServer(t, "s", "probe", "reply")
	defer func() { _ = ss.Close() }()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "evener", Version: "v1"}, nil)
	session, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()

	c := &conn{closed: true}
	if old, committed := c.swap(session); old != nil || committed {
		t.Fatalf("swap = %v, %v, want nothing committed", old, committed)
	}
	if c.lockedSession() != nil {
		t.Fatal("closed conn holds the session it refused")
	}
}

// closingTransport marks conn closed once the underlying connection is up,
// which is Close winning the race against a reconnect that already connected.
type closingTransport struct {
	mcpsdk.Transport
	conn *conn
}

func (t closingTransport) Connect(ctx context.Context) (mcpsdk.Connection, error) {
	connection, err := t.Transport.Connect(ctx)
	if err == nil {
		t.conn.mu.Lock()
		t.conn.closed = true
		t.conn.mu.Unlock()
	}
	return connection, err
}

// When Close lands after a reconnect connected but before it published, the
// reconnect fails, the conn keeps no session, and the new connection is closed
// instead of leaked.
func TestReconnectDiscardsSessionWhenCloseWins(t *testing.T) {
	ss, ct := newReconnectTestServer(t, "s", "probe", "reply")
	defer func() { _ = ss.Close() }()

	c := &conn{client: mcpsdk.NewClient(&mcpsdk.Implementation{Name: "evener", Version: "v1"}, nil)}
	var closes int32
	c.dial = func(context.Context) (mcpsdk.Transport, error) {
		return spyCloseTransport{inner: closingTransport{Transport: ct, conn: c}, closes: &closes}, nil
	}
	if session, ok := c.reconnect(context.Background()); session != nil || ok {
		t.Fatalf("reconnect = %v, %v, want failure", session, ok)
	}
	if c.lockedSession() != nil {
		t.Fatal("closed conn kept the reconnected session")
	}
	if atomic.LoadInt32(&closes) == 0 {
		t.Fatal("the discarded connection was never closed")
	}
}

func TestMCPSchemaToParamsShapes(t *testing.T) {
	schema := map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}
	got := mcpSchemaToParams(schema)
	props, _ := got["properties"].(map[string]any)
	if got["type"] != "object" || props["path"] == nil {
		t.Errorf("a map schema must pass through unchanged, got %v", got)
	}
	// A schema that is JSON but not an object falls back to the empty object schema.
	got = mcpSchemaToParams([]string{"not", "a", "map"})
	if got["type"] != "object" {
		t.Errorf("array schema = %v, want the empty object schema", got)
	}
}

// Content that cannot be marshaled still contributes a part, so the result is
// not silently emptied.
func TestMCPResultToStringKeepsUnmarshalableContent(t *testing.T) {
	bad := &mcpsdk.ImageContent{Meta: mcpsdk.Meta{"bad": make(chan int)}}
	if got := mcpResultToString(&mcpsdk.CallToolResult{Content: []mcpsdk.Content{bad}}); got == "" {
		t.Fatal("unmarshalable content vanished from the result")
	}
}

func TestConnClockDefaultsToWallClockUnlessInjected(t *testing.T) {
	before := time.Now()
	got := (&conn{}).clock()
	if got.Before(before) || got.After(time.Now()) {
		t.Errorf("default clock = %v, want the current time", got)
	}
	fixed := time.Unix(100, 0)
	if got := (&conn{now: func() time.Time { return fixed }}).clock(); !got.Equal(fixed) {
		t.Errorf("injected clock = %v, want %v", got, fixed)
	}
}

func TestManager_NilReceivers(t *testing.T) {
	var m *Manager
	if m.ToolDefinitions() != nil {
		t.Errorf("nil ToolDefinitions != nil")
	}
	if err := m.RegisterTools(nil); err != nil {
		t.Errorf("nil RegisterTools = %v", err)
	}
	if m.Servers() != nil {
		t.Errorf("nil Servers != nil")
	}
	m.Close() // must not panic
}

func TestMCPSchemaToParams_Fallbacks(t *testing.T) {
	// nil -> empty object schema.
	got := mcpSchemaToParams(nil)
	if got["type"] != "object" {
		t.Errorf("nil schema = %v", got)
	}
	// A non-map value that marshals cleanly goes through the re-marshal path.
	type s struct {
		Type string `json:"type"`
	}
	got = mcpSchemaToParams(s{Type: "object"})
	if got["type"] != "object" {
		t.Errorf("struct schema = %v", got)
	}
	// A value that cannot marshal falls back to the empty schema.
	got = mcpSchemaToParams(make(chan int))
	if got["type"] != "object" {
		t.Errorf("unmarshalable schema = %v", got)
	}
}

func TestMCPResultToString(t *testing.T) {
	if mcpResultToString(nil) != "" {
		t.Errorf("nil result should be empty")
	}
	// Text + non-text content, with IsError set.
	res := &mcpsdk.CallToolResult{
		IsError: true,
		Content: []mcpsdk.Content{
			&mcpsdk.TextContent{Text: "boom"},
			&mcpsdk.ImageContent{MIMEType: "image/png", Data: []byte("x")},
		},
	}
	out := mcpResultToString(res)
	if !strings.HasPrefix(out, "[MCP Error] ") {
		t.Errorf("error prefix missing: %q", out)
	}
	if !strings.Contains(out, "boom") {
		t.Errorf("text content missing: %q", out)
	}
}

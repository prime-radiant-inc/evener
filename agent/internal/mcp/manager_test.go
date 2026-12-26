package mcp

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// staticDial adapts an already-built transport into a one-shot dial factory,
// for tests that don't care about redialing — the factory always returns the
// same transport value.
func staticDial(t mcpsdk.Transport) func(context.Context) (mcpsdk.Transport, error) {
	return func(context.Context) (mcpsdk.Transport, error) { return t, nil }
}

// TestMCPManager_InMemory creates an in-process MCP server with a test tool,
// connects via InMemoryTransport, and verifies tool discovery and invocation.
func TestMCPManager_InMemory(t *testing.T) {
	ctx := context.Background()

	// Create a minimal MCP server with an "echo" tool.
	server := mcpsdk.NewServer(&mcpsdk.Implementation{
		Name:    "test-server",
		Version: "v0.0.1",
	}, nil)
	server.AddTool(&mcpsdk.Tool{
		Name:        "echo",
		Description: "Echoes the input message",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"message": map[string]any{
					"type":        "string",
					"description": "The message to echo",
				},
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
	_, ct := connectManagerInMemoryServer(t, server)

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "testserver", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ct)})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	// Check tool discovery.
	defs := mgr.ToolDefinitions()
	if len(defs) != 1 {
		t.Fatalf("expected 1 tool definition, got %d", len(defs))
	}
	if defs[0].Name != "testserver__echo" {
		t.Errorf("tool name = %q, want testserver__echo", defs[0].Name)
	}
	if defs[0].Description == "" {
		t.Error("tool description should not be empty")
	}

	// Register and execute.
	reg := tool.NewRegistry()
	if err := mgr.RegisterTools(reg); err != nil {
		t.Fatalf("RegisterTools: %v", err)
	}

	env := &agenttest.FakeEnv{WorkDir: t.TempDir()}
	result := reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID:        "call_test",
		Name:      "testserver__echo",
		Arguments: json.RawMessage(`{"message":"hello"}`),
	})
	if result.IsError {
		t.Fatalf("tool call returned error: %s", result.Output)
	}
	if result.Output != "echo: hello" {
		t.Errorf("tool output = %q, want %q", result.Output, "echo: hello")
	}
}

// TestMCPManager_MultipleServers verifies that tools from multiple servers
// are namespaced correctly and don't collide.
func TestMCPManager_MultipleServers(t *testing.T) {
	ctx := context.Background()

	_, ct1 := newManagerInMemoryServer(t, "s1", map[string]string{"greet": "hello from s1"})
	_, ct2 := newManagerInMemoryServer(t, "s2", map[string]string{"greet": "hello from s2"})

	mgr, err := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "alpha", Type: "stdio"},
		{Name: "beta", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ct1), staticDial(ct2)})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	defs := mgr.ToolDefinitions()
	if len(defs) != 2 {
		t.Fatalf("expected 2 tool defs, got %d", len(defs))
	}

	names := map[string]bool{}
	for _, d := range defs {
		names[d.Name] = true
	}
	if !names["alpha__greet"] {
		t.Error("missing alpha__greet")
	}
	if !names["beta__greet"] {
		t.Error("missing beta__greet")
	}

	// Verify invocation routes to correct server.
	reg := tool.NewRegistry()
	if err := mgr.RegisterTools(reg); err != nil {
		t.Fatal(err)
	}
	env := &agenttest.FakeEnv{WorkDir: t.TempDir()}

	r1 := reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID: "c1", Name: "alpha__greet", Arguments: json.RawMessage(`{}`),
	})
	if r1.Output != "hello from s1" {
		t.Errorf("alpha__greet output = %q, want %q", r1.Output, "hello from s1")
	}
	r2 := reg.ExecuteCall(ctx, env, llm.ToolCallData{
		ID: "c2", Name: "beta__greet", Arguments: json.RawMessage(`{}`),
	})
	if r2.Output != "hello from s2" {
		t.Errorf("beta__greet output = %q, want %q", r2.Output, "hello from s2")
	}
}

// TestMCPManager_BuiltinCollision verifies that registering an MCP tool
// that collides with a pre-existing tool produces a register-stage
// ServerOutcome for that server, rather than failing the whole batch.
func TestMCPManager_BuiltinCollision(t *testing.T) {
	ctx := context.Background()

	_, ct := newManagerInMemoryServer(t, "s", map[string]string{"echo": "ok"})

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "s", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ct)})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	// Pre-register s__echo in the registry to simulate collision.
	reg := tool.NewRegistry()
	if err := reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: "s__echo", Description: "pre-existing"},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return "built-in", nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	outcomes = mgr.RegisterTools(reg)
	if len(outcomes) != 1 || outcomes[0].Name != "s" || outcomes[0].Stage != "register" {
		t.Fatalf("want one register outcome for server %q, got %+v", "s", outcomes)
	}
}

// TestMCPManager_ToolNameTooLong verifies that an MCP tool whose namespaced
// name exceeds 64 chars produces a register-stage ServerOutcome for that
// server, rather than failing the whole batch.
func TestMCPManager_ToolNameTooLong(t *testing.T) {
	ctx := context.Background()

	longName := "abcdefghijklmnopqrstuvwxyzabcdefghijklmnopqrstuvwxyzabcdefghij" // 60 chars
	_, ct := newManagerInMemoryServer(t, "s", map[string]string{longName: ""})

	// "longservername__" (16) + 60 = 76 chars > 64 limit
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "longservername", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ct)})
	if len(outcomes) != 0 {
		t.Fatalf("NewManager: %+v", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	outcomes = mgr.RegisterTools(reg)
	if len(outcomes) != 1 || outcomes[0].Name != "longservername" || outcomes[0].Stage != "register" {
		t.Fatalf("want one register outcome for server %q, got %+v", "longservername", outcomes)
	}
}

// TestMCPManager_Empty verifies that an empty config list returns nil manager.
func TestMCPManager_Empty(t *testing.T) {
	ctx := context.Background()
	mgr, err := NewManager(ctx, nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if mgr != nil {
		t.Error("expected nil manager for empty config")
	}
}

func TestMCPManager_PerServerTimeout(t *testing.T) {
	errDial := errors.New("stop after observing context")
	var deadline time.Time
	var hasDeadline bool
	before := time.Now()
	mgr, outcomes := NewManager(t.Context(), []mcpconfig.ServerConfig{{Name: "ctx"}}, []func(context.Context) (mcpsdk.Transport, error){
		func(ctx context.Context) (mcpsdk.Transport, error) {
			deadline, hasDeadline = ctx.Deadline()
			return nil, errDial
		},
	})
	after := time.Now()
	defer mgr.Close()

	if len(outcomes) != 1 || !errors.Is(outcomes[0].Err, errDial) {
		t.Fatalf("NewManager outcomes = %+v, want dial sentinel", outcomes)
	}
	if !hasDeadline {
		t.Fatal("connect context has no deadline, want production 10s deadline")
	}
	if deadline.Before(before.Add(10*time.Second)) || deadline.After(after.Add(10*time.Second)) {
		t.Fatalf("connect deadline = %v, want creation time + 10s in [%v, %v]", deadline, before.Add(10*time.Second), after.Add(10*time.Second))
	}
}

func TestTransportForConfig_Types(t *testing.T) {
	_, auth := newManagerAuth(t)
	tests := []struct {
		name     string
		cfg      mcpconfig.ServerConfig
		wantErr  bool
		wantType string // concrete type label for non-error cases
	}{
		{"stdio valid", mcpconfig.ServerConfig{Type: "stdio", Command: "cmd"}, false, "CommandTransport"},
		{"stdio empty command", mcpconfig.ServerConfig{Type: "stdio"}, true, ""},
		{"sse valid", mcpconfig.ServerConfig{Type: "sse", URL: "http://localhost:8080"}, false, "SSEClientTransport"},
		{"sse empty url", mcpconfig.ServerConfig{Type: "sse"}, true, ""},
		{"http valid", mcpconfig.ServerConfig{Type: "http", URL: "http://localhost:8080"}, false, "StreamableClientTransport"},
		{"http empty url", mcpconfig.ServerConfig{Type: "http"}, true, ""},
		{"unknown type", mcpconfig.ServerConfig{Type: "websocket"}, true, ""},
		{"default (empty type) with command", mcpconfig.ServerConfig{Command: "cmd"}, false, "CommandTransport"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport, err := transportForConfigWithEnvAuth(tt.cfg, os.Environ, auth)
			if tt.wantErr {
				if err == nil {
					t.Error("expected error")
				}
				return
			}
			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}
			if transport == nil {
				t.Error("expected non-nil transport")
				return
			}
			switch tt.wantType {
			case "CommandTransport":
				if _, ok := transport.(*mcpsdk.CommandTransport); !ok {
					t.Errorf("got %T, want *mcpsdk.CommandTransport", transport)
				}
			case "SSEClientTransport":
				if _, ok := transport.(*mcpsdk.SSEClientTransport); !ok {
					t.Errorf("got %T, want *mcpsdk.SSEClientTransport", transport)
				}
			case "StreamableClientTransport":
				if _, ok := transport.(*mcpsdk.StreamableClientTransport); !ok {
					t.Errorf("got %T, want *mcpsdk.StreamableClientTransport", transport)
				}
			}
		})
	}
}

func TestSanitizeToolName(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"echo", "echo"},
		{"get-sum", "get_sum"},
		{"server__get-tiny-image", "server__get_tiny_image"},
		{"no-hyphens-at-all", "no_hyphens_at_all"},
		{"already_underscores", "already_underscores"},
	}
	for _, tt := range tests {
		got := sanitizeToolName(tt.in)
		if got != tt.want {
			t.Errorf("sanitizeToolName(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// TestMCPManager_Servers verifies that Servers() returns per-server info
// with names, namespaced tool names, and — for a healthy server that has
// never errored — Status "connected" with an empty Error.
func TestMCPManager_Servers(t *testing.T) {
	ctx := context.Background()

	_, ct1 := newManagerInMemoryServer(t, "s1", map[string]string{"greet": "", "farewell": ""})
	_, ct2 := newManagerInMemoryServer(t, "s2", map[string]string{"search": ""})

	mgr, err := NewManager(ctx, []mcpconfig.ServerConfig{
		{Name: "alpha", Type: "stdio"},
		{Name: "beta", Type: "stdio"},
	}, []func(context.Context) (mcpsdk.Transport, error){staticDial(ct1), staticDial(ct2)})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer mgr.Close()

	servers := mgr.Servers()
	if len(servers) != 2 {
		t.Fatalf("expected 2 servers, got %d", len(servers))
	}

	// Find alpha and beta.
	byName := map[string]mcpconfig.ServerInfo{}
	for _, s := range servers {
		byName[s.Name] = s
	}

	alpha, ok := byName["alpha"]
	if !ok {
		t.Fatal("missing server alpha")
	}
	if len(alpha.Tools) != 2 {
		t.Errorf("alpha tools: got %d, want 2", len(alpha.Tools))
	}
	alphaTools := make(map[string]bool, len(alpha.Tools))
	for _, name := range alpha.Tools {
		alphaTools[name] = true
	}
	if !alphaTools["alpha__greet"] {
		t.Error("alpha tools missing alpha__greet")
	}
	if !alphaTools["alpha__farewell"] {
		t.Error("alpha tools missing alpha__farewell")
	}
	if alpha.Status != "connected" {
		t.Errorf("alpha status = %q, want connected", alpha.Status)
	}
	if alpha.Error != "" {
		t.Errorf("alpha error = %q, want empty for a healthy server", alpha.Error)
	}

	beta, ok := byName["beta"]
	if !ok {
		t.Fatal("missing server beta")
	}
	if len(beta.Tools) != 1 {
		t.Errorf("beta tools: got %d, want 1", len(beta.Tools))
	}
	if beta.Tools[0] != "beta__search" {
		t.Errorf("beta tool name = %q, want beta__search", beta.Tools[0])
	}
}

// TestMCPManager_Servers_Nil verifies Servers() on nil manager returns nil.
func TestMCPManager_Servers_Nil(t *testing.T) {
	var mgr *Manager
	servers := mgr.Servers()
	if servers != nil {
		t.Errorf("expected nil, got %v", servers)
	}
}

func TestMergeEnv(t *testing.T) {
	// mergeEnv uses os.Environ so we can only test that extra vars appear
	// and that overriding works correctly.
	result := mergeEnvInto(os.Environ(), map[string]string{"MCP_TEST_UNIQUE_KEY_42": "value42"})

	found := slices.Contains(result, "MCP_TEST_UNIQUE_KEY_42=value42")
	if !found {
		t.Error("expected MCP_TEST_UNIQUE_KEY_42=value42 in merged env")
	}

	// Setting PATH should replace, not duplicate, and must carry the override value.
	result2 := mergeEnvInto(os.Environ(), map[string]string{"PATH": "/custom/path"})
	pathCount := 0
	for _, e := range result2 {
		key, val, _ := strings.Cut(e, "=")
		if key == "PATH" {
			pathCount++
			if val != "/custom/path" {
				t.Errorf("PATH value = %q, want /custom/path", val)
			}
		}
	}
	if pathCount != 1 {
		t.Errorf("expected exactly 1 PATH entry, got %d", pathCount)
	}
}

// newManagerWithClock builds the manager exactly as NewManager does, then
// overrides every conn's clock with now, so a test can make reconnect's
// backoff-window comparison deterministic under a fake, non-advancing clock
// instead of racing real wall-clock time (see
// TestReconnect_FailedReconnect_BackoffSuppressesImmediateRetry).
func newManagerWithClock(ctx context.Context, configs []mcpconfig.ServerConfig, dials []func(context.Context) (mcpsdk.Transport, error), now func() time.Time, opts ...Option) (*Manager, []ServerOutcome) {
	mgr, outcomes := NewManager(ctx, configs, dials, opts...)
	if mgr == nil {
		return nil, outcomes
	}
	for i := range mgr.conns {
		mgr.conns[i].now = now
	}
	return mgr, outcomes
}

const managerAuthClientID = "manager-auth-client"

// managerTokenGate records which bearer token the test MCP server currently
// accepts.
type managerTokenGate struct {
	mu    sync.RWMutex
	token string
}

func (g *managerTokenGate) set(token string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.token = token
}

func (g *managerTokenGate) allows(request *http.Request) bool {
	g.mu.RLock()
	token := g.token
	g.mu.RUnlock()
	return token != "" && request.Header.Get("Authorization") == "Bearer "+token
}

type managerRecordedRequest struct {
	Method        string
	Path          string
	RawQuery      string
	JSONRPCMethod string
	Authorization string
}

type managerRequestLog struct {
	mu       sync.Mutex
	requests []managerRecordedRequest
}

func (l *managerRequestLog) record(request *http.Request, jsonrpcMethod string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.requests = append(l.requests, managerRecordedRequest{
		Method:        request.Method,
		Path:          request.URL.Path,
		RawQuery:      request.URL.RawQuery,
		JSONRPCMethod: jsonrpcMethod,
		Authorization: request.Header.Get("Authorization"),
	})
}

func (l *managerRequestLog) snapshot() []managerRecordedRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.requests)
}

func (l *managerRequestLog) count(match func(managerRecordedRequest) bool) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	total := 0
	for _, request := range l.requests {
		if match(request) {
			total++
		}
	}
	return total
}

// readManagerJSONRPCMethod reads a POSTed JSON-RPC method and restores the
// request body so the wrapped MCP handler can still decode it.
func readManagerJSONRPCMethod(request *http.Request) string {
	if request == nil || request.Method != http.MethodPost || request.Body == nil {
		return ""
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return ""
	}
	_ = request.Body.Close()
	request.Body = io.NopCloser(bytes.NewReader(body))
	var message struct {
		Method string `json:"method"`
	}
	if err := json.Unmarshal(body, &message); err != nil {
		return ""
	}
	return message.Method
}

// managerOAuthServer is a local TLS OAuth metadata server with its test CA
// available through the TLS client helper below.
type managerOAuthServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	routes   map[string]http.HandlerFunc
	requests []managerRecordedRequest
}

func newManagerOAuthServer(t *testing.T) *managerOAuthServer {
	t.Helper()
	server := &managerOAuthServer{routes: make(map[string]http.HandlerFunc)}
	server.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		server.mu.Lock()
		server.requests = append(server.requests, managerRecordedRequest{
			Method:        request.Method,
			Path:          request.URL.Path,
			Authorization: request.Header.Get("Authorization"),
		})
		handler := server.routes[request.URL.Path]
		server.mu.Unlock()
		if handler == nil {
			http.NotFound(w, request)
			return
		}
		handler(w, request)
	}))
	server.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.srv.StartTLS()
	t.Cleanup(server.srv.Close)
	return server
}

func (s *managerOAuthServer) handle(path string, handler http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routes[path] = handler
}

func (s *managerOAuthServer) prmURL() string {
	return s.srv.URL + "/prm"
}

func (s *managerOAuthServer) countPath(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, request := range s.requests {
		if request.Path == path {
			total++
		}
	}
	return total
}

func (s *managerOAuthServer) serveMetadata(endpoint string) {
	s.handle("/prm", func(w http.ResponseWriter, _ *http.Request) {
		writeManagerJSON(w, http.StatusOK, map[string]any{
			"resource":              endpoint,
			"authorization_servers": []string{s.srv.URL},
			"scopes_supported":      []string{"files:read", "files:write"},
		})
	})
	s.handle("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		writeManagerJSON(w, http.StatusOK, map[string]any{
			"issuer":                           s.srv.URL,
			"authorization_endpoint":           s.srv.URL + "/authorize",
			"token_endpoint":                   s.srv.URL + "/token",
			"registration_endpoint":            s.srv.URL + "/register",
			"code_challenge_methods_supported": []string{"S256"},
		})
	})
}

func writeManagerJSON(w http.ResponseWriter, status int, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		http.Error(w, "encode", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func managerAuthChallenge(w http.ResponseWriter, status int, metadataURL, scope string) {
	header := fmt.Sprintf("Bearer resource_metadata=%q", metadataURL)
	if scope != "" {
		header += fmt.Sprintf(", scope=%q", scope)
	}
	w.Header().Set("WWW-Authenticate", header)
	w.WriteHeader(status)
}

func newManagerTestMCPTLSServer(t *testing.T, kind string, server *mcpsdk.Server, wrap func(http.Handler) http.Handler) *httptest.Server {
	t.Helper()
	var handler http.Handler
	switch kind {
	case "http":
		handler = mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server {
			return server
		}, &mcpsdk.StreamableHTTPOptions{JSONResponse: true})
	case "sse":
		handler = mcpsdk.NewSSEHandler(func(*http.Request) *mcpsdk.Server {
			return server
		}, nil)
	default:
		t.Fatalf("unknown test MCP transport %q", kind)
	}
	if wrap != nil {
		handler = wrap(handler)
	}
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func newManagerEchoServer(name, reply string, onCall func()) *mcpsdk.Server {
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: name, Version: "v1"}, nil)
	server.AddTool(&mcpsdk.Tool{
		Name:        "echo",
		Description: "test echo tool",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	}, func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		if onCall != nil {
			onCall()
		}
		return &mcpsdk.CallToolResult{
			Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: reply}},
		}, nil
	})
	return server
}

func newManagerTestTLSClient(t *testing.T, servers ...*httptest.Server) *http.Client {
	t.Helper()
	pool := x509.NewCertPool()
	for _, srv := range servers {
		cert := srv.Certificate()
		if cert == nil {
			t.Fatalf("test server %s has no TLS certificate", srv.URL)
		}
		pool.AddCert(cert)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

func newManagerAuth(t *testing.T, servers ...*httptest.Server) (*mcpauth.Store, *mcpauth.Authenticator) {
	t.Helper()
	client := newManagerTestTLSClient(t, servers...)
	store, err := mcpauth.OpenStore(filepath.Join(t.TempDir(), "mcp-oauth"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	return store, mcpauth.NewAuthenticator(store, client)
}

func managerCanonicalEndpoint(t *testing.T, raw string) string {
	t.Helper()
	endpoint, err := mcpauth.CanonicalEndpoint(raw)
	if err != nil {
		t.Fatalf("CanonicalEndpoint(%q): %v", raw, err)
	}
	return endpoint
}

func managerTokenRecord(issuer, endpoint, accessToken, refreshToken string) mcpauth.TokenRecord {
	return mcpauth.TokenRecord{
		Version:                 1,
		Issuer:                  issuer,
		Endpoint:                endpoint,
		Resource:                endpoint,
		TokenEndpoint:           issuer + "/token",
		TokenEndpointAuthMethod: "none",
		RevocationAuthMethod:    "none",
		ClientID:                managerAuthClientID,
		ClientSource:            mcpauth.ClientSourceConfig,
		RedirectURI:             mcpauth.DefaultRedirectURI,
		RequestedScopes:         []string{"files:read"},
		GrantedScopes:           []string{"files:read"},
		SignInGeneration:        1,
		AccessToken:             accessToken,
		RefreshToken:            refreshToken,
		TokenType:               "Bearer",
		State:                   mcpauth.TokenStateOK,
	}
}

func saveManagerAuthToken(t *testing.T, store *mcpauth.Store, record mcpauth.TokenRecord) {
	t.Helper()
	lock, err := store.AcquireTokenLock(context.Background(), record.Issuer, record.Endpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock: %v", err)
	}
	defer lock.Unlock()
	if err := lock.Save(record); err != nil {
		t.Fatalf("Save token record: %v", err)
	}
}

func managerDirectToolCall(ctx context.Context, t *testing.T, reg *tool.Registry, name string) (string, error) {
	t.Helper()
	registered := reg.Get(name)
	if registered == nil {
		return "", fmt.Errorf("tool %q is not registered", name)
	}
	value, err := registered.Exec(ctx, &agenttest.FakeEnv{WorkDir: t.TempDir()}, map[string]any{})
	if err != nil {
		return "", err
	}
	switch result := value.(type) {
	case tool.StructuredResult:
		return result.Output, nil
	case string:
		return result, nil
	default:
		return "", fmt.Errorf("unexpected MCP tool result type %T", value)
	}
}

// newManagerFixedReplyServer builds an in-memory MCP server named name that
// exposes one no-op tool per entry in replies, each answering with its text
// reply.
func newManagerFixedReplyServer(name string, replies map[string]string) *mcpsdk.Server {
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: name, Version: "v1"}, nil)
	for toolName, reply := range replies {
		server.AddTool(&mcpsdk.Tool{
			Name:        toolName,
			Description: "test tool " + toolName,
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		}, func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			return &mcpsdk.CallToolResult{
				Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: reply}},
			}, nil
		})
	}
	return server
}

// newManagerFixedReplyServerTools builds an in-memory MCP server named name
// whose tools each reply "ok".
func newManagerFixedReplyServerTools(name string, toolNames ...string) *mcpsdk.Server {
	replies := make(map[string]string, len(toolNames))
	for _, toolName := range toolNames {
		replies[toolName] = "ok"
	}
	return newManagerFixedReplyServer(name, replies)
}

// connectManagerInMemoryServer connects server over in-memory transports and
// returns its server session together with the client-side transport.
func connectManagerInMemoryServer(t *testing.T, server *mcpsdk.Server) (*mcpsdk.ServerSession, mcpsdk.Transport) {
	t.Helper()
	st, ct := mcpsdk.NewInMemoryTransports()
	ss, err := server.Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatalf("in-memory MCP server connect: %v", err)
	}
	return ss, ct
}

// newManagerInMemoryServer builds and connects a fixed-reply in-memory MCP
// server, returning its server session and client transport.
func newManagerInMemoryServer(t *testing.T, name string, replies map[string]string) (*mcpsdk.ServerSession, mcpsdk.Transport) {
	t.Helper()
	return connectManagerInMemoryServer(t, newManagerFixedReplyServer(name, replies))
}

// newManagerInMemoryToolsServer builds and connects an in-memory MCP server
// whose tools each reply "ok".
func newManagerInMemoryToolsServer(t *testing.T, name string, toolNames ...string) (*mcpsdk.ServerSession, mcpsdk.Transport) {
	t.Helper()
	return connectManagerInMemoryServer(t, newManagerFixedReplyServerTools(name, toolNames...))
}

// newManagerRunningEchoTransport starts an echo server on an in-memory
// transport and returns the client-side transport without touching testing.T,
// so dial factories can build one from the manager's own goroutine.
func newManagerRunningEchoTransport(name, reply string) mcpsdk.Transport {
	ct, st := mcpsdk.NewInMemoryTransports()
	srv := newManagerEchoServer(name, reply, nil)
	go func() { _ = srv.Run(context.Background(), st) }()
	return ct
}

// newManagerListFailServer builds an in-memory MCP server named name whose
// tools/list request fails with err.
func newManagerListFailServer(name string, err error) *mcpsdk.Server {
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: name, Version: "v1"}, nil)
	server.AddReceivingMiddleware(func(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
		return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
			if method == "tools/list" {
				return nil, err
			}
			return next(ctx, method, req)
		}
	})
	return server
}

// managerHold blocks the first request that reaches it until releaseHold is
// called. wait fails the test if no request reaches the hold point within five
// seconds, and cleanup releases the hold if a test exits early.
type managerHold struct {
	entered     chan struct{}
	release     chan struct{}
	enterOnce   sync.Once
	releaseOnce sync.Once
}

func newManagerHold(t *testing.T) *managerHold {
	t.Helper()
	h := &managerHold{entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(h.releaseHold)
	return h
}

func (h *managerHold) hold() {
	h.enterOnce.Do(func() { close(h.entered) })
	<-h.release
}

func (h *managerHold) holdContext(ctx context.Context) bool {
	h.enterOnce.Do(func() { close(h.entered) })
	select {
	case <-h.release:
		return true
	case <-ctx.Done():
		return false
	}
}

func (h *managerHold) wait(t *testing.T, message string) {
	t.Helper()
	if !h.enteredWithin(5 * time.Second) {
		t.Fatal(message)
	}
}

func (h *managerHold) enteredWithin(timeout time.Duration) bool {
	select {
	case <-h.entered:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (h *managerHold) releaseHold() {
	h.releaseOnce.Do(func() { close(h.release) })
}

// managerReplacementDial returns a dial factory that serves the initial
// connection through the OAuth HTTP transport and blocks the second
// (replacement) dial until releaseHold is called or its context ends,
// counting calls in dialCount.
func managerReplacementDial(t *testing.T, cfg mcpconfig.ServerConfig, auth *mcpauth.Authenticator) (func(context.Context) (mcpsdk.Transport, error), *atomic.Int32, *managerHold) {
	t.Helper()
	hold := newManagerHold(t)
	dialCount := new(atomic.Int32)
	dial := func(dialCtx context.Context) (mcpsdk.Transport, error) {
		if dialCount.Add(1) == 2 && !hold.holdContext(dialCtx) {
			return nil, dialCtx.Err()
		}
		return transportForConfigWithEnvAuth(cfg, os.Environ, auth)
	}
	return dial, dialCount, hold
}

func TestManager_AuthFlowColdConnectRefresh(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const (
		initialAccess    = "revoked-initial-access"
		refreshedAccess  = "cold-connect-refreshed-access"
		refreshedRefresh = "cold-connect-refreshed-refresh"
	)
	oauth := newManagerOAuthServer(t)
	var refreshAllowed atomic.Bool
	refreshAllowed.Store(true)
	oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		if !refreshAllowed.Load() {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
			return
		}
		writeManagerJSON(w, http.StatusOK, map[string]any{
			"access_token":  refreshedAccess,
			"token_type":    "Bearer",
			"refresh_token": refreshedRefresh,
			"expires_in":    3600,
			"scope":         "files:read",
		})
	})
	gate := &managerTokenGate{}
	gate.set(refreshedAccess)
	requests := &managerRequestLog{}
	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("cold", "echoed", nil), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method := readManagerJSONRPCMethod(r)
			requests.record(r, method)
			if !gate.allows(r) {
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)
	store, auth := newManagerAuth(t, oauth.srv, srv)
	saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, initialAccess, "initial-refresh-token"))

	cfg := mcpconfig.ServerConfig{
		Name:  "cold",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes = %+v", outcomes)
	}
	defer mgr.Close()

	defs := mgr.ToolDefinitions()
	if len(defs) != 1 || defs[0].Name != "cold__echo" {
		t.Fatalf("ToolDefinitions = %+v, want [cold__echo]", defs)
	}
	stored, found, err := store.LoadToken(oauth.srv.URL, endpoint)
	if err != nil {
		t.Fatalf("LoadToken: %v", err)
	}
	if !found || stored.AccessToken != refreshedAccess {
		t.Fatalf("stored token = found:%v access:%q, want refreshed access", found, stored.AccessToken)
	}
	if got := oauth.countPath("/token"); got != 1 {
		t.Fatalf("token endpoint calls = %d, want 1 cold-connect refresh", got)
	}
	var sawRevoked, sawRefreshed bool
	for _, recorded := range requests.snapshot() {
		switch recorded.Authorization {
		case "Bearer " + initialAccess:
			sawRevoked = true
		case "Bearer " + refreshedAccess:
			sawRefreshed = true
		}
	}
	if !sawRevoked || !sawRefreshed {
		t.Fatalf("MCP requests saw revoked=%v refreshed=%v, want both across cold-connect refresh", sawRevoked, sawRefreshed)
	}

	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools = %+v", regOutcomes)
	}
	gate.set("another-token-no-longer-valid")
	refreshAllowed.Store(false)
	if _, err := managerDirectToolCall(ctx, t, reg, "cold__echo"); err == nil {
		t.Fatal("tool call after revocation succeeded, want typed auth error")
	} else if authErr, ok := errors.AsType[*mcpauth.AuthError](err); !ok {
		t.Fatalf("tool call error = %v, want *mcpauth.AuthError", err)
	} else if authErr.Kind != mcpauth.ErrKindReauthRequired && authErr.Kind != mcpauth.ErrKindNeedsAuth {
		t.Fatalf("auth error kind = %q, want needs_auth or reauth_required", authErr.Kind)
	}
	if _, err := managerDirectToolCall(ctx, t, reg, "cold__echo"); err == nil {
		t.Fatal("second unauthorized call succeeded, want cached typed auth error")
	} else if _, ok := errors.AsType[*mcpauth.AuthError](err); !ok {
		t.Fatalf("second unauthorized call error = %v, want *mcpauth.AuthError", err)
	}
	if got := mgr.ToolDefinitions(); len(got) != 1 {
		t.Fatalf("ToolDefinitions after auth failure = %+v, want preserved tools", got)
	}
}

func TestManager_NeedsAuthPreservesTools(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const (
		firstAccess  = "needs-auth-first-access"
		secondAccess = "needs-auth-second-access"
	)
	oauth := newManagerOAuthServer(t)
	oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})
	gate := &managerTokenGate{}
	gate.set(firstAccess)
	requests := &managerRequestLog{}
	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("needs-auth", "echoed", nil), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method := readManagerJSONRPCMethod(r)
			requests.record(r, method)
			if !gate.allows(r) {
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)
	store, auth := newManagerAuth(t, oauth.srv, srv)
	saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, firstAccess, "first-refresh"))

	cfg := mcpconfig.ServerConfig{
		Name:  "svc",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes = %+v", outcomes)
	}
	defer mgr.Close()
	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools = %+v", regOutcomes)
	}
	if out, err := managerDirectToolCall(ctx, t, reg, "svc__echo"); err != nil || out != "echoed" {
		t.Fatalf("initial tool call = (%q, %v), want echoed", out, err)
	}

	gate.set("revoked-by-server")
	if _, err := managerDirectToolCall(ctx, t, reg, "svc__echo"); err == nil {
		t.Fatal("live revoked call succeeded, want typed auth error")
	} else {
		authErr, ok := errors.AsType[*mcpauth.AuthError](err)
		if !ok {
			t.Fatalf("live revoked error = %v, want *mcpauth.AuthError", err)
		}
		if authErr.Kind != mcpauth.ErrKindReauthRequired {
			t.Fatalf("live revoked kind = %q, want %q", authErr.Kind, mcpauth.ErrKindReauthRequired)
		}
	}
	if servers := mgr.Servers(); len(servers) != 1 || servers[0].Status != "needs_auth" {
		t.Fatalf("Servers after live 401 = %+v, want status needs_auth", servers)
	}
	if defs := mgr.ToolDefinitions(); len(defs) != 1 || defs[0].Name != "svc__echo" {
		t.Fatalf("ToolDefinitions after live 401 = %+v, want preserved svc__echo", defs)
	}

	requestsBefore := len(requests.snapshot())
	if _, err := managerDirectToolCall(ctx, t, reg, "svc__echo"); err == nil {
		t.Fatal("unchanged-fingerprint needs_auth call succeeded, want cached auth error")
	} else {
		authErr, ok := errors.AsType[*mcpauth.AuthError](err)
		if !ok {
			t.Fatalf("cached needs_auth error = %v, want *mcpauth.AuthError", err)
		}
		if authErr.Kind != mcpauth.ErrKindReauthRequired {
			t.Fatalf("cached needs_auth kind = %q, want %q", authErr.Kind, mcpauth.ErrKindReauthRequired)
		}
	}
	if got := len(requests.snapshot()); got != requestsBefore {
		t.Fatalf("unchanged-fingerprint needs_auth call sent %d server requests, want 0", got-requestsBefore)
	}
	if servers := mgr.Servers(); servers[0].Status != "needs_auth" {
		t.Fatalf("status after cached needs_auth call = %q, want needs_auth (not degraded)", servers[0].Status)
	}

	fpBefore, err := store.CredentialFingerprint(endpoint)
	if err != nil {
		t.Fatalf("CredentialFingerprint before: %v", err)
	}
	saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, secondAccess, "second-refresh"))
	fpAfter, err := store.CredentialFingerprint(endpoint)
	if err != nil {
		t.Fatalf("CredentialFingerprint after: %v", err)
	}
	if fpAfter == fpBefore {
		t.Fatal("saving a new credential did not change the endpoint fingerprint")
	}
	gate.set(secondAccess)
	changeIndex := len(requests.snapshot())
	if out, err := managerDirectToolCall(ctx, t, reg, "svc__echo"); err != nil || out != "echoed" {
		t.Fatalf("call after credential change = (%q, %v), want echoed", out, err)
	}
	var sawInitialize, sawFirstToken bool
	for _, recorded := range requests.snapshot()[changeIndex:] {
		if recorded.JSONRPCMethod == "initialize" {
			sawInitialize = true
		}
		if recorded.Authorization == "Bearer "+firstAccess {
			sawFirstToken = true
		}
	}
	if !sawInitialize {
		t.Fatal("credential change did not dial and initialize a replacement session before the call")
	}
	if sawFirstToken {
		t.Fatal("replacement call replayed the expired credential instead of replacing the session")
	}
	if servers := mgr.Servers(); servers[0].Status != "connected" || servers[0].Error != "" {
		t.Fatalf("Servers after successful call = %+v, want connected with no error", servers)
	}
	if defs := mgr.ToolDefinitions(); len(defs) != 1 || defs[0].Name != "svc__echo" {
		t.Fatalf("ToolDefinitions after successful call = %+v, want svc__echo", defs)
	}
}

func TestManager_LatchedSSE403Replacement(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const accessToken = "sse-latched-access"
	oauth := newManagerOAuthServer(t)
	oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})
	gate := &managerTokenGate{}
	gate.set(accessToken)
	requests := &managerRequestLog{}
	var allowTool atomic.Bool
	var toolCalls atomic.Int32
	srv := newManagerTestMCPTLSServer(t, "sse", newManagerEchoServer("latched", "ran", func() {
		toolCalls.Add(1)
	}), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method := readManagerJSONRPCMethod(r)
			requests.record(r, method)
			if !gate.allows(r) {
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			if r.Method == http.MethodPost && method == "tools/call" && !allowTool.Load() {
				managerAuthChallenge(w, http.StatusForbidden, oauth.prmURL(), "files:write")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)
	store, auth := newManagerAuth(t, oauth.srv, srv)
	saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, accessToken, "sse-refresh"))

	cfg := mcpconfig.ServerConfig{
		Name:  "latched",
		Type:  "sse",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
	now := time.Unix(1000, 0)
	mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{cfg}, nil, func() time.Time { return now }, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes = %+v", outcomes)
	}
	defer mgr.Close()
	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools = %+v", regOutcomes)
	}
	if _, err := managerDirectToolCall(ctx, t, reg, "latched__echo"); err == nil {
		t.Fatal("insufficient-scope call succeeded, want typed auth error")
	} else if authErr, ok := errors.AsType[*mcpauth.AuthError](err); !ok {
		t.Fatalf("insufficient-scope error = %v, want *mcpauth.AuthError", err)
	} else if authErr.Kind != mcpauth.ErrKindInsufficientScope {
		t.Fatalf("insufficient-scope kind = %q, want %q", authErr.Kind, mcpauth.ErrKindInsufficientScope)
	}
	if got := toolCalls.Load(); got != 0 {
		t.Fatalf("refused call reached tool handler %d times, want 0", got)
	}
	record, found, err := store.LoadToken(oauth.srv.URL, endpoint)
	if err != nil {
		t.Fatalf("LoadToken: %v", err)
	}
	if !found || !slices.Contains(record.PendingRequiredScopes, "files:write") {
		t.Fatalf("token pending scopes = %v, want files:write recorded", record.PendingRequiredScopes)
	}
	var sawSessionPost bool
	for _, recorded := range requests.snapshot() {
		if recorded.Method == http.MethodPost && recorded.JSONRPCMethod == "tools/call" && strings.Contains(recorded.RawQuery, "sessionid=") {
			sawSessionPost = true
		}
	}
	if !sawSessionPost {
		t.Fatal("403 refusal did not arrive on an SSE message POST carrying ?sessionid=")
	}

	// Same still-valid token, same post-403 store state: only the server's
	// granted-scope policy changed. The latched SSE session must still be
	// replaced before the next call.
	fpBefore, err := store.CredentialFingerprint(endpoint)
	if err != nil {
		t.Fatalf("CredentialFingerprint: %v", err)
	}
	beforeGets := requests.count(func(request managerRecordedRequest) bool {
		return request.Method == http.MethodGet
	})
	beforeInitializes := requests.count(func(request managerRecordedRequest) bool {
		return request.JSONRPCMethod == "initialize"
	})
	allowTool.Store(true)
	mgr.conns[0].mu.Lock()
	mgr.conns[0].backoffUntil = now.Add(reconnectBackoff)
	mgr.conns[0].mu.Unlock()
	if out, err := managerDirectToolCall(ctx, t, reg, "latched__echo"); err != nil || out != "ran" {
		t.Fatalf("call after scope grant = (%q, %v), want ran via replacement SSE session", out, err)
	}
	if got := toolCalls.Load(); got != 1 {
		t.Fatalf("tool handler calls = %d after replacement call, want 1 (no replay of refused call)", got)
	}
	fpAfter, err := store.CredentialFingerprint(endpoint)
	if err != nil {
		t.Fatalf("CredentialFingerprint after: %v", err)
	}
	if fpAfter != fpBefore {
		t.Fatalf("store fingerprint changed (%s -> %s), test requires same-token replacement", fpBefore, fpAfter)
	}
	afterGets := requests.count(func(request managerRecordedRequest) bool {
		return request.Method == http.MethodGet
	})
	if afterGets <= beforeGets {
		t.Fatalf("SSE GET streams = %d, want replacement redial (was %d)", afterGets, beforeGets)
	}
	afterInitializes := requests.count(func(request managerRecordedRequest) bool {
		return request.JSONRPCMethod == "initialize"
	})
	if afterInitializes <= beforeInitializes {
		t.Fatalf("initialize requests = %d, want replacement handshake (was %d)", afterInitializes, beforeInitializes)
	}
	if out, err := managerDirectToolCall(ctx, t, reg, "latched__echo"); err != nil || out != "ran" {
		t.Fatalf("second call within reconnectBackoff = (%q, %v), want ran", out, err)
	}
	if got := toolCalls.Load(); got != 2 {
		t.Fatalf("tool handler calls = %d after two successful calls, want 2", got)
	}
}

func TestManager_SSEStreamSurvivesSetupAndReplacement(t *testing.T) {
	// Deliberately not parallel: the delayed-cleanup subtest shortens the
	// package-wide cleanup request timeout seam.
	ctx := context.Background()

	t.Run("connect and replacement streams stay usable", func(t *testing.T) {
		const (
			firstAccess  = "sse-stream-first-access"
			secondAccess = "sse-stream-second-access"
		)
		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})
		gate := &managerTokenGate{}
		gate.set(firstAccess)
		requests := &managerRequestLog{}
		srv := newManagerTestMCPTLSServer(t, "sse", newManagerEchoServer("sse-live", "pong", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method := readManagerJSONRPCMethod(r)
				requests.record(r, method)
				if !gate.allows(r) {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, firstAccess, "sse-first-refresh"))
		cfg := mcpconfig.ServerConfig{
			Name:  "sse-live",
			Type:  "sse",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer mgr.Close()
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v", regOutcomes)
		}
		if out, err := managerDirectToolCall(ctx, t, reg, "sse_live__echo"); err != nil || out != "pong" {
			t.Fatalf("call after connectOne = (%q, %v), want pong (SSE GET stream must survive setup)", out, err)
		}

		gate.set("revoked-for-replacement")
		if _, err := managerDirectToolCall(ctx, t, reg, "sse_live__echo"); err == nil {
			t.Fatal("revoked SSE call succeeded, want typed auth error")
		} else if _, ok := errors.AsType[*mcpauth.AuthError](err); !ok {
			t.Fatalf("revoked SSE error = %v, want *mcpauth.AuthError", err)
		}
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, secondAccess, "sse-second-refresh"))
		gate.set(secondAccess)
		if out, err := managerDirectToolCall(ctx, t, reg, "sse_live__echo"); err != nil || out != "pong" {
			t.Fatalf("call after replacement redial = (%q, %v), want pong (replacement SSE stream must survive)", out, err)
		}
		if out, err := managerDirectToolCall(ctx, t, reg, "sse_live__echo"); err != nil || out != "pong" {
			t.Fatalf("second call after replacement = (%q, %v), want pong", out, err)
		}
		if gets := requests.count(func(request managerRecordedRequest) bool {
			return request.Method == http.MethodGet
		}); gets < 2 {
			t.Fatalf("SSE GET streams = %d, want initial plus replacement", gets)
		}
	})

	t.Run("delayed setup respects deadline", func(t *testing.T) {
		const accessToken = "sse-slow-setup-access"
		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})
		gate := &managerTokenGate{}
		gate.set(accessToken)
		requests := &managerRequestLog{}
		started := make(chan struct{})
		var startedOnce sync.Once
		release := make(chan struct{})
		var releaseOnce sync.Once
		closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(closeRelease)
		srv := newManagerTestMCPTLSServer(t, "sse", newManagerEchoServer("slow-setup", "unused", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method := readManagerJSONRPCMethod(r)
				requests.record(r, method)
				if !gate.allows(r) {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				if r.Method == http.MethodGet {
					startedOnce.Do(func() { close(started) })
					select {
					case <-r.Context().Done():
					case <-release:
					}
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, accessToken, "slow-setup-refresh"))
		cfg := mcpconfig.ServerConfig{
			Name:  "slow-setup",
			Type:  "sse",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		setupCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		done := make(chan struct{})
		var (
			mgr      *Manager
			outcomes []ServerOutcome
		)
		go func() {
			defer close(done)
			mgr, outcomes = NewManager(setupCtx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		}()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			closeRelease()
			t.Fatal("delayed setup never reached its authenticated GET stream")
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			closeRelease()
			t.Fatal("delayed SSE setup ignored its setup deadline")
		}
		closeRelease()
		defer mgr.Close()
		if len(outcomes) != 1 || outcomes[0].Stage != "connect" || outcomes[0].Err == nil {
			t.Fatalf("NewManager outcomes = %+v, want one failed connect outcome", outcomes)
		}
	})

	t.Run("delayed cleanup respects deadline", func(t *testing.T) {
		const accessToken = "streamable-slow-cleanup-access"
		previousTimeout := mcpCleanupRequestTimeout
		mcpCleanupRequestTimeout = 150 * time.Millisecond
		t.Cleanup(func() { mcpCleanupRequestTimeout = previousTimeout })

		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})
		gate := &managerTokenGate{}
		gate.set(accessToken)
		requests := &managerRequestLog{}
		deleteStarted := make(chan struct{})
		deleteAborted := make(chan struct{})
		var deleteOnce, abortOnce sync.Once
		release := make(chan struct{})
		var releaseOnce sync.Once
		closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(closeRelease)
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("slow-cleanup", "ok", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method := readManagerJSONRPCMethod(r)
				requests.record(r, method)
				if !gate.allows(r) {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				if r.Method == http.MethodDelete {
					deleteOnce.Do(func() { close(deleteStarted) })
					select {
					case <-r.Context().Done():
						abortOnce.Do(func() { close(deleteAborted) })
					case <-release:
					}
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, accessToken, "slow-cleanup-refresh"))
		cfg := mcpconfig.ServerConfig{
			Name:  "slow-cleanup",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		closed := make(chan struct{})
		go func() {
			defer close(closed)
			mgr.Close()
		}()
		select {
		case <-deleteStarted:
		case <-time.After(5 * time.Second):
			closeRelease()
			t.Fatal("streamable session close never issued DELETE")
		}
		select {
		case <-closed:
		case <-time.After(5 * time.Second):
			closeRelease()
			t.Fatal("delayed streamable cleanup ignored its cleanup deadline")
		}
		select {
		case <-deleteAborted:
		case <-time.After(5 * time.Second):
			closeRelease()
			t.Fatal("delayed DELETE request context was never cancelled")
		}
		if deletes := requests.count(func(request managerRecordedRequest) bool {
			return request.Method == http.MethodDelete
		}); deletes == 0 {
			t.Fatal("no DELETE request observed")
		}
	})
}

func TestManager_BackoffBypassedByCredentialChange(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const acceptedAccess = "backoff-bypass-accepted"
	oauth := newManagerOAuthServer(t)
	oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})
	gate := &managerTokenGate{}
	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("backoff", "recovered", nil), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !gate.allows(r) {
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)
	store, auth := newManagerAuth(t, oauth.srv, srv)
	cfg := mcpconfig.ServerConfig{
		Name:  "svc",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
	var dials atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		dials.Add(1)
		return transportForConfigWithEnvAuth(cfg, os.Environ, auth)
	}
	now := time.Unix(1000, 0)
	mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{cfg},
		[]func(context.Context) (mcpsdk.Transport, error){dial},
		func() time.Time { return now }, WithMCPAuth(auth))
	if len(outcomes) != 1 || outcomes[0].Stage != "connect" {
		t.Fatalf("NewManager outcomes = %+v, want one connect-stage failure", outcomes)
	}
	if _, ok := errors.AsType[*mcpauth.AuthError](outcomes[0].Err); !ok {
		t.Fatalf("initial connect error = %v, want *mcpauth.AuthError", outcomes[0].Err)
	}
	defer mgr.Close()
	if got := dials.Load(); got != 1 {
		t.Fatalf("initial dials = %d, want 1", got)
	}
	if servers := mgr.Servers(); len(servers) != 1 || servers[0].Status != "needs_auth" {
		t.Fatalf("Servers after initial auth failure = %+v, want needs_auth", servers)
	}
	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools = %+v", regOutcomes)
	}
	if reg.Get("svc__echo") != nil {
		t.Fatal("servers that need auth at initial connect must register no tools")
	}

	recovered, retryOutcomes := mgr.RetryFailed(ctx, reg)
	if len(recovered) != 0 || len(retryOutcomes) != 1 || retryOutcomes[0].Stage != "connect" {
		t.Fatalf("first RetryFailed = (%+v, %+v), want one connect-stage outcome", recovered, retryOutcomes)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dials after first retry = %d, want 2", got)
	}
	recovered, retryOutcomes = mgr.RetryFailed(ctx, reg)
	if len(recovered) != 0 || len(retryOutcomes) != 0 {
		t.Fatalf("RetryFailed inside backoff = (%+v, %+v), want no attempt", recovered, retryOutcomes)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dials inside backoff = %d, want still 2", got)
	}

	beforeFingerprint := mgr.authFingerprint(cfg.URL)
	saveManagerAuthToken(t, store, managerTokenRecord(
		"https://unrelated-issuer.example.test",
		"https://unrelated-endpoint.example.test/mcp",
		"unrelated-access", "unrelated-refresh"))
	if after := mgr.authFingerprint(cfg.URL); after != beforeFingerprint {
		t.Fatalf("unrelated store change altered endpoint fingerprint: %s -> %s", beforeFingerprint, after)
	}
	recovered, retryOutcomes = mgr.RetryFailed(ctx, reg)
	if len(recovered) != 0 || len(retryOutcomes) != 0 {
		t.Fatalf("RetryFailed after unrelated store change = (%+v, %+v), want no attempt", recovered, retryOutcomes)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("dials after unrelated store change = %d, want still 2", got)
	}

	gate.set(acceptedAccess)
	saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, acceptedAccess, "accepted-refresh"))
	if after := mgr.authFingerprint(cfg.URL); after == beforeFingerprint {
		t.Fatal("ephemeral credential for this endpoint did not change its fingerprint")
	}
	recovered, retryOutcomes = mgr.RetryFailed(ctx, reg)
	if len(retryOutcomes) != 0 {
		t.Fatalf("RetryFailed after credential change outcomes = %+v, want none", retryOutcomes)
	}
	if len(recovered) != 1 || recovered[0].Name != "svc" {
		t.Fatalf("RetryFailed after credential change recovered = %+v, want svc", recovered)
	}
	if got := dials.Load(); got != 3 {
		t.Fatalf("dials after credential change = %d, want 3 (backoff bypassed)", got)
	}
	if reg.Get("svc__echo") == nil {
		t.Fatal("recovered tool svc__echo missing from registry")
	}
	if servers := mgr.Servers(); len(servers) != 1 || servers[0].Status != "connected" {
		t.Fatalf("Servers after recovery = %+v, want connected", servers)
	}
}

func TestManager_HTTP403StepUpReplacesConnectedSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const (
		initialToken = "http-403-initial-access"
		stepUpToken  = "http-403-step-up-access"
	)
	oauth := newManagerOAuthServer(t)
	oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})
	requests := &managerRequestLog{}
	var toolCalls atomic.Int32
	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("stepup", "ran", func() {
		toolCalls.Add(1)
	}), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method := readManagerJSONRPCMethod(r)
			requests.record(r, method)
			token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			switch token {
			case "":
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			case initialToken, stepUpToken:
			default:
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			if r.Method == http.MethodPost && method == "tools/call" && token == initialToken {
				managerAuthChallenge(w, http.StatusForbidden, oauth.prmURL(), "files:write")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)
	store, auth := newManagerAuth(t, oauth.srv, srv)
	saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, initialToken, "stepup-initial-refresh"))

	cfg := mcpconfig.ServerConfig{
		Name:  "stepup",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes = %+v", outcomes)
	}
	defer mgr.Close()
	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools = %+v", regOutcomes)
	}

	if _, err := managerDirectToolCall(ctx, t, reg, "stepup__echo"); err == nil {
		t.Fatal("insufficient-scope call succeeded, want typed auth error")
	} else if authErr, ok := errors.AsType[*mcpauth.AuthError](err); !ok {
		t.Fatalf("insufficient-scope error = %v, want *mcpauth.AuthError", err)
	} else if authErr.Kind != mcpauth.ErrKindInsufficientScope {
		t.Fatalf("insufficient-scope kind = %q, want %q", authErr.Kind, mcpauth.ErrKindInsufficientScope)
	}
	if got := toolCalls.Load(); got != 0 {
		t.Fatalf("refused call reached tool handler %d times, want 0", got)
	}

	// A call before any credential change must reuse the live HTTP session
	// rather than redialing because the 403 challenge record changed.
	initialBefore := requests.count(func(request managerRecordedRequest) bool {
		return request.JSONRPCMethod == "initialize"
	})
	if _, err := managerDirectToolCall(ctx, t, reg, "stepup__echo"); err == nil {
		t.Fatal("second insufficient-scope call succeeded, want typed auth error")
	} else if authErr, ok := errors.AsType[*mcpauth.AuthError](err); !ok {
		t.Fatalf("second insufficient-scope error = %v, want *mcpauth.AuthError", err)
	} else if authErr.Kind != mcpauth.ErrKindInsufficientScope {
		t.Fatalf("second insufficient-scope kind = %q, want %q", authErr.Kind, mcpauth.ErrKindInsufficientScope)
	}
	if initialAfter := requests.count(func(request managerRecordedRequest) bool {
		return request.JSONRPCMethod == "initialize"
	}); initialAfter != initialBefore {
		t.Fatalf("initialize requests after unchanged-fingerprint 403 = %d, want %d (no spurious redial)", initialAfter, initialBefore)
	}

	stepUpRecord := managerTokenRecord(oauth.srv.URL, endpoint, stepUpToken, "stepup-refresh")
	stepUpRecord.GrantedScopes = []string{"files:read", "files:write"}
	stepUpRecord.RequestedScopes = []string{"files:read", "files:write"}
	saveManagerAuthToken(t, store, stepUpRecord)
	changeIndex := len(requests.snapshot())
	if out, err := managerDirectToolCall(ctx, t, reg, "stepup__echo"); err != nil || out != "ran" {
		t.Fatalf("call after step-up token = (%q, %v), want ran via replacement session", out, err)
	}
	if got := toolCalls.Load(); got != 1 {
		t.Fatalf("tool handler calls = %d, want 1", got)
	}
	var sawInitialize, sawStepUpToolCall bool
	for _, recorded := range requests.snapshot()[changeIndex:] {
		if recorded.JSONRPCMethod == "initialize" {
			sawInitialize = true
		}
		if recorded.JSONRPCMethod == "tools/call" && recorded.Authorization == "Bearer "+stepUpToken {
			sawStepUpToolCall = true
		}
	}
	if !sawInitialize {
		t.Fatal("step-up token did not trigger a replacement initialize handshake")
	}
	if !sawStepUpToolCall {
		t.Fatal("step-up call did not present the new token")
	}
	if servers := mgr.Servers(); len(servers) != 1 || servers[0].Status != "connected" || servers[0].Error != "" {
		t.Fatalf("Servers after step-up call = %+v, want connected with no error", servers)
	}
}

func TestManager_HTTPTerminal403ReplacesBeforeNextCall(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const accessToken = "terminal-http-403-access"
	oauth := newManagerOAuthServer(t)
	oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})
	requests := &managerRequestLog{}
	var toolCalls atomic.Int32
	var getCount atomic.Int32
	firstGETOpen := make(chan struct{})
	releaseFirstGET := make(chan struct{})
	var firstOpenOnce, releaseFirstOnce sync.Once
	releaseFirst := func() { releaseFirstOnce.Do(func() { close(releaseFirstGET) }) }
	t.Cleanup(releaseFirst)
	releaseStreams := make(chan struct{})
	var releaseStreamsOnce sync.Once
	closeStreams := func() { releaseStreamsOnce.Do(func() { close(releaseStreams) }) }
	t.Cleanup(closeStreams)
	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("terminal", "ran", func() {
		toolCalls.Add(1)
	}), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method := readManagerJSONRPCMethod(r)
			requests.record(r, method)
			token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if token != accessToken {
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			if r.Method == http.MethodGet {
				switch getCount.Add(1) {
				case 1:
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					flusher, _ := w.(http.Flusher)
					if flusher != nil {
						flusher.Flush()
					}
					firstOpenOnce.Do(func() { close(firstGETOpen) })
					select {
					case <-releaseFirstGET:
					case <-r.Context().Done():
						return
					}
					_, _ = io.WriteString(w, "retry: 1\n\n")
					if flusher != nil {
						flusher.Flush()
					}
					return
				case 2:
					managerAuthChallenge(w, http.StatusForbidden, oauth.prmURL(), "files:write")
					return
				default:
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					if flusher, ok := w.(http.Flusher); ok {
						flusher.Flush()
					}
					select {
					case <-r.Context().Done():
					case <-releaseStreams:
					}
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)
	store, auth := newManagerAuth(t, oauth.srv, srv)
	saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, accessToken, "terminal-http-refresh"))
	cfg := mcpconfig.ServerConfig{
		Name:  "terminal",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
	dial := func(context.Context) (mcpsdk.Transport, error) {
		transport, err := transportForConfigWithEnvAuth(cfg, os.Environ, auth)
		if err != nil {
			return nil, err
		}
		if streamable, ok := transport.(*mcpsdk.StreamableClientTransport); ok {
			// Bound the SDK standalone-SSE reconnect to one attempt so the
			// terminal 403 surfaces without production reconnect backoff.
			streamable.MaxRetries = 1
		}
		return transport, nil
	}
	now := time.Unix(2000, 0)
	mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{cfg},
		[]func(context.Context) (mcpsdk.Transport, error){dial},
		func() time.Time { return now }, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes = %+v", outcomes)
	}
	defer mgr.Close()
	defer releaseFirst()
	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools = %+v", regOutcomes)
	}
	select {
	case <-firstGETOpen:
	case <-time.After(5 * time.Second):
		t.Fatal("streamable standalone SSE stream never opened")
	}
	mgr.conns[0].mu.Lock()
	mgr.conns[0].backoffUntil = now.Add(reconnectBackoff)
	mgr.conns[0].mu.Unlock()
	releaseFirst()
	testwait.Until(t, "terminal streamable 403 to latch the connection", func() bool {
		c := &mgr.conns[0]
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.latched && c.needsReplacement
	})

	replacementStart := len(requests.snapshot())
	if out, err := managerDirectToolCall(ctx, t, reg, "terminal__echo"); err != nil || out != "ran" {
		t.Fatalf("call after terminal HTTP 403 = (%q, %v), want ran via same-token replacement", out, err)
	}
	if got := toolCalls.Load(); got != 1 {
		t.Fatalf("tool handler calls = %d, want 1", got)
	}
	var sawInitialize, sawToolCall bool
	for _, recorded := range requests.snapshot()[replacementStart:] {
		if recorded.JSONRPCMethod == "initialize" {
			sawInitialize = true
		}
		if recorded.JSONRPCMethod == "tools/call" && recorded.Authorization == "Bearer "+accessToken {
			sawToolCall = true
		}
	}
	if !sawInitialize {
		t.Fatal("terminal 403 did not replace the session before the next call")
	}
	if !sawToolCall {
		t.Fatal("replacement call did not use the still-valid token")
	}
	if servers := mgr.Servers(); len(servers) != 1 || servers[0].Status != "connected" || servers[0].Error != "" {
		t.Fatalf("Servers after terminal 403 replacement = %+v, want connected with no error", servers)
	}
	if out, err := managerDirectToolCall(ctx, t, reg, "terminal__echo"); err != nil || out != "ran" {
		t.Fatalf("second call after replacement = (%q, %v), want ran", out, err)
	}
	if got := toolCalls.Load(); got != 2 {
		t.Fatalf("tool handler calls after two successful calls = %d, want 2", got)
	}
}

func TestManager_ParallelToolCallsWaitOnSessionReplacement(t *testing.T) {
	t.Parallel()

	t.Run("parallel calls during credential replacement share one redial and both succeed", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const (
			initialToken = "parallel-initial-token"
			rotatedToken = "parallel-rotated-token"
		)
		oauth := newManagerOAuthServer(t)
		var acceptRotated atomic.Bool
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("par", "ran", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				want := initialToken
				if acceptRotated.Load() {
					want = rotatedToken
				}
				if r.Header.Get("Authorization") != "Bearer "+want {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, initialToken, "parallel-refresh"))

		cfg := mcpconfig.ServerConfig{
			Name:  "par",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		dial, dialCount, replacement := managerReplacementDial(t, cfg, auth)

		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg},
			[]func(context.Context) (mcpsdk.Transport, error){dial}, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer mgr.Close()
		defer replacement.releaseHold()
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v", regOutcomes)
		}
		echoTool := reg.Get("par__echo")
		if echoTool == nil {
			t.Fatal("par__echo not registered")
		}
		env := &agenttest.FakeEnv{WorkDir: t.TempDir()}

		// Rotate credentials so the next tool call triggers auth-driven replacement.
		acceptRotated.Store(true)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, rotatedToken, "parallel-refresh-2"))

		type callResult struct {
			out string
			err error
		}
		runCall := func(callCtx context.Context) callResult {
			value, err := echoTool.Exec(callCtx, env, map[string]any{})
			if err != nil {
				return callResult{err: err}
			}
			if sr, ok := value.(tool.StructuredResult); ok {
				return callResult{out: sr.Output}
			}
			return callResult{out: fmt.Sprint(value)}
		}

		firstCh := make(chan callResult, 1)
		go func() { firstCh <- runCall(ctx) }()
		replacement.wait(t, "first call did not enter replacement dial")

		// A caller with a short deadline aborts waiting without breaking the in-flight replacement.
		shortCtx, shortCancel := context.WithTimeout(ctx, 40*time.Millisecond)
		defer shortCancel()
		shortRes := runCall(shortCtx)
		if !errors.Is(shortRes.err, context.DeadlineExceeded) {
			t.Fatalf("canceled waiter err = %v, want context.DeadlineExceeded", shortRes.err)
		}

		secondWaiting := make(chan struct{})
		var waitOnce sync.Once
		mgr.conns[0].mu.Lock()
		mgr.conns[0].onWaitReplacement = func() { waitOnce.Do(func() { close(secondWaiting) }) }
		mgr.conns[0].mu.Unlock()

		secondCh := make(chan callResult, 1)
		go func() { secondCh <- runCall(ctx) }()
		select {
		case <-secondWaiting:
		case <-time.After(5 * time.Second):
			t.Fatal("second parallel call did not wait on in-flight replacement")
		}
		replacement.releaseHold()

		first := <-firstCh
		second := <-secondCh
		if first.err != nil || first.out != "ran" {
			t.Fatalf("first call = (%q, %v), want (ran, nil)", first.out, first.err)
		}
		if second.err != nil || second.out != "ran" {
			t.Fatalf("second parallel call = (%q, %v), want (ran, nil)", second.out, second.err)
		}
		if got := dialCount.Load(); got != 2 {
			t.Fatalf("dial count = %d, want 2 (initial + 1 shared replacement)", got)
		}
	})

	t.Run("parallel calls on latched SSE server share replacement without leaking prior insufficient_scope", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const accessToken = "parallel-sse-token"
		oauth := newManagerOAuthServer(t)
		srv := newManagerTestMCPTLSServer(t, "sse", newManagerEchoServer("parsse", "ran", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+accessToken {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, accessToken, "parallel-sse-refresh"))

		cfg := mcpconfig.ServerConfig{
			Name:  "parsse",
			Type:  "sse",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		dial, dialCount, replacement := managerReplacementDial(t, cfg, auth)
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg},
			[]func(context.Context) (mcpsdk.Transport, error){dial}, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer mgr.Close()
		defer replacement.releaseHold()
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v", regOutcomes)
		}
		echoTool := reg.Get("parsse__echo")
		env := &agenttest.FakeEnv{WorkDir: t.TempDir()}

		// Latch the SSE connection as after a 403 insufficient_scope on another tool.
		mgr.conns[0].mu.Lock()
		mgr.conns[0].latched = true
		mgr.conns[0].needsReplacement = true
		mgr.conns[0].lastErr = &mcpauth.AuthError{
			Kind:     mcpauth.ErrKindInsufficientScope,
			Issuer:   oauth.srv.URL,
			Resource: endpoint,
			Scopes:   []string{"files:admin"},
			Message:  "prior tool lacked admin scope",
		}
		mgr.conns[0].mu.Unlock()

		type callResult struct {
			out string
			err error
		}
		runCall := func() callResult {
			value, err := echoTool.Exec(ctx, env, map[string]any{})
			if err != nil {
				return callResult{err: err}
			}
			if sr, ok := value.(tool.StructuredResult); ok {
				return callResult{out: sr.Output}
			}
			return callResult{out: fmt.Sprint(value)}
		}

		firstCh := make(chan callResult, 1)
		go func() { firstCh <- runCall() }()
		replacement.wait(t, "first SSE call did not enter replacement dial")

		secondWaiting := make(chan struct{})
		var waitOnce sync.Once
		mgr.conns[0].mu.Lock()
		mgr.conns[0].onWaitReplacement = func() { waitOnce.Do(func() { close(secondWaiting) }) }
		mgr.conns[0].mu.Unlock()

		secondCh := make(chan callResult, 1)
		go func() { secondCh <- runCall() }()
		select {
		case <-secondWaiting:
		case <-time.After(5 * time.Second):
			t.Fatal("second SSE call did not wait on in-flight replacement")
		}
		replacement.releaseHold()

		first := <-firstCh
		second := <-secondCh
		if first.err != nil || first.out != "ran" {
			t.Fatalf("first SSE call = (%q, %v), want (ran, nil)", first.out, first.err)
		}
		if second.err != nil || second.out != "ran" {
			t.Fatalf("second SSE call = (%q, %v), want (ran, nil)", second.out, second.err)
		}
		if got := dialCount.Load(); got != 2 {
			t.Fatalf("SSE dial count = %d, want 2", got)
		}
	})
}

func TestManager_RetryFailedSkipsFingerprintHashOnHealthyServer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const accessToken = "healthy-fp-token"
	oauth := newManagerOAuthServer(t)
	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("healthy", "ran", nil), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+accessToken {
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)
	store, auth := newManagerAuth(t, oauth.srv, srv)
	saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, accessToken, "healthy-fp-refresh"))

	cfg := mcpconfig.ServerConfig{
		Name:  "healthy",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes = %+v", outcomes)
	}
	defer mgr.Close()
	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools = %+v", regOutcomes)
	}

	var fpCalls atomic.Int32
	orig := mgr.conns[0].fingerprint
	mgr.conns[0].fingerprint = func() string {
		fpCalls.Add(1)
		return orig()
	}

	for range 3 {
		recovered, retryOutcomes := mgr.RetryFailed(ctx, reg)
		if len(recovered) != 0 || len(retryOutcomes) != 0 {
			t.Fatalf("RetryFailed on healthy server = (%+v, %+v), want empty", recovered, retryOutcomes)
		}
	}
	if got := fpCalls.Load(); got != 0 {
		t.Fatalf("RetryFailed hashed credential fingerprint %d times for a healthy connected server, want 0", got)
	}
}

func TestManager_RetryFailedFingerprintChangeBypassesBackoffAfterTransientFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	fp := "fp-1"
	var dialCalls atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		dialCalls.Add(1)
		return nil, errors.New("transient failure")
	}
	now := time.Unix(1000, 0)
	mgr := &Manager{
		client: mcpsdk.NewClient(&mcpsdk.Implementation{Name: "evener", Version: "v1"}, nil),
		conns: []conn{{
			name:            "svc",
			cfg:             mcpconfig.ServerConfig{Name: "svc", Type: "stdio"},
			dial:            dial,
			status:          "needs_auth",
			connectFailed:   true,
			authFingerprint: fp,
			fingerprint:     func() string { return fp },
			now:             func() time.Time { return now },
		}},
	}
	reg := tool.NewRegistry()

	fp = "fp-2"
	if recovered, outs := mgr.RetryFailed(ctx, reg); len(recovered) != 0 || len(outs) != 1 || outs[0].Stage != "connect" {
		t.Fatalf("RetryFailed after sign-in = (%+v, %+v), want one connect outcome", recovered, outs)
	}
	if got := dialCalls.Load(); got != 1 {
		t.Fatalf("dials after sign-in = %d, want 1", got)
	}
	if recovered, outs := mgr.RetryFailed(ctx, reg); len(recovered) != 0 || len(outs) != 0 {
		t.Fatalf("RetryFailed inside backoff with unchanged fingerprint = (%+v, %+v), want no attempt", recovered, outs)
	}
	if got := dialCalls.Load(); got != 1 {
		t.Fatalf("unchanged-fingerprint retry dialed: %d calls, want 1", got)
	}

	fp = "fp-3"
	if recovered, outs := mgr.RetryFailed(ctx, reg); len(recovered) != 0 || len(outs) != 1 || outs[0].Stage != "connect" {
		t.Fatalf("RetryFailed after second sign-in = (%+v, %+v), want one connect outcome", recovered, outs)
	}
	if got := dialCalls.Load(); got != 2 {
		t.Fatalf("dials after second sign-in = %d, want 2 (backoff bypassed once)", got)
	}
	if recovered, outs := mgr.RetryFailed(ctx, reg); len(recovered) != 0 || len(outs) != 0 {
		t.Fatalf("RetryFailed after bypass attempt = (%+v, %+v), want backoff honored", recovered, outs)
	}
	if got := dialCalls.Load(); got != 2 {
		t.Fatalf("same-fingerprint retry after bypass dialed: %d calls, want 2", got)
	}
}

func TestManager_CloseAbortsAndJoinsActiveReconnectFlight(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var calls atomic.Int32
	dialStarted := make(chan struct{})
	dialCanceled := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	dial := func(dialCtx context.Context) (mcpsdk.Transport, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("first connect down")
		}
		close(dialStarted)
		<-dialCtx.Done()
		close(dialCanceled)
		<-release
		return nil, dialCtx.Err()
	}
	now := time.Unix(1000, 0)
	mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{{Name: "s", Type: "stdio"}},
		[]func(context.Context) (mcpsdk.Transport, error){dial},
		func() time.Time { return now })
	if len(outcomes) != 1 {
		t.Fatalf("NewManager outcomes = %+v, want one connect failure", outcomes)
	}
	reg := tool.NewRegistry()
	retryDone := make(chan struct{})
	go func() {
		defer close(retryDone)
		mgr.RetryFailed(ctx, reg)
	}()
	select {
	case <-dialStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("reconnect dial never started")
	}

	closeDone := make(chan struct{})
	go func() {
		mgr.Close()
		close(closeDone)
	}()
	select {
	case <-dialCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("Manager.Close did not abort the active reconnect dial")
	}
	select {
	case <-closeDone:
		t.Fatal("Manager.Close returned before the active reconnect flight finished")
	default:
	}
	unblock()
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Manager.Close did not finish after the dial returned")
	}
	select {
	case <-retryDone:
	case <-time.After(5 * time.Second):
		t.Fatal("RetryFailed did not finish after Manager.Close aborted its flight")
	}
}

func TestStartConnectionLifetime_ClassifiesSetupFailureSynchronously(t *testing.T) {
	t.Parallel()
	t.Run("pre-canceled setup context", func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		cancel()
		lifetime, _, stopSetup := startConnectionLifetime(parent)
		defer stopSetup()
		if !errors.Is(lifetime.Err(), context.Canceled) {
			t.Fatalf("lifetime.Err() = %v, want context.Canceled before return", lifetime.Err())
		}
	})
	t.Run("expired setup deadline", func(t *testing.T) {
		parent, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		lifetime, _, stopSetup := startConnectionLifetime(parent)
		defer stopSetup()
		if !errors.Is(lifetime.Err(), context.DeadlineExceeded) {
			t.Fatalf("lifetime.Err() = %v, want context.DeadlineExceeded", lifetime.Err())
		}
	})
}

func TestConnSwapClearsAuthFingerprintWhenLifetimeFingerprintEmpty(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	c := &conn{
		status:          "needs_auth",
		authFingerprint: "stale-fingerprint",
		fingerprint:     func() string { return "" },
		now:             func() time.Time { return now },
	}
	old, committed := c.swap(nil, connectionLifetime{fingerprint: ""})
	if !committed || old != nil {
		t.Fatalf("swap = (%v, %v), want (nil, true)", old, committed)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.authFingerprint != "" {
		t.Fatalf("authFingerprint = %q, want empty after swap with empty lifetime fingerprint", c.authFingerprint)
	}
}

package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/llm"
)

const sessionAuthClientID = "session-mcp-auth-client"

type sessionAuthGate struct {
	mu    sync.RWMutex
	token string
}

func (g *sessionAuthGate) set(token string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.token = token
}

func (g *sessionAuthGate) allows(request *http.Request) bool {
	g.mu.RLock()
	token := g.token
	g.mu.RUnlock()
	return token != "" && request.Header.Get("Authorization") == "Bearer "+token
}

type sessionAuthOAuthServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	routes map[string]http.HandlerFunc
}

func newSessionAuthOAuthServer(t *testing.T) *sessionAuthOAuthServer {
	t.Helper()
	server := &sessionAuthOAuthServer{routes: make(map[string]http.HandlerFunc)}
	server.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		server.mu.Lock()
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

func (s *sessionAuthOAuthServer) handle(path string, handler http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routes[path] = handler
}

func (s *sessionAuthOAuthServer) prmURL() string {
	return s.srv.URL + "/prm"
}

func (s *sessionAuthOAuthServer) serveMetadata(endpoint string) {
	s.handle("/prm", func(w http.ResponseWriter, _ *http.Request) {
		writeSessionAuthJSON(w, http.StatusOK, map[string]any{
			"resource":              endpoint,
			"authorization_servers": []string{s.srv.URL},
			"scopes_supported":      []string{"files:read", "files:write"},
		})
	})
	s.handle("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		writeSessionAuthJSON(w, http.StatusOK, map[string]any{
			"issuer":                           s.srv.URL,
			"authorization_endpoint":           s.srv.URL + "/authorize",
			"token_endpoint":                   s.srv.URL + "/token",
			"registration_endpoint":            s.srv.URL + "/register",
			"code_challenge_methods_supported": []string{"S256"},
		})
	})
}

func writeSessionAuthJSON(w http.ResponseWriter, status int, value any) {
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

func writeSessionAuthChallenge(w http.ResponseWriter, status int, metadataURL, scope string) {
	w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+metadataURL+`", scope="`+scope+`"`)
	w.WriteHeader(status)
}

func newSessionAuthMCPTLSServer(t *testing.T, kind string, server *mcpsdk.Server, wrap func(http.Handler) http.Handler) *httptest.Server {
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

func newSessionAuthEchoServer(name, reply string) *mcpsdk.Server {
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: name, Version: "v1"}, nil)
	server.AddTool(&mcpsdk.Tool{
		Name:        "echo",
		Description: "session test echo tool",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
	}, func(context.Context, *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		return &mcpsdk.CallToolResult{
			Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: reply}},
		}, nil
	})
	return server
}

func newSessionAuthTLSClient(t *testing.T, servers ...*httptest.Server) *http.Client {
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

func sessionAuthCanonicalEndpoint(t *testing.T, raw string) string {
	t.Helper()
	endpoint, err := mcpauth.CanonicalEndpoint(raw)
	if err != nil {
		t.Fatalf("CanonicalEndpoint(%q): %v", raw, err)
	}
	return endpoint
}

func sessionAuthSaveToken(t *testing.T, store *mcpauth.Store, issuer, endpoint, accessToken string) {
	t.Helper()
	record := mcpauth.TokenRecord{
		Version:                 1,
		Issuer:                  issuer,
		Endpoint:                endpoint,
		Resource:                endpoint,
		TokenEndpoint:           issuer + "/token",
		TokenEndpointAuthMethod: "none",
		RevocationAuthMethod:    "none",
		ClientID:                sessionAuthClientID,
		ClientSource:            mcpauth.ClientSourceConfig,
		RedirectURI:             mcpauth.DefaultRedirectURI,
		RequestedScopes:         []string{"files:read"},
		GrantedScopes:           []string{"files:read"},
		SignInGeneration:        1,
		AccessToken:             accessToken,
		RefreshToken:            "session-auth-refresh",
		TokenType:               "Bearer",
		State:                   mcpauth.TokenStateOK,
	}
	lock, err := store.AcquireTokenLock(context.Background(), issuer, endpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock: %v", err)
	}
	defer lock.Unlock()
	if err := lock.Save(record); err != nil {
		t.Fatalf("Save token record: %v", err)
	}
}

func TestSessionNeedsAuthToolsStayInHybridPartition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const needsAccess = "session-needs-access"

	oauth := newSessionAuthOAuthServer(t)
	oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeSessionAuthJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})
	needsGate := &sessionAuthGate{}
	needsGate.set(needsAccess)
	needsSrv := newSessionAuthMCPTLSServer(t, "http", newSessionAuthEchoServer("needs", "needs-ok"), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !needsGate.allows(r) {
				writeSessionAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	needsEndpoint := sessionAuthCanonicalEndpoint(t, needsSrv.URL)
	oauth.serveMetadata(needsEndpoint)

	var lateFailing atomic.Bool
	lateFailing.Store(true)
	lateSrv := newSessionAuthMCPTLSServer(t, "http", newSessionAuthEchoServer("late", "late-ok"), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if lateFailing.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			next.ServeHTTP(w, r)
		})
	})

	client := newSessionAuthTLSClient(t, oauth.srv, needsSrv, lateSrv)
	store, err := mcpauth.OpenStore(filepath.Join(t.TempDir(), "mcp-oauth"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	auth := mcpauth.NewAuthenticator(store, client)
	sessionAuthSaveToken(t, store, oauth.srv.URL, needsEndpoint, needsAccess)

	configs := []mcpconfig.ServerConfig{
		{Name: "needs", Type: "http", URL: needsSrv.URL, OAuth: &mcpauth.Config{ClientID: sessionAuthClientID}},
		{Name: "late", Type: "http", URL: lateSrv.URL, Headers: map[string]string{"Authorization": "Bearer session-late-static"}},
	}
	mgr, outcomes := mcp.NewManager(ctx, configs, nil, mcp.WithMCPAuth(auth))
	if len(outcomes) != 1 || outcomes[0].Name != "late" || outcomes[0].Stage != "connect" {
		t.Fatalf("NewManager outcomes = %+v, want one connect-stage failure for late", outcomes)
	}
	t.Cleanup(mgr.Close)

	dir := t.TempDir()
	initGitRepo(t, dir)
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)), withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeHybrid,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	if regOutcomes := mgr.RegisterTools(sess.reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools = %+v", regOutcomes)
	}
	sess.mu.Lock()
	sess.mcpMgr = mgr
	sess.mcpTools = mgr.ToolDefinitions()
	sess.rebuildToolDefsCache()
	sess.mu.Unlock()

	needsGate.set("revoked-by-server")
	needsTool := sess.reg.Get("needs__echo")
	if needsTool == nil {
		t.Fatal("needs__echo was not registered after initial connect")
	}
	if _, err := needsTool.Exec(ctx, &agenttest.FakeEnv{WorkDir: t.TempDir()}, map[string]any{}); err == nil {
		t.Fatal("needs__echo call succeeded after revocation, want typed auth error")
	} else if _, ok := errors.AsType[*mcpauth.AuthError](err); !ok {
		t.Fatalf("needs__echo error = %v, want *mcpauth.AuthError", err)
	}

	lateFailing.Store(false)
	sess.retryFailedMCP(ctx)
	if sess.reg.Get("late__echo") == nil {
		t.Fatal("late__echo was not registered after recovery")
	}

	sess.mu.Lock()
	mcpTools := slices.Clone(sess.mcpTools)
	sess.mu.Unlock()
	mcpToolNames := make(map[string]bool, len(mcpTools))
	for _, td := range mcpTools {
		mcpToolNames[td.Name] = true
	}
	if !mcpToolNames["needs__echo"] {
		t.Fatalf("s.mcpTools after recovery missing needs_auth tool needs__echo: %v", sessionAuthToolNames(mcpTools))
	}
	if !mcpToolNames["late__echo"] {
		t.Fatalf("s.mcpTools after recovery missing recovered tool late__echo: %v", sessionAuthToolNames(mcpTools))
	}

	direct := make(map[string]bool)
	for _, td := range sess.ToolDefinitions() {
		direct[td.Name] = true
	}
	if direct["needs__echo"] {
		t.Fatal("needs_auth MCP tool leaked into direct Hybrid tool definitions instead of staying in run_code")
	}
	if direct["late__echo"] {
		t.Fatal("recovered MCP tool leaked into direct Hybrid tool definitions instead of staying in run_code")
	}
	if !direct["run_code"] {
		t.Fatal("Hybrid session definitions missing run_code")
	}
	if _, ok := sess.buildCodeCatalog().Resolve("needs__echo"); !ok {
		t.Fatal("needs__echo is missing from the Hybrid run_code catalog")
	}
}

func sessionAuthToolNames(defs []llm.ToolDefinition) []string {
	names := make([]string, len(defs))
	for i, td := range defs {
		names[i] = td.Name
	}
	return names
}

func TestSessionInitMCPRegistersProtectedServerFromSavedCredential(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const accessToken = "session-init-driven-access"

	oauth := newSessionAuthOAuthServer(t)
	oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeSessionAuthJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})
	gate := &sessionAuthGate{}
	gate.set(accessToken)
	srv := newSessionAuthMCPTLSServer(t, "http", newSessionAuthEchoServer("protected", "protected-ok"), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !gate.allows(r) {
				writeSessionAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	endpoint := sessionAuthCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)

	storeRoot := filepath.Join(t.TempDir(), "mcp-oauth")
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	sessionAuthSaveToken(t, store, oauth.srv.URL, endpoint, accessToken)

	mcpConfig := map[string]any{
		"mcpServers": map[string]any{
			"protected": map[string]any{
				"type":  "http",
				"url":   srv.URL,
				"oauth": map[string]any{"clientId": sessionAuthClientID},
			},
		},
	}
	configData, err := json.Marshal(mcpConfig)
	if err != nil {
		t.Fatalf("marshal MCP config: %v", err)
	}
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	if err := os.WriteFile(configPath, configData, 0o600); err != nil {
		t.Fatalf("write MCP config: %v", err)
	}

	client := newSessionAuthTLSClient(t, oauth.srv, srv)
	dir := t.TempDir()
	initGitRepo(t, dir)
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))
	sess.httpClient = client
	sess.cfg.MCPConfigFiles = []string{configPath}
	sess.cfg.MCPOAuthStoreRoot = storeRoot
	if err := sess.initMCP(); err != nil {
		t.Fatalf("initMCP: %v", err)
	}
	if sess.mcpMgr == nil {
		t.Fatal("mcpMgr is nil after initMCP with a protected configured server")
	}
	if !slices.Contains(sessionAuthToolNames(sess.mcpTools), "protected__echo") {
		t.Fatalf("mcpTools missing protected__echo; got %v", sessionAuthToolNames(sess.mcpTools))
	}
	if sess.reg.Get("protected__echo") == nil {
		t.Fatal("protected__echo was not registered during startup")
	}
	res := sess.reg.ExecuteCall(ctx, sess.env, llm.ToolCallData{
		ID:        "call_protected",
		Name:      "protected__echo",
		Arguments: json.RawMessage(`{}`),
	})
	if res.IsError {
		t.Fatalf("protected__echo call errored: %s", res.Output)
	}
	if res.Output != "protected-ok" {
		t.Fatalf("protected__echo output = %q, want %q", res.Output, "protected-ok")
	}
}

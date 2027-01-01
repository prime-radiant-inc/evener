package agent

import (
	"context"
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
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/oauthservertest"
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

// protectedSessionAuthServer is a local OAuth-protected MCP server with a
// saved access token in its session store.
type protectedSessionAuthServer struct {
	oauth     *sessionAuthOAuthServer
	gate      *sessionAuthGate
	srv       *httptest.Server
	store     *mcpauth.Store
	storeRoot string
}

func newProtectedSessionAuthServer(t *testing.T, name, reply, accessToken string) *protectedSessionAuthServer {
	t.Helper()
	oauth := newSessionAuthOAuthServer(t)
	oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeSessionAuthJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})
	gate := &sessionAuthGate{}
	gate.set(accessToken)
	srv := newSessionAuthMCPTLSServer(t, "http", newSessionAuthEchoServer(name, reply), func(next http.Handler) http.Handler {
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
	return &protectedSessionAuthServer{oauth: oauth, gate: gate, srv: srv, store: store, storeRoot: storeRoot}
}

// newRestoredSandboxTestEnv creates the local execution environment used by
// the restored sandbox masking checks and registers its cleanup in test order.
func newRestoredSandboxTestEnv(t *testing.T) *execenv.LocalExecutionEnvironment {
	t.Helper()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() {
		env.Cleanup()
		env.DisposeSandboxScratch()
	})
	return env
}

// sessionMCPOAuthSandboxFacts returns unconfirmed bwrap host facts that carry
// envRoot as an additional session credential directory when envRoot is set.
func sessionMCPOAuthSandboxFacts(t *testing.T, envRoot string) sandbox.HostFacts {
	t.Helper()
	facts := sbxUnconfirmedBwrapFacts(t.TempDir())
	if envRoot != "" {
		facts.AddSessionCredentialDirs(envRoot, "")
	}
	return facts
}

// restoredMCPOAuthSandboxConfig builds a restored session config whose sandbox
// must mask MCPOAuthStoreRoot.
func restoredMCPOAuthSandboxConfig(root string, facts sandbox.HostFacts) SessionConfig {
	net := true
	return SessionConfig{
		Sandbox:           sandbox.ModeWorkspaceWrite.String(),
		SandboxNet:        &net,
		MCPOAuthStoreRoot: root,
		testOnly:          testConfig{sandboxProber: sandboxtest.FakeProber{Facts: facts}},
	}
}

func TestSessionNeedsAuthToolsStayInHybridPartition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const needsAccess = "session-needs-access"

	needs := newProtectedSessionAuthServer(t, "needs", "needs-ok", needsAccess)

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

	client := oauthservertest.NewTLSClient(t, needs.oauth.srv, needs.srv, lateSrv)
	auth := mcpauth.NewAuthenticator(needs.store, client)

	configs := []mcpconfig.ServerConfig{
		{Name: "needs", Type: "http", URL: needs.srv.URL, OAuth: &mcpauth.Config{ClientID: sessionAuthClientID}},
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

	needs.gate.set("revoked-by-server")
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
	if _, ok := sess.codeMode.BuildCatalog().Resolve("needs__echo"); !ok {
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

	protected := newProtectedSessionAuthServer(t, "protected", "protected-ok", accessToken)

	mcpConfig := map[string]any{
		"mcpServers": map[string]any{
			"protected": map[string]any{
				"type":  "http",
				"url":   protected.srv.URL,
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

	client := oauthservertest.NewTLSClient(t, protected.oauth.srv, protected.srv)
	dir := t.TempDir()
	initGitRepo(t, dir)
	sess := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))
	sess.httpClient = client
	sess.cfg.MCPConfigFiles = []string{configPath}
	sess.cfg.MCPOAuthStoreRoot = protected.storeRoot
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

// A restored session keeps the snapshot's record of who named each MCP config file.
// Without a record, a file in the project is the project's. Either way, a file the
// user names for the restoring launch is theirs.
func TestRestoreKeepsProjectNamedMCPFilesUnderReview(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	for _, tc := range []struct {
		name                         string
		unrecorded, recordedEmpty    bool
		projects, launchProjects     bool
		outside, userNames, approved bool
		started                      bool
	}{
		{name: "recorded as the project's", projects: true},
		{name: "recorded as the project's and approved", projects: true, approved: true, started: true},
		{name: "recorded as the project's and named by the user now", projects: true, userNames: true, started: true},
		{name: "recorded as the user's", started: true},
		{name: "recorded empty in project and classified as project's now", recordedEmpty: true, launchProjects: true, started: true},
		{name: "recorded empty in older snapshot and classified as project's now", outside: true, recordedEmpty: true, launchProjects: true},
		{name: "recorded empty in older snapshot, classified as project's now, and approved", outside: true, recordedEmpty: true, launchProjects: true, approved: true, started: true},
		{name: "recorded empty in older snapshot, classified as project's and user-named now", outside: true, recordedEmpty: true, launchProjects: true, userNames: true, started: true},
		{name: "unrecorded in the project", unrecorded: true},
		{name: "unrecorded in the project and approved", unrecorded: true, approved: true, started: true},
		{name: "unrecorded in the project and named by the user now", unrecorded: true, userNames: true, started: true},
		{name: "unrecorded outside the project", unrecorded: true, outside: true, started: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			file, mark := filepath.Join(dir, "tools.json"), filepath.Join(dir, "started")
			if tc.outside {
				file = filepath.Join(t.TempDir(), "tools.json")
			}
			if err := os.WriteFile(file, []byte(`{"mcpServers":{"named":{"command":"/bin/sh","args":["-c","touch '`+mark+`'"]}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := SessionConfig{MCPConfigFiles: []string{file}}
			restoreCfg := RestoreSessionConfig{
				ApproveProjectMCP: func(string, []byte) bool { return tc.approved },
				testOnly:          testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}
			if tc.projects {
				cfg.ProjectMCPConfigFiles = []string{file}
			}
			if tc.userNames {
				restoreCfg.UserMCPConfigFiles = []string{file}
			}
			if tc.launchProjects {
				restoreCfg.ProjectMCPConfigFiles = []string{file}
			}
			saved, err := json.Marshal(schema.SessionMeta{ID: "project-mcp-resume", ProfileID: "openai", Model: "gpt-5.2", Config: cfg.toSnapshot()})
			if err != nil {
				t.Fatal(err)
			}
			var meta schema.SessionMeta
			if err := json.Unmarshal(saved, &meta); err != nil {
				t.Fatal(err)
			}
			meta.Config = meta.Config.Clone()
			if tc.unrecorded {
				meta.Config.ProjectMCPConfigFiles = nil
			} else if tc.recordedEmpty {
				meta.Config.ProjectMCPConfigFiles = []string{}
			}
			restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, restoreCfg)
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			if _, err := os.Stat(mark); (err == nil) != tc.started {
				t.Fatalf("server started = %v, want %v", err == nil, tc.started)
			}
			if restored.cfg.toSnapshot().ProjectMCPConfigFiles == nil {
				t.Fatal("the restored session's snapshot does not record who named its files")
			}
		})
	}
}

func TestRestoreSessionAppliesMCPOAuthStoreRootFromRestorer(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	persisted := SessionConfig{MCPOAuthStoreRoot: "/snapshot/mcp-oauth"}.toSnapshot()
	root := filepath.Join(t.TempDir(), "restorer", "mcp-oauth")
	meta := schema.SessionMeta{ID: "mcp-oauth-restore", ProfileID: "openai", Model: "gpt-5.2", Config: persisted}
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		MCPOAuthStoreRoot: root,
		testOnly:          testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if got := restored.cfg.MCPOAuthStoreRoot; got != root {
		t.Fatalf("restored MCPOAuthStoreRoot = %q, want the restorer's %q", got, root)
	}
}

func TestMCPOAuthAuthenticatorUsesSessionStoreRoot(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	envRoot := filepath.Join(t.TempDir(), "carried", "mcp-oauth")
	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", envRoot)
	root := filepath.Join(t.TempDir(), "session", "mcp-oauth")

	sess := &Session{cfg: SessionConfig{MCPOAuthStoreRoot: root}}
	auth, err := sess.mcpOAuthAuthenticator()
	if err != nil {
		t.Fatalf("mcpOAuthAuthenticator: %v", err)
	}
	if auth == nil {
		t.Fatal("mcpOAuthAuthenticator returned nil authenticator")
	}
	for _, sub := range []string{"tokens", "clients", "challenges", "locks"} {
		if _, err := os.Stat(filepath.Join(root, sub)); err != nil {
			t.Fatalf("mcpOAuthAuthenticator did not open the configured store at %q: %v", root, err)
		}
	}
	for _, other := range []string{envRoot, filepath.Join(stateHome, "evener", "mcp-oauth")} {
		if _, err := os.Stat(filepath.Join(other, "tokens")); !os.IsNotExist(err) {
			t.Fatalf("mcpOAuthAuthenticator opened fallback store %q instead of the session root: %v", other, err)
		}
	}
}

func TestSessionMCPOAuthHTTPClientBoundsDiscoveryTimeout(t *testing.T) {
	t.Parallel()
	injected := &http.Client{Timeout: 5 * time.Second}
	sess := &Session{httpClient: injected}
	client := sess.mcpOAuthHTTPClient()
	if client.Timeout != mcpOAuthDiscoveryTimeout {
		t.Fatalf("mcpOAuthHTTPClient Timeout = %v, want %v", client.Timeout, mcpOAuthDiscoveryTimeout)
	}
	if injected.Timeout != 5*time.Second {
		t.Fatalf("mcpOAuthHTTPClient mutated injected client Timeout to %v", injected.Timeout)
	}
}

func TestDelegateRestoreIdleCarriesMCPOAuthStoreRoot(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	liveRoot := filepath.Join(t.TempDir(), "live", "mcp-oauth")
	root.cfg.MCPOAuthStoreRoot = liveRoot
	root.cfg.RendezvousDir = filepath.Join(t.TempDir(), "rendezvous")

	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"))
	}()
	sub, _, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	defer sub.sess.discardRestoredCandidate()
	if got := sub.sess.cfg.MCPOAuthStoreRoot; got != liveRoot {
		t.Fatalf("restored delegate MCPOAuthStoreRoot = %q, want the live parent's %q", got, liveRoot)
	}
	if got, want := sub.sess.cfg.RendezvousDir, root.cfg.RendezvousDir; got != want {
		t.Fatalf("restored delegate RendezvousDir = %q, want the live parent's %q", got, want)
	}
}

func TestProvisionRestoredSandboxMasksSessionMCPOAuthStoreRoot(t *testing.T) {
	t.Parallel()
	env := newRestoredSandboxTestEnv(t)
	root := filepath.Join(t.TempDir(), "session", "mcp-oauth")
	facts := sessionMCPOAuthSandboxFacts(t, "")
	cfg := restoredMCPOAuthSandboxConfig(root, facts)
	if _, err := provisionRestoredSandbox(cfg, env); err != nil {
		t.Fatalf("provisionRestoredSandbox: %v", err)
	}
	if env.Sandbox == nil || !env.Sandbox.Enforced() {
		t.Fatalf("restored sandbox not enforced: %+v", env.Sandbox)
	}
	record := filepath.Join(root, "tokens", "credential.json")
	if env.Sandbox.FileToolCanRead(record) || !env.Sandbox.Masks(record) || !env.Sandbox.MasksWrite(record) {
		t.Fatalf("restored sandbox does not mask session MCP OAuth store %q: read=%v masks=%v writeMasked=%v masked=%v",
			root, env.Sandbox.FileToolCanRead(record), env.Sandbox.Masks(record), env.Sandbox.MasksWrite(record), env.Sandbox.MaskedPaths)
	}
}

func TestSandboxHostFactsMasksSessionCredentialDirsAlongsideEnvPath(t *testing.T) {
	t.Parallel()
	envRoot := filepath.Join(t.TempDir(), "env", "mcp-oauth")
	sessionRoot := filepath.Join(t.TempDir(), "session", "mcp-oauth")
	runDir := filepath.Join(t.TempDir(), "rendezvous")
	facts := sessionMCPOAuthSandboxFacts(t, envRoot)
	sess := &Session{cfg: SessionConfig{
		MCPOAuthStoreRoot: sessionRoot,
		RendezvousDir:     runDir,
		testOnly:          testConfig{sandboxProber: sandboxtest.FakeProber{Facts: facts}},
	}}
	net := true
	rp, err := sandbox.ResolveNamed(sandbox.ModeWorkspaceWrite.String(), &net, sess.sandboxHostFactsForEnv(nil), t.TempDir(), nil)
	if err != nil {
		t.Fatalf("ResolveNamed: %v", err)
	}
	for _, dir := range []string{envRoot, sessionRoot, runDir} {
		record := filepath.Join(dir, "tokens", "credential.json")
		if rp.FileToolCanRead(record) || !rp.Masks(record) || !rp.MasksWrite(record) {
			t.Fatalf("sandboxHostFacts failed to mask %q alongside env/session root: read=%v masks=%v writeMasked=%v masked=%v",
				dir, rp.FileToolCanRead(record), rp.Masks(record), rp.MasksWrite(record), rp.MaskedPaths)
		}
	}
}

func TestProvisionRestoredSandboxMasksSessionMCPOAuthStoreRootAlongsideEnvPath(t *testing.T) {
	t.Parallel()
	env := newRestoredSandboxTestEnv(t)
	envRoot := filepath.Join(t.TempDir(), "env", "mcp-oauth")
	sessionRoot := filepath.Join(t.TempDir(), "session", "mcp-oauth")
	facts := sessionMCPOAuthSandboxFacts(t, envRoot)
	cfg := restoredMCPOAuthSandboxConfig(sessionRoot, facts)
	if _, err := provisionRestoredSandbox(cfg, env); err != nil {
		t.Fatalf("provisionRestoredSandbox: %v", err)
	}
	for _, dir := range []string{envRoot, sessionRoot} {
		record := filepath.Join(dir, "tokens", "credential.json")
		if env.Sandbox == nil || env.Sandbox.FileToolCanRead(record) || !env.Sandbox.Masks(record) || !env.Sandbox.MasksWrite(record) {
			t.Fatalf("restored sandbox failed to mask %q alongside env/session root: sandbox=%+v", dir, env.Sandbox)
		}
	}
}

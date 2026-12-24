package hub

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/testperm"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/internal/testwait"
)

// hubOAuthRequest is one request received by a hubOAuthTestServer.
type hubOAuthRequest struct {
	Method   string
	Path     string
	RawQuery string
	Header   http.Header
	Body     []byte
}

// hubOAuthServerOptions configures a local TLS OAuth authorization server
// whose MCP endpoint speaks the real MCP streamable HTTP transport.
type hubOAuthServerOptions struct {
	// allowToken, when non-empty, gates the MCP endpoint on this bearer token.
	allowToken string
	// challengeScope adds a scope parameter to the 401 challenge.
	challengeScope string
	// customPRMPath serves protected-resource metadata only at this path
	// instead of the path-rooted well-known URL.
	customPRMPath string
	// prmScopes is the PRM scopes_supported list.
	prmScopes []string
	// tokenStatus and tokenBody script the token endpoint response.
	tokenStatus int
	tokenBody   string
	tokenScope  string
	// registrationEndpoint advertises dynamic client registration.
	registrationEndpoint bool
	// issuerParameterUnsupported omits RFC 9207 issuer identification.
	issuerParameterUnsupported bool
	// revocationStatus and revocationBody script the revocation endpoint.
	revocationStatus int
	revocationBody   string
	// rejectStatus, when non-zero, refuses every MCP request with this status.
	// insufficientScope adds an insufficient_scope Bearer challenge to it.
	rejectStatus      int
	insufficientScope bool
}

// hubOAuthTestServer is a local TLS server hosting MCP streamable HTTP plus
// OAuth protected-resource, authorization-server, token, and revocation
// routes. Every request is recorded for assertions.
type hubOAuthTestServer struct {
	t        *testing.T
	srv      *httptest.Server
	URL      string
	Endpoint string
	Issuer   string
	opts     hubOAuthServerOptions
	mcp      http.Handler

	mu       sync.Mutex
	requests []hubOAuthRequest
}

func startHubOAuthTestServer(t *testing.T, opts hubOAuthServerOptions) *hubOAuthTestServer {
	t.Helper()
	mcpServer := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "hub-oauth-test-mcp", Version: "v1"}, nil)
	s := &hubOAuthTestServer{
		t:    t,
		opts: opts,
		mcp: mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server {
			return mcpServer
		}, &mcpsdk.StreamableHTTPOptions{JSONResponse: true}),
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(s.handle))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	s.srv = srv
	s.URL = srv.URL
	s.Endpoint = srv.URL + "/mcp"
	s.Issuer = srv.URL
	t.Cleanup(srv.Close)
	return s
}

func (s *hubOAuthTestServer) prmPath() string {
	if s.opts.customPRMPath != "" {
		return s.opts.customPRMPath
	}
	return "/.well-known/oauth-protected-resource/mcp"
}

func (s *hubOAuthTestServer) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	s.mu.Lock()
	s.requests = append(s.requests, hubOAuthRequest{
		Method:   r.Method,
		Path:     r.URL.Path,
		RawQuery: r.URL.RawQuery,
		Header:   r.Header.Clone(),
		Body:     body,
	})
	s.mu.Unlock()

	switch {
	case r.URL.Path == "/mcp":
		if s.opts.rejectStatus != 0 {
			if s.opts.insufficientScope {
				w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="`+s.opts.challengeScope+`"`)
			}
			w.WriteHeader(s.opts.rejectStatus)
			return
		}
		if s.opts.allowToken != "" && r.Header.Get("Authorization") != "Bearer "+s.opts.allowToken {
			challenge := `Bearer resource_metadata="` + s.URL + s.prmPath() + `"`
			if s.opts.challengeScope != "" {
				challenge += `, scope="` + s.opts.challengeScope + `"`
			}
			w.Header().Set("WWW-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		s.mcp.ServeHTTP(w, r)
	case r.URL.Path == s.prmPath():
		writeHubJSON(w, http.StatusOK, map[string]any{
			"resource":              s.Endpoint,
			"authorization_servers": []string{s.URL},
			"scopes_supported":      s.opts.prmScopes,
		})
	case r.URL.Path == "/.well-known/oauth-authorization-server":
		meta := map[string]any{
			"issuer":                           s.URL,
			"authorization_endpoint":           s.URL + "/authorize",
			"token_endpoint":                   s.URL + "/token",
			"revocation_endpoint":              s.URL + "/revoke",
			"code_challenge_methods_supported": []string{"S256"},
			"authorization_response_iss_parameter_supported": !s.opts.issuerParameterUnsupported,
			"token_endpoint_auth_methods_supported":          []string{"none", "client_secret_basic", "client_secret_post"},
			"revocation_endpoint_auth_methods_supported":     []string{"none", "client_secret_basic", "client_secret_post"},
		}
		if s.opts.registrationEndpoint {
			meta["registration_endpoint"] = s.URL + "/register"
		}
		writeHubJSON(w, http.StatusOK, meta)
	case r.URL.Path == "/token":
		status := s.opts.tokenStatus
		if status == 0 {
			status = http.StatusOK
		}
		if s.opts.tokenBody != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, s.opts.tokenBody)
			return
		}
		payload := map[string]any{
			"access_token":  "issued-access-token-value",
			"token_type":    "Bearer",
			"expires_in":    3600,
			"refresh_token": "issued-refresh-token-value",
		}
		if s.opts.tokenScope != "" {
			payload["scope"] = s.opts.tokenScope
		}
		writeHubJSON(w, status, payload)
	case r.URL.Path == "/revoke":
		status := s.opts.revocationStatus
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		if s.opts.revocationBody != "" {
			_, _ = io.WriteString(w, s.opts.revocationBody)
		}
	default:
		http.NotFound(w, r)
	}
}

func writeHubJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *hubOAuthTestServer) Requests() []hubOAuthRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func (s *hubOAuthTestServer) RequestPaths() []string {
	requests := s.Requests()
	paths := make([]string, len(requests))
	for i, request := range requests {
		paths[i] = request.Path
	}
	return paths
}

func (s *hubOAuthTestServer) ResetRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = nil
}

// trustHubOAuthServers returns a client whose transport trusts the supplied
// TLS test servers without mutating process-wide http.DefaultTransport.
func trustHubOAuthServers(t *testing.T, servers ...*httptest.Server) *http.Client {
	t.Helper()
	pool := x509.NewCertPool()
	for _, srv := range servers {
		cert := srv.Certificate()
		if cert == nil {
			t.Fatalf("test TLS server %s has no certificate", srv.URL)
		}
		pool.AddCert(cert)
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport = %T, want *http.Transport", http.DefaultTransport)
	}
	transport := base.Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Timeout: hubMCPAuthHTTPTimeout, Transport: transport}
}

func writeHubMCPConfig(t *testing.T, path string, servers map[string]map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("creating MCP config directory: %v", err)
	}
	data, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		t.Fatalf("marshaling MCP config: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("writing MCP config %s: %v", path, err)
	}
}

func startHubOAuthRPC(t *testing.T, cfg hubcore.WebConfig) *appwire.Client {
	t.Helper()
	hub, _ := newHubRPCTestServerWithWeb(t, cfg)
	t.Cleanup(hub.Close)
	client := dialHubRPCInitialized(t, hub)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func seedHubOAuthToken(t *testing.T, storeRoot string, record mcpauth.TokenRecord) {
	t.Helper()
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("mcpauth.OpenStore(%s): %v", storeRoot, err)
	}
	lock, err := store.AcquireTokenLock(context.Background(), record.Issuer, record.Endpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock: %v", err)
	}
	defer lock.Unlock()
	if err := lock.Save(record); err != nil {
		t.Fatalf("saving token record: %v", err)
	}
}

func hubCanonicalEndpoint(t *testing.T, raw string) string {
	t.Helper()
	endpoint, err := mcpauth.CanonicalEndpoint(raw)
	if err != nil {
		t.Fatalf("mcpauth.CanonicalEndpoint(%q): %v", raw, err)
	}
	return endpoint
}

func hubAuthorizeQuery(t *testing.T, authURL string) url.Values {
	t.Helper()
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", authURL, err)
	}
	return parsed.Query()
}

func hubOAuthRedirect(t *testing.T, redirectURI, code, state, issuer string) string {
	t.Helper()
	parsed, err := url.Parse(redirectURI)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", redirectURI, err)
	}
	query := parsed.Query()
	if code != "" {
		query.Set("code", code)
	}
	if state != "" {
		query.Set("state", state)
	}
	if issuer != "" {
		query.Set("iss", issuer)
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

func awaitHubNotification(t *testing.T, client *appwire.Client, method string) appwire.Notification {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case notification := <-client.Notifications():
			if notification.Method == method {
				return notification
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for %s notification", method)
			return appwire.Notification{}
		}
	}
}

func installHubTestPlugin(t *testing.T, mgr *plugins.Manager, name string, enabled bool, mcpServers map[string]map[string]any) string {
	t.Helper()
	pluginDir := filepath.Join(mgr.Root, "cache", name)
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatalf("creating plugin manifest directory: %v", err)
	}
	manifest, err := json.Marshal(map[string]any{"name": name, "version": "1.0.0"})
	if err != nil {
		t.Fatalf("marshaling plugin manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), manifest, 0o644); err != nil {
		t.Fatalf("writing plugin manifest: %v", err)
	}
	mcpConfig, err := json.Marshal(map[string]any{"mcpServers": mcpServers})
	if err != nil {
		t.Fatalf("marshaling plugin MCP config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".mcp.json"), mcpConfig, 0o644); err != nil {
		t.Fatalf("writing plugin MCP config: %v", err)
	}
	registryPath := filepath.Join(mgr.Root, "installed_plugins.json")
	registry, err := plugins.LoadRegistry(registryPath)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	if registry.Plugins == nil {
		registry.Plugins = map[string][]plugins.InstallEntry{}
	}
	registry.Plugins[name+"@local"] = []plugins.InstallEntry{{
		InstallPath: pluginDir,
		Version:     "1.0.0",
		Enabled:     enabled,
		Source:      plugins.Source{Kind: plugins.SourceDirectory, Path: pluginDir},
	}}
	if err := plugins.SaveRegistry(registryPath, registry); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	return pluginDir
}

type hubTreeEntry struct {
	mode    os.FileMode
	size    int64
	modTime time.Time
	hash    string
}

func snapshotHubTree(t *testing.T, root string) map[string]hubTreeEntry {
	t.Helper()
	entries := map[string]hubTreeEntry{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		entry := hubTreeEntry{mode: info.Mode(), size: info.Size(), modTime: info.ModTime()}
		if !d.IsDir() {
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			entry.hash = string(data)
		}
		entries[rel] = entry
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return entries
}

func startHubOAuthStoreRoot(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "mcp-oauth")
}

func TestHubMCPOAuth_ControllerStoreRootResolution(t *testing.T) {
	explicitRoot := filepath.Join(t.TempDir(), "custom-store")
	controller, err := newHubMCPAuthController(hubcore.WebConfig{MCPOAuthStoreRoot: explicitRoot})
	if err != nil {
		t.Fatalf("newHubMCPAuthController explicit root: %v", err)
	}
	if controller.store == nil || controller.tokens == nil || controller.service == nil || controller.auth == nil || controller.httpClient == nil {
		t.Fatalf("controller = %+v, want store, tokens, service, auth, httpClient wired", controller)
	}
	if _, err := os.Stat(filepath.Join(explicitRoot, "tokens")); err != nil {
		t.Fatalf("explicit store root was not opened: %v", err)
	}

	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	fallback, err := newHubMCPAuthController(hubcore.WebConfig{})
	if err != nil {
		t.Fatalf("newHubMCPAuthController fallback root: %v", err)
	}
	if fallback.store == nil {
		t.Fatal("fallback controller store = nil")
	}
	if _, err := os.Stat(filepath.Join(stateHome, "evener", "mcp-oauth", "tokens")); err != nil {
		t.Fatalf("fallback store root was not opened under the state root: %v", err)
	}
}

// hubTestRewriteHostTransport sends HTTP requests to a test server while
// keeping the configured endpoint's host so non-loopback plain-HTTP URLs
// reach a deterministic local listener.
type hubTestRewriteHostTransport struct {
	base http.RoundTripper
	host string
}

func (t hubTestRewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.URL.Host = t.host
	cloned.Host = t.host
	return t.base.RoundTrip(cloned)
}

func TestHubMCPOAuth_OverviewPlainHTTPNonLoopbackNotOAuthEligible(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")

	mcpServer := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "hub-plain-http-test-mcp", Version: "v1"}, nil)
	plain := httptest.NewUnstartedServer(mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server {
		return mcpServer
	}, &mcpsdk.StreamableHTTPOptions{JSONResponse: true}))
	plain.Config.ErrorLog = log.New(io.Discard, "", 0)
	plain.Start()
	t.Cleanup(plain.Close)
	base := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(base.CloseIdleConnections)
	httpClient := &http.Client{
		Timeout: hubMCPAuthHTTPTimeout,
		Transport: hubTestRewriteHostTransport{
			base: base,
			host: strings.TrimPrefix(plain.URL, "http://"),
		},
	}
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeHubMCPConfig(t, configPath, map[string]map[string]any{
		"plain-http": {"type": "http", "url": "http://mcp.example.test/mcp"},
	})
	client := startHubOAuthRPC(t, newHubOAuthTestConfig(t, startHubOAuthStoreRoot(t), configPath, httpClient))
	var overview appwire.SettingsMCPOverview
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview); err != nil {
		t.Fatalf("evener/mcp/overview: %v", err)
	}
	row, ok := findHubMCPOverviewRow(overview, "plain-http")
	if !ok {
		t.Fatalf("overview missing plain-http row: %+v", overview.Servers)
	}
	if row.Status != "available" {
		t.Fatalf("plain-http row = %+v, want anonymously probed available status", row)
	}
	if row.OAuthEligible || row.OAuthState != "" || row.EndpointFingerprint != "" || row.LogoutEndpointFingerprint != "" {
		t.Fatalf("plain-http row = %+v, want OAuthEligible=false and no OAuth fields", row)
	}
}

func TestHubMCPOAuth_StoreRetryAfterRepair(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	oauth := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
	httpClient := trustHubOAuthServers(t, oauth.srv)
	storeRoot := startHubOAuthStoreRoot(t)
	if err := os.WriteFile(storeRoot, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("writing blocking store-root file: %v", err)
	}
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeHubMCPConfig(t, configPath, map[string]map[string]any{
		"alpha": {
			"type":  "http",
			"url":   oauth.Endpoint,
			"oauth": map[string]any{"clientId": "config-client", "scopes": []string{"read"}},
		},
	})
	client := startHubOAuthRPC(t, hubcore.WebConfig{
		MCPOAuthStoreRoot:  storeRoot,
		MCPOAuthHTTPClient: httpClient,
		MCPConfigPath:      configPath,
		MCPDiscoveryDir:    t.TempDir(),
		LaunchConfigRoot:   t.TempDir(),
	})

	var failedOverview appwire.SettingsMCPOverview
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &failedOverview); err != nil {
		t.Fatalf("evener/mcp/overview before repair: %v", err)
	}
	if failedOverview.Error == "" {
		t.Fatal("overview.Error = empty, want store-open diagnostic before repair")
	}
	if row, ok := findHubMCPOverviewRow(failedOverview, "alpha"); !ok || !row.OAuthEligible || row.OAuthState == "" || row.Error == "" {
		t.Fatalf("alpha row before repair = (%+v, ok=%v), want eligible row with OAuth state and store diagnostic", row, ok)
	}
	var blockedLogin appwire.MCPServerOAuthLoginResponse
	assertHubRequestCode(t, client, appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{Name: "alpha"}, &blockedLogin, appwire.CodeUnavailable)

	if err := os.Remove(storeRoot); err != nil {
		t.Fatalf("removing blocking store-root file: %v", err)
	}

	var repairedOverview appwire.SettingsMCPOverview
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &repairedOverview); err != nil {
		t.Fatalf("evener/mcp/overview after repair: %v", err)
	}
	if repairedOverview.Error != "" {
		t.Fatalf("overview.Error after store repair = %q, want empty", repairedOverview.Error)
	}
	if row, ok := findHubMCPOverviewRow(repairedOverview, "alpha"); !ok || !row.OAuthEligible || row.Error != "" || row.OAuthState == "" {
		t.Fatalf("alpha row after repair = (%+v, ok=%v), want eligible row without diagnostic", row, ok)
	}

	var login appwire.MCPServerOAuthLoginResponse
	if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{Name: "alpha"}, &login); err != nil {
		t.Fatalf("mcpServer/oauth/login after repair: %v", err)
	}
	if login.AuthURL == "" || login.FlowID == "" || login.Issuer != oauth.URL {
		t.Fatalf("login after repair = %+v, want authUrl, flowId, issuer %q", login, oauth.URL)
	}
}

func TestHubMCPOAuth_OverviewConcurrentAdmissionAllowsOmittedParams(t *testing.T) {
	for _, params := range []json.RawMessage{nil, json.RawMessage(`{}`), json.RawMessage(`null`)} {
		pool, ok := forwardedMCPOverview(appwire.MethodEvenerMCPOverview, params)
		if !ok || pool != appwire.LocalSourceID {
			t.Fatalf("forwardedMCPOverview(%q) = (%q, %v), want local concurrent pool", params, pool, ok)
		}
	}
	for _, params := range []json.RawMessage{json.RawMessage(`{`), json.RawMessage(`{"cwd":"x"} trailing`)} {
		if pool, ok := forwardedMCPOverview(appwire.MethodEvenerMCPOverview, params); ok {
			t.Fatalf("forwardedMCPOverview(%q) = (%q, true), want malformed params kept inline", params, pool)
		}
	}
}

func TestHubMCPOAuth_OverviewRunsConcurrentlyWithOtherRequests(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")

	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})
	var startOnce sync.Once
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseProbe) }) }
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}
		startOnce.Do(func() { close(probeStarted) })
		select {
		case <-releaseProbe:
			w.WriteHeader(http.StatusUnauthorized)
		case <-r.Context().Done():
		}
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.Start()
	t.Cleanup(server.Close)
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeHubMCPConfig(t, configPath, map[string]map[string]any{
		"slow": {
			"type":  "http",
			"url":   server.URL + "/mcp",
			"oauth": map[string]any{"clientId": "config-client"},
		},
	})
	client := startHubOAuthRPC(t, hubcore.WebConfig{
		MCPOAuthStoreRoot:  startHubOAuthStoreRoot(t),
		MCPOAuthHTTPClient: server.Client(),
		MCPConfigPath:      configPath,
		MCPDiscoveryDir:    t.TempDir(),
		LaunchConfigRoot:   t.TempDir(),
	})
	t.Cleanup(release)

	overviewDone := make(chan error, 1)
	var overview appwire.SettingsMCPOverview
	go func() {
		overviewDone <- client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview)
	}()
	select {
	case <-probeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("overview probe never reached the MCP server")
	}

	requestCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var unrelated json.RawMessage
	if err := client.Request(requestCtx, appwire.MethodEvenerInstanceList, appwire.EmptyParams{}, &unrelated); err != nil {
		t.Fatalf("unrelated request stalled behind the MCP overview probe: %v", err)
	}

	release()
	select {
	case err := <-overviewDone:
		if err != nil {
			t.Fatalf("evener/mcp/overview: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("overview request did not finish after releasing the probe")
	}
}

func TestHubMCPOAuth_LoginComplete(t *testing.T) {
	t.Run("success stores token and notifies completion", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		oauth := startHubOAuthTestServer(t, hubOAuthServerOptions{
			allowToken: "issued-access-token-value",
			prmScopes:  []string{"read"},
		})
		httpClient := trustHubOAuthServers(t, oauth.srv)
		storeRoot := startHubOAuthStoreRoot(t)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeHubMCPConfig(t, configPath, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   oauth.Endpoint,
				"oauth": map[string]any{"clientId": "config-client", "scopes": []string{"read"}},
			},
		})
		client := startHubOAuthRPC(t, hubcore.WebConfig{
			MCPOAuthStoreRoot:  storeRoot,
			MCPOAuthHTTPClient: httpClient,
			MCPConfigPath:      configPath,
			MCPDiscoveryDir:    t.TempDir(),
			LaunchConfigRoot:   t.TempDir(),
		})
		expectedFingerprint := mcpauth.EndpointFingerprint(oauth.Endpoint, &mcpauth.Config{
			ClientID: "config-client",
			Scopes:   []string{"read"},
		})

		var login appwire.MCPServerOAuthLoginResponse
		if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{
			Name:                        "alpha",
			ExpectedEndpointFingerprint: expectedFingerprint,
		}, &login); err != nil {
			t.Fatalf("mcpServer/oauth/login: %v", err)
		}
		if login.Name != "alpha" || login.AuthURL == "" || login.FlowID == "" || login.RedirectURI == "" {
			t.Fatalf("login response = %+v, want name, authUrl, flowId, redirectUri", login)
		}
		if login.Issuer != oauth.URL || login.Resource != oauth.Endpoint || !slices.Equal(login.Scopes, []string{"read"}) {
			t.Fatalf("login discovery = issuer %q resource %q scopes %v, want %q %q [read]", login.Issuer, login.Resource, login.Scopes, oauth.URL, oauth.Endpoint)
		}
		query := hubAuthorizeQuery(t, login.AuthURL)
		if query.Get("client_id") != "config-client" || query.Get("redirect_uri") != login.RedirectURI {
			t.Fatalf("authorize query client_id/redirect_uri = %q/%q, want config-client/%q", query.Get("client_id"), query.Get("redirect_uri"), login.RedirectURI)
		}
		if query.Get("state") == "" || query.Get("code_challenge") == "" || query.Get("resource") != oauth.Endpoint {
			t.Fatalf("authorize query = %v, want state, code_challenge and resource", query)
		}

		redirect := hubOAuthRedirect(t, login.RedirectURI, "auth-code-1", query.Get("state"), oauth.URL)
		var complete appwire.MCPServerOAuthCompleteResponse
		if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthComplete, appwire.MCPServerOAuthCompleteParams{
			Name:        "alpha",
			FlowID:      login.FlowID,
			RedirectURL: redirect,
		}, &complete); err != nil {
			t.Fatalf("mcpServer/oauth/complete: %v", err)
		}
		if complete.Name != "alpha" || complete.Restart || complete.ClientRequired {
			t.Fatalf("complete response = %+v, want successful alpha completion", complete)
		}
		notification := awaitHubNotification(t, client, appwire.NotifyMCPServerOAuthLoginCompleted)
		var notified appwire.NotifyMCPServerOAuthLoginCompletedParams
		if err := json.Unmarshal(notification.Params, &notified); err != nil {
			t.Fatalf("decoding completion notification: %v", err)
		}
		if notified.Name != "alpha" || !notified.Success || notified.Error != "" {
			t.Fatalf("completion notification = %+v, want alpha success without error", notified)
		}

		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		records, err := store.ListTokens(oauth.Endpoint)
		if err != nil {
			t.Fatalf("ListTokens: %v", err)
		}
		if len(records) != 1 || records[0].State != mcpauth.TokenStateOK || records[0].AccessToken != "issued-access-token-value" {
			t.Fatalf("stored tokens = %+v, want one ok record with the issued token", records)
		}
		if records[0].Issuer != oauth.URL || !slices.Equal(records[0].GrantedScopes, []string{"read"}) {
			t.Fatalf("stored token issuer/scopes = %q/%v, want %q/[read]", records[0].Issuer, records[0].GrantedScopes, oauth.URL)
		}
		responseJSON, _ := json.Marshal([]any{login, complete, notification})
		for _, secret := range []string{"issued-access-token-value", "issued-refresh-token-value", "auth-code-1"} {
			if strings.Contains(string(responseJSON), secret) {
				t.Fatalf("wire responses leaked secret %q: %s", secret, responseJSON)
			}
		}
	})

	t.Run("completion error notifies sanitized failure", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		const rawErrorBody = `{"error":"invalid_grant","error_description":"RAW-AS-DESCRIPTION-secret","access_token":"RAW-AS-TOKEN-secret"}`
		oauth := startHubOAuthTestServer(t, hubOAuthServerOptions{
			prmScopes:   []string{"read"},
			tokenStatus: http.StatusBadRequest,
			tokenBody:   rawErrorBody,
		})
		httpClient := trustHubOAuthServers(t, oauth.srv)
		storeRoot := startHubOAuthStoreRoot(t)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeHubMCPConfig(t, configPath, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   oauth.Endpoint,
				"oauth": map[string]any{"clientId": "config-client"},
			},
		})
		client := startHubOAuthRPC(t, hubcore.WebConfig{
			MCPOAuthStoreRoot:  storeRoot,
			MCPOAuthHTTPClient: httpClient,
			MCPConfigPath:      configPath,
			MCPDiscoveryDir:    t.TempDir(),
			LaunchConfigRoot:   t.TempDir(),
		})
		var login appwire.MCPServerOAuthLoginResponse
		if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{Name: "alpha"}, &login); err != nil {
			t.Fatalf("mcpServer/oauth/login: %v", err)
		}
		query := hubAuthorizeQuery(t, login.AuthURL)
		redirect := hubOAuthRedirect(t, login.RedirectURI, "bad-code", query.Get("state"), oauth.URL)
		var complete appwire.MCPServerOAuthCompleteResponse
		err := client.Request(context.Background(), appwire.MethodMCPServerOAuthComplete, appwire.MCPServerOAuthCompleteParams{
			Name:        "alpha",
			FlowID:      login.FlowID,
			RedirectURL: redirect,
		}, &complete)
		if err == nil {
			t.Fatal("mcpServer/oauth/complete succeeded despite token endpoint failure")
		}
		var wire appwire.WireError
		if !errors.As(err, &wire) {
			t.Fatalf("complete error = %T %v, want appwire.WireError", err, err)
		}
		notification := awaitHubNotification(t, client, appwire.NotifyMCPServerOAuthLoginCompleted)
		var notified appwire.NotifyMCPServerOAuthLoginCompletedParams
		if err := json.Unmarshal(notification.Params, &notified); err != nil {
			t.Fatalf("decoding completion notification: %v", err)
		}
		if notified.Name != "alpha" || notified.Success || notified.Error == "" {
			t.Fatalf("completion notification = %+v, want alpha failure with error", notified)
		}
		for _, payload := range []string{wire.Message, notified.Error} {
			if strings.Contains(payload, "RAW-AS-DESCRIPTION-secret") || strings.Contains(payload, "RAW-AS-TOKEN-secret") {
				t.Fatalf("error leaked raw authorization server body: %q", payload)
			}
		}
		rawNotification, _ := json.Marshal(notification)
		if strings.Contains(string(rawNotification), "RAW-AS-DESCRIPTION-secret") || strings.Contains(string(rawNotification), "RAW-AS-TOKEN-secret") {
			t.Fatalf("notification leaked raw authorization server body: %s", rawNotification)
		}
	})

	t.Run("clientRequired continuation completes manual client flow", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		oauth := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
		httpClient := trustHubOAuthServers(t, oauth.srv)
		storeRoot := startHubOAuthStoreRoot(t)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeHubMCPConfig(t, configPath, map[string]map[string]any{
			"alpha": {"type": "http", "url": oauth.Endpoint},
		})
		client := startHubOAuthRPC(t, hubcore.WebConfig{
			MCPOAuthStoreRoot:  storeRoot,
			MCPOAuthHTTPClient: httpClient,
			MCPConfigPath:      configPath,
			MCPDiscoveryDir:    t.TempDir(),
			LaunchConfigRoot:   t.TempDir(),
		})
		var first appwire.MCPServerOAuthLoginResponse
		if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{Name: "alpha"}, &first); err != nil {
			t.Fatalf("first mcpServer/oauth/login: %v", err)
		}
		if !first.ClientRequired || first.Continuation == "" || first.FlowID != "" || first.AuthURL != "" {
			t.Fatalf("first login = %+v, want clientRequired continuation without flow", first)
		}
		if first.Issuer != oauth.URL || first.Resource != oauth.Endpoint || first.RedirectURI == "" {
			t.Fatalf("first login discovery = %+v, want issuer, resource, redirectUri", first)
		}
		const clientSecret = "manual-client-secret-value"
		var second appwire.MCPServerOAuthLoginResponse
		if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{
			Name:         "alpha",
			Continuation: first.Continuation,
			ClientID:     "manual-client",
			ClientSecret: clientSecret,
		}, &second); err != nil {
			t.Fatalf("continuation mcpServer/oauth/login: %v", err)
		}
		if second.ClientRequired || second.FlowID == "" || second.AuthURL == "" || second.Continuation != "" {
			t.Fatalf("second login = %+v, want flow with auth URL", second)
		}
		secondJSON, _ := json.Marshal(second)
		if strings.Contains(string(secondJSON), clientSecret) {
			t.Fatalf("login response leaked client secret: %s", secondJSON)
		}
		query := hubAuthorizeQuery(t, second.AuthURL)
		if query.Get("client_id") != "manual-client" {
			t.Fatalf("authorize client_id = %q, want manual-client", query.Get("client_id"))
		}
		redirect := hubOAuthRedirect(t, second.RedirectURI, "manual-code", query.Get("state"), oauth.URL)
		var complete appwire.MCPServerOAuthCompleteResponse
		if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthComplete, appwire.MCPServerOAuthCompleteParams{
			Name:        "alpha",
			FlowID:      second.FlowID,
			RedirectURL: redirect,
		}, &complete); err != nil {
			t.Fatalf("mcpServer/oauth/complete: %v", err)
		}
		if complete.Name != "alpha" || complete.Restart || complete.ClientRequired {
			t.Fatalf("complete = %+v, want successful completion", complete)
		}
		notification := awaitHubNotification(t, client, appwire.NotifyMCPServerOAuthLoginCompleted)
		if strings.Contains(string(notification.Params), clientSecret) || strings.Contains(string(notification.Params), "issued-access-token-value") {
			t.Fatalf("completion notification leaked credentials: %s", notification.Params)
		}
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		records, err := store.ListTokens(oauth.Endpoint)
		if err != nil || len(records) != 1 || records[0].ClientSource != mcpauth.ClientSourceManual || records[0].ClientID != "manual-client" {
			t.Fatalf("stored tokens = %+v, err=%v; want one manual client record", records, err)
		}
	})

	t.Run("completion re-resolves configuration at recorded cwd", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		oauth := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
		httpClient := trustHubOAuthServers(t, oauth.srv)
		storeRoot := startHubOAuthStoreRoot(t)
		projectDir := t.TempDir()
		if err := os.Mkdir(filepath.Join(projectDir, ".git"), 0o755); err != nil {
			t.Fatalf("creating project .git directory: %v", err)
		}
		projectConfig := filepath.Join(projectDir, ".evener", "mcp.json")
		writeHubMCPConfig(t, projectConfig, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   oauth.Endpoint,
				"oauth": map[string]any{"clientId": "config-client"},
			},
		})
		launchRoot := t.TempDir()
		approveProjectMCP(t, launchRoot, projectDir)
		client := startHubOAuthRPC(t, hubcore.WebConfig{
			MCPOAuthStoreRoot:  storeRoot,
			MCPOAuthHTTPClient: httpClient,
			MCPDiscoveryDir:    t.TempDir(),
			LaunchConfigRoot:   launchRoot,
		})
		var login appwire.MCPServerOAuthLoginResponse
		if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{
			Name: "alpha",
			CWD:  projectDir,
		}, &login); err != nil {
			t.Fatalf("mcpServer/oauth/login: %v", err)
		}
		query := hubAuthorizeQuery(t, login.AuthURL)
		// Change the project config after the flow started. Completion must
		// re-resolve at the flow's recorded cwd and report restart.
		writeHubMCPConfig(t, projectConfig, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   oauth.Endpoint,
				"oauth": map[string]any{"clientId": "other-client"},
			},
		})
		approveProjectMCP(t, launchRoot, projectDir)
		redirect := hubOAuthRedirect(t, login.RedirectURI, "stale-code", query.Get("state"), oauth.URL)
		var complete appwire.MCPServerOAuthCompleteResponse
		if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthComplete, appwire.MCPServerOAuthCompleteParams{
			Name:        "alpha",
			FlowID:      login.FlowID,
			RedirectURL: redirect,
		}, &complete); err != nil {
			t.Fatalf("mcpServer/oauth/complete: %v", err)
		}
		if complete.Name != "alpha" || !complete.Restart || complete.ClientRequired {
			t.Fatalf("complete = %+v, want restart after configuration change", complete)
		}
		notification := awaitHubNotification(t, client, appwire.NotifyMCPServerOAuthLoginCompleted)
		var notified appwire.NotifyMCPServerOAuthLoginCompletedParams
		if err := json.Unmarshal(notification.Params, &notified); err != nil {
			t.Fatalf("decoding completion notification: %v", err)
		}
		if notified.Name != "alpha" || notified.Success || notified.Error == "" {
			t.Fatalf("restart notification = %+v, want failure with sanitized error", notified)
		}
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		records, err := store.ListTokens(oauth.Endpoint)
		if err != nil || len(records) != 0 {
			t.Fatalf("stored tokens after restart = %+v, err=%v; want none", records, err)
		}
	})

	t.Run("stale expected fingerprint refusal leaves store untouched", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		oauth := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
		httpClient := trustHubOAuthServers(t, oauth.srv)
		storeRoot := startHubOAuthStoreRoot(t)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeHubMCPConfig(t, configPath, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   oauth.Endpoint,
				"oauth": map[string]any{"clientId": "config-client"},
			},
		})
		client := startHubOAuthRPC(t, hubcore.WebConfig{
			MCPOAuthStoreRoot:  storeRoot,
			MCPOAuthHTTPClient: httpClient,
			MCPConfigPath:      configPath,
			MCPDiscoveryDir:    t.TempDir(),
			LaunchConfigRoot:   t.TempDir(),
		})
		before := snapshotHubTree(t, storeRoot)
		var login appwire.MCPServerOAuthLoginResponse
		err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{
			Name:                        "alpha",
			ExpectedEndpointFingerprint: "stale-fingerprint",
		}, &login)
		var wire appwire.WireError
		if !errors.As(err, &wire) {
			t.Fatalf("stale login error = %T %v, want appwire.WireError", err, err)
		}
		data, ok := appwire.DecodedErrorData(wire.Data)
		if !ok || data.EvenerErrorInfo != appwire.ErrorEndpointConflict {
			t.Fatalf("stale login error info = %#v, want %s", wire.Data, appwire.ErrorEndpointConflict)
		}
		after := snapshotHubTree(t, storeRoot)
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("stale login mutated the store:\nbefore=%+v\nafter=%+v", before, after)
		}
	})

	t.Run("logout returns revocation warning and refuses local failure", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		oauth := startHubOAuthTestServer(t, hubOAuthServerOptions{
			revocationStatus: http.StatusInternalServerError,
			revocationBody:   "RAW-REVOCATION-BODY-secret",
		})
		httpClient := trustHubOAuthServers(t, oauth.srv)
		storeRoot := startHubOAuthStoreRoot(t)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeHubMCPConfig(t, configPath, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   oauth.Endpoint,
				"oauth": map[string]any{"clientId": "config-client"},
			},
		})
		record := mcpauth.TokenRecord{
			Version:              1,
			Issuer:               oauth.URL,
			Endpoint:             oauth.Endpoint,
			Resource:             oauth.Endpoint,
			TokenEndpoint:        oauth.URL + "/token",
			RevocationEndpoint:   oauth.URL + "/revoke",
			RevocationAuthMethod: "none",
			ClientID:             "config-client",
			ClientSource:         mcpauth.ClientSourceConfig,
			RedirectURI:          mcpauth.DefaultRedirectURI,
			RequestedScopes:      []string{"read"},
			GrantedScopes:        []string{"read"},
			SignInGeneration:     1,
			AccessToken:          "logout-access-token-secret",
			RefreshToken:         "logout-refresh-token-secret",
			TokenType:            "Bearer",
			State:                mcpauth.TokenStateOK,
		}
		seedHubOAuthToken(t, storeRoot, record)
		client := startHubOAuthRPC(t, hubcore.WebConfig{
			MCPOAuthStoreRoot:  storeRoot,
			MCPOAuthHTTPClient: httpClient,
			MCPConfigPath:      configPath,
			MCPDiscoveryDir:    t.TempDir(),
			LaunchConfigRoot:   t.TempDir(),
		})
		fingerprint := mcpauth.EndpointFingerprint(oauth.Endpoint, nil)
		var logout appwire.MCPServerOAuthLogoutResponse
		if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogout, appwire.MCPServerOAuthLogoutParams{
			Name:                        "alpha",
			ExpectedEndpointFingerprint: fingerprint,
		}, &logout); err != nil {
			t.Fatalf("mcpServer/oauth/logout: %v", err)
		}
		if !logout.Removed || logout.Warning == "" {
			t.Fatalf("logout response = %+v, want removed with revocation warning", logout)
		}
		if strings.Contains(logout.Warning, "RAW-REVOCATION-BODY-secret") || strings.Contains(logout.Warning, "logout-access-token-secret") || strings.Contains(logout.Warning, "logout-refresh-token-secret") {
			t.Fatalf("logout warning leaked secret: %q", logout.Warning)
		}
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		records, err := store.ListTokens(oauth.Endpoint)
		if err != nil || len(records) != 0 {
			t.Fatalf("stored tokens after logout = %+v, err=%v; want none", records, err)
		}

		// A local deletion failure is a refusal, not a successful response.
		seedHubOAuthToken(t, storeRoot, record)
		lockPath := filepath.Join(storeRoot, "locks", "token-"+mcpauth.CredentialKey(oauth.URL, oauth.Endpoint)+".lock")
		if err := os.Remove(lockPath); err != nil {
			t.Fatalf("removing token lock file: %v", err)
		}
		if err := os.Mkdir(lockPath, 0o700); err != nil {
			t.Fatalf("blocking token lock path: %v", err)
		}
		t.Cleanup(func() { _ = os.Remove(lockPath) })
		var failedLogout appwire.MCPServerOAuthLogoutResponse
		err = client.Request(context.Background(), appwire.MethodMCPServerOAuthLogout, appwire.MCPServerOAuthLogoutParams{
			Name:                        "alpha",
			ExpectedEndpointFingerprint: fingerprint,
		}, &failedLogout)
		var wire appwire.WireError
		if !errors.As(err, &wire) {
			t.Fatalf("local failure logout error = %T %v, want appwire.WireError", err, err)
		}
		if strings.Contains(wire.Message, lockPath) || strings.Contains(wire.Message, "logout-access-token-secret") {
			t.Fatalf("local failure error leaked store detail: %q", wire.Message)
		}
	})
}

func TestHubMCPOAuth_OverviewMultiIssuerInsufficientScopeUsesProbeIssuer(t *testing.T) {
	t.Parallel()

	var srvURL, endpoint string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			if r.Header.Get("Authorization") == "Bearer tok-a-1" {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srvURL+`/prm", error="insufficient_scope", scope="files:write"`)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srvURL+`/prm"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/prm":
			writeHubJSON(w, http.StatusOK, map[string]any{
				"resource":              endpoint,
				"authorization_servers": []string{srvURL + "/as-a"},
				"scopes_supported":      []string{"files:read", "files:write"},
			})
		case "/.well-known/oauth-authorization-server/as-a":
			writeHubJSON(w, http.StatusOK, map[string]any{
				"issuer":                           srvURL + "/as-a",
				"authorization_endpoint":           srvURL + "/as-a/authorize",
				"token_endpoint":                   srvURL + "/as-a/token",
				"code_challenge_methods_supported": []string{"S256"},
				"authorization_response_iss_parameter_supported": true,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	srvURL = srv.URL
	endpoint = srvURL + "/mcp"
	issuerA := srvURL + "/as-a"
	issuerB := "https://unadvertised-issuer-b.example.test"

	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir work: %v", err)
	}
	configPath := filepath.Join(root, "mcp.json")
	rawCfg, err := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"multi403": map[string]any{
				"type":  "http",
				"url":   endpoint,
				"oauth": map[string]any{"clientId": "multi403-client"},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal mcp.json: %v", err)
	}
	if err := os.WriteFile(configPath, rawCfg, 0o600); err != nil {
		t.Fatalf("write mcp.json: %v", err)
	}

	storeRoot := filepath.Join(root, "mcp-oauth")
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	saveRecord := func(rec mcpauth.TokenRecord) {
		t.Helper()
		lock, lockErr := store.AcquireTokenLock(context.Background(), rec.Issuer, rec.Endpoint)
		if lockErr != nil {
			t.Fatalf("AcquireTokenLock(%s): %v", rec.Issuer, lockErr)
		}
		defer lock.Unlock()
		if saveErr := lock.Save(rec); saveErr != nil {
			t.Fatalf("Save(%s): %v", rec.Issuer, saveErr)
		}
	}
	saveRecord(mcpauth.TokenRecord{
		Version:          1,
		Issuer:           issuerA,
		Endpoint:         endpoint,
		Resource:         endpoint,
		TokenEndpoint:    issuerA + "/token",
		ClientID:         "multi403-client",
		GrantedScopes:    []string{"files:read"},
		DeniedScopeSets:  [][]string{{"issuer-a:denied"}},
		SignInGeneration: 1,
		AccessToken:      "tok-a-1",
		State:            mcpauth.TokenStateOK,
	})
	saveRecord(mcpauth.TokenRecord{
		Version:               1,
		Issuer:                issuerB,
		Endpoint:              endpoint,
		Resource:              endpoint,
		TokenEndpoint:         issuerB + "/token",
		ClientID:              "multi403-client",
		GrantedScopes:         []string{"files:read", "files:write"},
		PendingRequiredScopes: []string{"stale-b:scope"},
		DeniedScopeSets:       [][]string{{"issuer-b:denied"}},
		SignInGeneration:      2,
		AccessToken:           "tok-b-2",
		State:                 mcpauth.TokenStateReauthRequired,
	})

	controller, err := newHubMCPAuthController(hubcore.WebConfig{
		MCPDiscoveryDir:   workDir,
		MCPConfigPath:     configPath,
		LaunchConfigRoot:  filepath.Join(root, "launch"),
		MCPOAuthStoreRoot: storeRoot,
	})
	if err != nil {
		t.Fatalf("newHubMCPAuthController: %v", err)
	}
	controller.httpClient = srv.Client()
	controller.tokens = mcpauth.NewTokenManager(controller.store, mcpauth.ManagerOptions{HTTPClient: srv.Client()})
	controller.auth.HTTPClient = srv.Client()
	controller.auth.Manager = controller.tokens
	controller.service.HTTPClient = srv.Client()
	controller.service.Manager = controller.tokens

	overview, err := controller.Overview(context.Background(), appwire.MCPOverviewParams{CWD: workDir})
	if err != nil {
		t.Fatalf("Overview: %v", err)
	}
	if len(overview.Servers) != 1 {
		t.Fatalf("Overview servers = %+v, want 1", overview.Servers)
	}
	entry := overview.Servers[0]
	if entry.Status != "needs_auth" || entry.OAuthState != string(mcpauth.AuthStateSignedIn) {
		t.Fatalf("entry = %+v, want status=needs_auth oauthState=signed_in", entry)
	}
	if entry.Issuer != issuerA {
		t.Fatalf("entry.Issuer = %q, want active probe issuer %q", entry.Issuer, issuerA)
	}
	if !slices.Equal(entry.GrantedScopes, []string{"files:read"}) {
		t.Fatalf("entry.GrantedScopes = %v, want [files:read]", entry.GrantedScopes)
	}
	if len(entry.DeniedScopeSets) != 1 || !slices.Equal(entry.DeniedScopeSets[0], []string{"issuer-a:denied"}) {
		t.Fatalf("entry.DeniedScopeSets = %v, want [[issuer-a:denied]]", entry.DeniedScopeSets)
	}
	if !slices.Equal(entry.RequiredScopes, []string{"files:write"}) {
		t.Fatalf("entry.RequiredScopes = %v, want [files:write]", entry.RequiredScopes)
	}

	loginResp, err := controller.Login(context.Background(), appwire.MCPServerOAuthLoginParams{
		Name:                        "multi403",
		CWD:                         workDir,
		ExpectedEndpointFingerprint: entry.EndpointFingerprint,
		Issuer:                      entry.Issuer,
		Scopes:                      entry.RequiredScopes,
	})
	if err != nil || loginResp.Issuer != issuerA || !slices.Contains(loginResp.Scopes, "files:write") {
		t.Fatalf("step-up Login = (%+v, %v), want issuer=%q with files:write", loginResp, err, issuerA)
	}
}

func newMultiIssuerReauthServer(t *testing.T, advertiseBoth bool) (srv *httptest.Server, endpoint, issuerA, issuerB string) {
	t.Helper()
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ep := server.URL + "/mcp"
		issA := server.URL + "/issuer-a"
		issB := server.URL + "/issuer-b"
		switch r.URL.Path {
		case "/mcp":
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+server.URL+`/prm", scope="files:read"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/prm":
			issuers := []string{issA}
			if advertiseBoth {
				issuers = []string{issA, issB}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              ep,
				"authorization_servers": issuers,
				"scopes_supported":      []string{"files:read"},
			})
		case "/.well-known/oauth-authorization-server/issuer-a":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           issA,
				"authorization_endpoint":           issA + "/authorize",
				"token_endpoint":                   issA + "/token",
				"code_challenge_methods_supported": []string{"S256"},
				"authorization_response_iss_parameter_supported": true,
			})
		case "/.well-known/oauth-authorization-server/issuer-b":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           issB,
				"authorization_endpoint":           issB + "/authorize",
				"token_endpoint":                   issB + "/token",
				"code_challenge_methods_supported": []string{"S256"},
				"authorization_response_iss_parameter_supported": true,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, server.URL + "/mcp", server.URL + "/issuer-a", server.URL + "/issuer-b"
}

func TestHubMCPOAuth_MultiIssuerReauthSelectionAndScopePreservation(t *testing.T) {
	// Not parallel: mutates process-wide XDG_CONFIG_HOME / EVENER_NO_USER_SKILLS.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")

	bothSrv, bothEP, bothIssA, bothIssB := newMultiIssuerReauthServer(t, true)
	fallbackSrv, fallbackEP, fallbackIssA, fallbackIssB := newMultiIssuerReauthServer(t, false)

	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir work: %v", err)
	}
	configPath := filepath.Join(root, "mcp.json")
	rawCfg, err := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"both-advertised": map[string]any{"type": "http", "url": bothEP},
			"older-still-adv": map[string]any{"type": "http", "url": fallbackEP},
		},
	})
	if err != nil {
		t.Fatalf("marshal mcp.json: %v", err)
	}
	if err := os.WriteFile(configPath, rawCfg, 0o600); err != nil {
		t.Fatalf("write mcp.json: %v", err)
	}

	storeRoot := filepath.Join(root, "mcp-oauth")
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	saveRec := func(rec mcpauth.TokenRecord) {
		lock, lockErr := store.AcquireTokenLock(context.Background(), rec.Issuer, rec.Endpoint)
		if lockErr != nil {
			t.Fatalf("AcquireTokenLock(%s): %v", rec.Issuer, lockErr)
		}
		defer lock.Unlock()
		if saveErr := lock.Save(rec); saveErr != nil {
			t.Fatalf("Save(%s): %v", rec.Issuer, saveErr)
		}
	}

	// Case A: Both issuers advertised and reauth_required; issuerB has newer generation.
	saveRec(mcpauth.TokenRecord{
		Version: 1, Issuer: bothIssA, Endpoint: bothEP, Resource: bothEP, TokenEndpoint: bothIssA + "/token",
		ClientID: "cli-a", GrantedScopes: []string{"old:read"}, PendingRequiredScopes: []string{"old:write"},
		DeniedScopeSets: [][]string{{"old:admin"}}, SignInGeneration: 1, AccessToken: "tok-a", State: mcpauth.TokenStateReauthRequired,
	})
	saveRec(mcpauth.TokenRecord{
		Version: 1, Issuer: bothIssB, Endpoint: bothEP, Resource: bothEP, TokenEndpoint: bothIssB + "/token",
		ClientID: "cli-b", GrantedScopes: []string{"files:read"}, PendingRequiredScopes: []string{"files:write"},
		DeniedScopeSets: [][]string{{"admin:all"}}, SignInGeneration: 2, AccessToken: "tok-b", State: mcpauth.TokenStateReauthRequired,
	})

	// Case B: Newer stored issuerB is no longer advertised; older advertised issuerA is reauth_required.
	saveRec(mcpauth.TokenRecord{
		Version: 1, Issuer: fallbackIssA, Endpoint: fallbackEP, Resource: fallbackEP, TokenEndpoint: fallbackIssA + "/token",
		ClientID: "cli-a", GrantedScopes: []string{"files:read"}, PendingRequiredScopes: []string{"files:write"},
		DeniedScopeSets: [][]string{{"admin:all"}}, SignInGeneration: 1, AccessToken: "tok-a", State: mcpauth.TokenStateReauthRequired,
	})
	saveRec(mcpauth.TokenRecord{
		Version: 1, Issuer: fallbackIssB, Endpoint: fallbackEP, Resource: fallbackEP, TokenEndpoint: fallbackIssB + "/token",
		ClientID: "cli-b", GrantedScopes: []string{"stale:read"}, PendingRequiredScopes: []string{"stale:write"},
		DeniedScopeSets: [][]string{{"stale:admin"}}, SignInGeneration: 2, AccessToken: "tok-b", State: mcpauth.TokenStateReauthRequired,
	})

	httpClient := newHubMultiTLSClient(t, bothSrv, fallbackSrv)
	controller, err := newHubMCPAuthController(hubcore.WebConfig{
		MCPDiscoveryDir:   workDir,
		MCPConfigPath:     configPath,
		LaunchConfigRoot:  filepath.Join(root, "launch"),
		MCPOAuthStoreRoot: storeRoot,
	})
	if err != nil {
		t.Fatalf("newHubMCPAuthController: %v", err)
	}
	controller.httpClient = httpClient
	controller.tokens = mcpauth.NewTokenManager(controller.store, mcpauth.ManagerOptions{HTTPClient: httpClient})
	controller.auth.HTTPClient = httpClient
	controller.auth.Manager = controller.tokens
	controller.service.HTTPClient = httpClient
	controller.service.Manager = controller.tokens

	overview, err := controller.Overview(context.Background(), appwire.MCPOverviewParams{CWD: workDir})
	if err != nil {
		t.Fatalf("Overview: %v", err)
	}
	byName := make(map[string]appwire.SettingsMCPServerEntry, len(overview.Servers))
	for _, s := range overview.Servers {
		byName[s.Name] = s
	}
	for name, wantIssuer := range map[string]string{
		"both-advertised": bothIssB,
		"older-still-adv": fallbackIssA,
	} {
		got := byName[name]
		if got.Status != "needs_auth" || got.OAuthState != string(mcpauth.AuthStateReauthRequired) || got.Issuer != wantIssuer {
			t.Fatalf("%s entry = %+v, want status=needs_auth oauthState=reauth_required issuer=%q", name, got, wantIssuer)
		}
		if !slices.Equal(got.GrantedScopes, []string{"files:read"}) {
			t.Fatalf("%s GrantedScopes = %v, want [files:read]", name, got.GrantedScopes)
		}
		if !slices.Equal(got.RequiredScopes, []string{"files:write"}) {
			t.Fatalf("%s RequiredScopes = %v, want [files:write]", name, got.RequiredScopes)
		}
		if !reflect.DeepEqual(got.DeniedScopeSets, [][]string{{"admin:all"}}) {
			t.Fatalf("%s DeniedScopeSets = %v, want [[admin:all]]", name, got.DeniedScopeSets)
		}
	}
}

func TestHubMCPOAuth_CompleteLoginPostCommitChallengeCleanupFailureEmitsSuccess(t *testing.T) {
	testperm.RequireUnwritableDirEnforced(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")

	var logBuf bytes.Buffer
	previousLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLog) })

	oauth := startHubOAuthTestServer(t, hubOAuthServerOptions{
		allowToken: "issued-access-token-value",
		prmScopes:  []string{"read"},
		tokenScope: "read",
	})
	httpClient := trustHubOAuthServers(t, oauth.srv)
	storeRoot := startHubOAuthStoreRoot(t)
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeHubMCPConfig(t, configPath, map[string]map[string]any{
		"alpha": {
			"type":  "http",
			"url":   oauth.Endpoint,
			"oauth": map[string]any{"clientId": "config-client"},
		},
	})
	client := startHubOAuthRPC(t, hubcore.WebConfig{
		MCPOAuthStoreRoot:  storeRoot,
		MCPOAuthHTTPClient: httpClient,
		MCPConfigPath:      configPath,
		MCPDiscoveryDir:    t.TempDir(),
		LaunchConfigRoot:   t.TempDir(),
	})

	var login appwire.MCPServerOAuthLoginResponse
	if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{Name: "alpha"}, &login); err != nil {
		t.Fatalf("login: %v", err)
	}
	query := hubAuthorizeQuery(t, login.AuthURL)
	redirect := hubOAuthRedirect(t, login.RedirectURI, "auth-code-cleanup-fail", query.Get("state"), oauth.URL)

	// Seed a stale-fingerprint challenge and make challenges/ unwritable so
	// post-commit challenge deletion fails after the token is saved.
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if err := store.SaveChallenge(mcpauth.ChallengeRecord{
		Version:           1,
		Endpoint:          oauth.Endpoint,
		ConfigFingerprint: "stale-fingerprint",
		ObservedAt:        time.Now().UTC(),
	}); err != nil {
		t.Fatalf("SaveChallenge: %v", err)
	}
	challengesDir := filepath.Join(storeRoot, "challenges")
	if err := os.Chmod(challengesDir, 0o500); err != nil {
		t.Fatalf("Chmod challengesDir 0500: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(challengesDir, 0o700) })

	var complete appwire.MCPServerOAuthCompleteResponse
	if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthComplete, appwire.MCPServerOAuthCompleteParams{
		Name:        "alpha",
		FlowID:      login.FlowID,
		RedirectURL: redirect,
	}, &complete); err != nil {
		t.Fatalf("mcpServer/oauth/complete failed after token commit: %v", err)
	}
	if complete.Name != "alpha" || complete.Restart || complete.ClientRequired {
		t.Fatalf("complete response = %+v, want alpha success", complete)
	}
	notification := awaitHubNotification(t, client, appwire.NotifyMCPServerOAuthLoginCompleted)
	var notified appwire.NotifyMCPServerOAuthLoginCompletedParams
	if err := json.Unmarshal(notification.Params, &notified); err != nil {
		t.Fatalf("decoding completion notification: %v", err)
	}
	if notified.Name != "alpha" || !notified.Success || notified.Error != "" {
		t.Fatalf("completion notification = %+v, want Success=true matching committed token", notified)
	}
	var overview appwire.SettingsMCPOverview
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview); err != nil {
		t.Fatalf("overview: %v", err)
	}
	if len(overview.Servers) != 1 || overview.Servers[0].OAuthState != "signed_in" {
		t.Fatalf("overview = %+v, want signed_in matching completion outcome", overview.Servers)
	}
	if logBuf.Len() == 0 {
		t.Fatal("expected sanitized warning log for post-commit challenge cleanup failure")
	}
	// Retrying the consumed flow returns an explicit Conflict refusal.
	var retryResp appwire.MCPServerOAuthCompleteResponse
	retryErr := client.Request(context.Background(), appwire.MethodMCPServerOAuthComplete, appwire.MCPServerOAuthCompleteParams{
		Name:        "alpha",
		FlowID:      login.FlowID,
		RedirectURL: redirect,
	}, &retryResp)
	var wire appwire.WireError
	if !errors.As(retryErr, &wire) || wire.Code != appwire.CodeConflict {
		t.Fatalf("retry complete err = %v, want Conflict refusal for consumed flow", retryErr)
	}
	for _, secret := range []string{"issued-access-token-value", "auth-code-cleanup-fail", storeRoot} {
		if strings.Contains(logBuf.String(), secret) {
			t.Fatalf("post-commit warning leaked %q: %s", secret, logBuf.String())
		}
	}
}

func TestHubMCPOAuth_OverviewReflectsNewerSecondIssuerSignIn(t *testing.T) {
	t.Parallel()
	mcpServer := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "multi-issuer-mcp", Version: "v1"}, nil)
	mcpHandler := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server {
		return mcpServer
	}, &mcpsdk.StreamableHTTPOptions{JSONResponse: true})

	var srvURL string
	var endpoint string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			if r.Header.Get("Authorization") == "Bearer tok-b-1" {
				mcpHandler.ServeHTTP(w, r)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srvURL+`/prm"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/prm":
			writeHubJSON(w, http.StatusOK, map[string]any{
				"resource":              endpoint,
				"authorization_servers": []string{srvURL + "/as-a", srvURL + "/as-b"},
				"scopes_supported":      []string{"files:read"},
			})
		case "/.well-known/oauth-authorization-server/as-a":
			writeHubJSON(w, http.StatusOK, map[string]any{
				"issuer":                           srvURL + "/as-a",
				"authorization_endpoint":           srvURL + "/as-a/authorize",
				"token_endpoint":                   srvURL + "/as-a/token",
				"code_challenge_methods_supported": []string{"S256"},
				"authorization_response_iss_parameter_supported": true,
			})
		case "/.well-known/oauth-authorization-server/as-b":
			writeHubJSON(w, http.StatusOK, map[string]any{
				"issuer":                           srvURL + "/as-b",
				"authorization_endpoint":           srvURL + "/as-b/authorize",
				"token_endpoint":                   srvURL + "/as-b/token",
				"code_challenge_methods_supported": []string{"S256"},
				"authorization_response_iss_parameter_supported": true,
			})
		case "/as-a/token":
			writeHubJSON(w, http.StatusOK, map[string]any{
				"access_token": "tok-a", "refresh_token": "ref-a", "token_type": "Bearer", "expires_in": 3600, "scope": "files:read",
			})
		case "/as-b/token":
			writeHubJSON(w, http.StatusOK, map[string]any{
				"access_token": "tok-b-1", "refresh_token": "ref-b-1", "token_type": "Bearer", "expires_in": 3600, "scope": "files:read",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	srvURL = srv.URL
	endpoint = srvURL + "/mcp"

	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir work: %v", err)
	}
	configPath := filepath.Join(root, "mcp.json")
	rawCfg, err := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"multi": map[string]any{
				"type":  "http",
				"url":   endpoint,
				"oauth": map[string]any{"clientId": "multi-client"},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal mcp.json: %v", err)
	}
	if err := os.WriteFile(configPath, rawCfg, 0o600); err != nil {
		t.Fatalf("write mcp.json: %v", err)
	}

	storeRoot := filepath.Join(root, "mcp-oauth")
	controller, err := newHubMCPAuthController(hubcore.WebConfig{
		MCPDiscoveryDir:   workDir,
		MCPConfigPath:     configPath,
		LaunchConfigRoot:  filepath.Join(root, "launch"),
		MCPOAuthStoreRoot: storeRoot,
	})
	if err != nil {
		t.Fatalf("newHubMCPAuthController: %v", err)
	}
	controller.httpClient = srv.Client()
	controller.tokens = mcpauth.NewTokenManager(controller.store, mcpauth.ManagerOptions{HTTPClient: srv.Client()})
	controller.auth.HTTPClient = srv.Client()
	controller.auth.Manager = controller.tokens
	controller.service.HTTPClient = srv.Client()
	controller.service.Manager = controller.tokens

	completeLogin := func(issuer, code string) {
		t.Helper()
		loginResp, err := controller.Login(context.Background(), appwire.MCPServerOAuthLoginParams{
			Name:   "multi",
			CWD:    workDir,
			Issuer: issuer,
		})
		if err != nil {
			t.Fatalf("Login(%s): %v", issuer, err)
		}
		parsedAuth, err := url.Parse(loginResp.AuthURL)
		if err != nil {
			t.Fatalf("parse AuthURL: %v", err)
		}
		redirectURL := loginResp.RedirectURI + "?code=" + code + "&state=" + url.QueryEscape(parsedAuth.Query().Get("state")) + "&iss=" + url.QueryEscape(issuer)
		completeResp, err := controller.Complete(context.Background(), appwire.MCPServerOAuthCompleteParams{
			Name:        "multi",
			FlowID:      loginResp.FlowID,
			RedirectURL: redirectURL,
		})
		if err != nil || completeResp.Restart {
			t.Fatalf("Complete(%s) = (%+v, %v)", issuer, completeResp, err)
		}
	}

	issuerA := srvURL + "/as-a"
	issuerB := srvURL + "/as-b"
	completeLogin(issuerA, "code-a-1")
	completeLogin(issuerA, "code-a-2")
	lock, err := controller.store.AcquireTokenLock(context.Background(), issuerA, endpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock(A): %v", err)
	}
	record, found, err := lock.Load()
	if err != nil || !found {
		lock.Unlock()
		t.Fatalf("Load token record(A) = (%+v, found=%v, err=%v)", record, found, err)
	}
	record.State = mcpauth.TokenStateReauthRequired
	err = lock.Save(record)
	lock.Unlock()
	if err != nil {
		t.Fatalf("mark reauth required(A): %v", err)
	}
	completeLogin(issuerB, "code-b-1")

	overview, err := controller.Overview(context.Background(), appwire.MCPOverviewParams{CWD: workDir})
	if err != nil {
		t.Fatalf("Overview: %v", err)
	}
	if len(overview.Servers) != 1 {
		t.Fatalf("Overview servers = %+v, want 1", overview.Servers)
	}
	entry := overview.Servers[0]
	if entry.Status != "available" || entry.OAuthState != string(mcpauth.AuthStateSignedIn) || entry.Issuer != issuerB {
		t.Fatalf("Overview entry = %+v, want available signed_in for %q", entry, issuerB)
	}
}

func TestHubMCPOAuth_OverviewDistinguishesNeedsAuthFromInsufficientScope(t *testing.T) {
	t.Parallel()
	needsAuthSrv := startHubOAuthTestServer(t, hubOAuthServerOptions{
		allowToken:     "new-issuer-token",
		challengeScope: "files:read",
		prmScopes:      []string{"files:read"},
	})
	reauthSwitchedSrv := startHubOAuthTestServer(t, hubOAuthServerOptions{
		allowToken:     "new-reauth-issuer-token",
		challengeScope: "files:read",
		prmScopes:      []string{"files:read"},
	})
	stepUpSrv := startHubOAuthTestServer(t, hubOAuthServerOptions{
		rejectStatus:      http.StatusForbidden,
		insufficientScope: true,
		challengeScope:    "files:write",
		prmScopes:         []string{"files:read", "files:write"},
	})

	root := t.TempDir()
	workDir := filepath.Join(root, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir work: %v", err)
	}
	configPath := filepath.Join(root, "mcp.json")
	rawCfg, err := json.Marshal(map[string]any{
		"mcpServers": map[string]any{
			"switched":        map[string]any{"type": "http", "url": needsAuthSrv.Endpoint},
			"reauth-switched": map[string]any{"type": "http", "url": reauthSwitchedSrv.Endpoint},
			"stepup":          map[string]any{"type": "http", "url": stepUpSrv.Endpoint},
		},
	})
	if err != nil {
		t.Fatalf("marshal mcp.json: %v", err)
	}
	if err := os.WriteFile(configPath, rawCfg, 0o600); err != nil {
		t.Fatalf("write mcp.json: %v", err)
	}

	storeRoot := filepath.Join(root, "mcp-oauth")
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	// Seed an old OK token under an unadvertised issuer with pending + denied
	// scopes so the live probe gets ErrKindNeedsAuth (401).
	lock1, err := store.AcquireTokenLock(context.Background(), "https://old-issuer.example", needsAuthSrv.Endpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock(switched): %v", err)
	}
	if err := lock1.Save(mcpauth.TokenRecord{
		Version:               1,
		Issuer:                "https://old-issuer.example",
		Endpoint:              needsAuthSrv.Endpoint,
		Resource:              needsAuthSrv.Endpoint,
		TokenEndpoint:         "https://old-issuer.example/token",
		ClientID:              "old-client",
		GrantedScopes:         []string{"files:read"},
		PendingRequiredScopes: []string{"files:write"},
		DeniedScopeSets:       [][]string{{"admin:all"}},
		SignInGeneration:      1,
		AccessToken:           "old-issuer-access",
		State:                 mcpauth.TokenStateOK,
	}); err != nil {
		lock1.Unlock()
		t.Fatalf("Save(switched): %v", err)
	}
	lock1.Unlock()

	// Seed an old reauth_required token under an unadvertised issuer on a second
	// server whose PRM migrated to reauthSwitchedSrv.Issuer.
	reauthEndpoint := reauthSwitchedSrv.Endpoint
	lockReauth, err := store.AcquireTokenLock(context.Background(), "https://old-reauth-issuer.example", reauthEndpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock(reauth-switched): %v", err)
	}
	if err := lockReauth.Save(mcpauth.TokenRecord{
		Version:               1,
		Issuer:                "https://old-reauth-issuer.example",
		Endpoint:              reauthEndpoint,
		Resource:              reauthEndpoint,
		TokenEndpoint:         "https://old-reauth-issuer.example/token",
		ClientID:              "old-reauth-client",
		GrantedScopes:         []string{"files:read"},
		PendingRequiredScopes: []string{"stale:write"},
		DeniedScopeSets:       [][]string{{"admin:all"}},
		SignInGeneration:      1,
		AccessToken:           "old-reauth-access",
		State:                 mcpauth.TokenStateReauthRequired,
	}); err != nil {
		lockReauth.Unlock()
		t.Fatalf("Save(reauth-switched): %v", err)
	}
	lockReauth.Unlock()

	// Seed a valid OK token for stepup's issuer where the probe returns 403 insufficient_scope.
	lock2, err := store.AcquireTokenLock(context.Background(), stepUpSrv.Issuer, stepUpSrv.Endpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock(stepup): %v", err)
	}
	if err := lock2.Save(mcpauth.TokenRecord{
		Version:          1,
		Issuer:           stepUpSrv.Issuer,
		Endpoint:         stepUpSrv.Endpoint,
		Resource:         stepUpSrv.Endpoint,
		TokenEndpoint:    stepUpSrv.URL + "/token",
		ClientID:         "stepup-client",
		GrantedScopes:    []string{"files:read"},
		SignInGeneration: 1,
		AccessToken:      "stepup-access",
		State:            mcpauth.TokenStateOK,
	}); err != nil {
		lock2.Unlock()
		t.Fatalf("Save(stepup): %v", err)
	}
	lock2.Unlock()

	httpClient := newHubMultiTLSClient(t, needsAuthSrv.srv, reauthSwitchedSrv.srv, stepUpSrv.srv)
	controller, err := newHubMCPAuthController(hubcore.WebConfig{
		MCPDiscoveryDir:   workDir,
		MCPConfigPath:     configPath,
		LaunchConfigRoot:  filepath.Join(root, "launch"),
		MCPOAuthStoreRoot: storeRoot,
	})
	if err != nil {
		t.Fatalf("newHubMCPAuthController: %v", err)
	}
	controller.httpClient = httpClient
	controller.tokens = mcpauth.NewTokenManager(controller.store, mcpauth.ManagerOptions{HTTPClient: httpClient})
	controller.auth.HTTPClient = httpClient
	controller.auth.Manager = controller.tokens
	controller.service.HTTPClient = httpClient
	controller.service.Manager = controller.tokens

	overview, err := controller.Overview(context.Background(), appwire.MCPOverviewParams{CWD: workDir})
	if err != nil {
		t.Fatalf("Overview: %v", err)
	}
	byName := make(map[string]appwire.SettingsMCPServerEntry, len(overview.Servers))
	for _, s := range overview.Servers {
		byName[s.Name] = s
	}
	switched := byName["switched"]
	if switched.Status != "needs_auth" || switched.OAuthState != string(mcpauth.AuthStateNeedsAuth) {
		t.Fatalf("switched entry = %+v, want status=needs_auth oauthState=needs_auth (not signed_in)", switched)
	}
	if switched.Issuer != needsAuthSrv.Issuer {
		t.Fatalf("switched Issuer = %q, want migrated %q (must not keep stale old issuer)", switched.Issuer, needsAuthSrv.Issuer)
	}
	if len(switched.GrantedScopes) != 0 || len(switched.DeniedScopeSets) != 0 {
		t.Fatalf("switched kept stale scopes: granted=%v denied=%v, want empty", switched.GrantedScopes, switched.DeniedScopeSets)
	}
	if !slices.Equal(switched.RequiredScopes, []string{"files:read"}) {
		t.Fatalf("switched RequiredScopes = %v, want [files:read] from migrated issuer challenge", switched.RequiredScopes)
	}
	// Grant scopes using the overview row's Issuer and RequiredScopes must succeed.
	grantResp, err := controller.Login(context.Background(), appwire.MCPServerOAuthLoginParams{
		Name:                        "switched",
		CWD:                         workDir,
		ExpectedEndpointFingerprint: switched.EndpointFingerprint,
		Issuer:                      switched.Issuer,
		Scopes:                      switched.RequiredScopes,
	})
	if err != nil {
		t.Fatalf("Grant scopes Login after issuer migration failed: %v", err)
	}
	if grantResp.Issuer != needsAuthSrv.Issuer || !slices.Equal(grantResp.Scopes, []string{"files:read"}) {
		t.Fatalf("Grant scopes Login = %+v, want issuer=%q scopes=[files:read]", grantResp, needsAuthSrv.Issuer)
	}
	reauthSwitched := byName["reauth-switched"]
	if reauthSwitched.OAuthState != string(mcpauth.AuthStateNeedsAuth) || reauthSwitched.Issuer != reauthSwitchedSrv.Issuer || len(reauthSwitched.GrantedScopes) != 0 || len(reauthSwitched.DeniedScopeSets) != 0 || !slices.Equal(reauthSwitched.RequiredScopes, []string{"files:read"}) {
		t.Fatalf("reauth-switched entry = %+v, want needs_auth with migrated issuer and cleared stale scopes", reauthSwitched)
	}
	if got := byName["stepup"]; got.Status != "needs_auth" || got.OAuthState != string(mcpauth.AuthStateSignedIn) || !slices.Contains(got.RequiredScopes, "files:write") {
		t.Fatalf("stepup entry = %+v, want status=needs_auth oauthState=signed_in with RequiredScopes=[files:write]", got)
	}
}

func newHubMultiTLSClient(t *testing.T, srvs ...*httptest.Server) *http.Client {
	t.Helper()
	pool := x509.NewCertPool()
	for _, srv := range srvs {
		pool.AddCert(srv.Certificate())
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

func TestHubMCPOAuth_CompleteLoginClearsStaleChallengeScopes(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	oauth := startHubOAuthTestServer(t, hubOAuthServerOptions{
		allowToken:     "issued-access-token-value",
		challengeScope: "alias:read files:read",
		prmScopes:      []string{"files:read"},
		tokenScope:     "files:read",
	})
	httpClient := trustHubOAuthServers(t, oauth.srv)
	storeRoot := startHubOAuthStoreRoot(t)
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeHubMCPConfig(t, configPath, map[string]map[string]any{
		"alpha": {
			"type":  "http",
			"url":   oauth.Endpoint,
			"oauth": map[string]any{"clientId": "config-client"},
		},
	})
	client := startHubOAuthRPC(t, hubcore.WebConfig{
		MCPOAuthStoreRoot:  storeRoot,
		MCPOAuthHTTPClient: httpClient,
		MCPConfigPath:      configPath,
		MCPDiscoveryDir:    t.TempDir(),
		LaunchConfigRoot:   t.TempDir(),
	})

	// Initial overview probes anonymously, sees 401 with challenge scope "alias:read files:read",
	// and writes the pre-login ChallengeRecord.
	var before appwire.SettingsMCPOverview
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &before); err != nil {
		t.Fatalf("initial overview: %v", err)
	}
	if len(before.Servers) != 1 || !slices.Contains(before.Servers[0].RequiredScopes, "alias:read") {
		t.Fatalf("before overview = %+v, want alias:read in RequiredScopes", before.Servers)
	}

	// Complete login where AS returns canonical scope "files:read" only.
	var login appwire.MCPServerOAuthLoginResponse
	if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{Name: "alpha"}, &login); err != nil {
		t.Fatalf("login: %v", err)
	}
	authURL, err := url.Parse(login.AuthURL)
	if err != nil {
		t.Fatalf("parse authURL: %v", err)
	}
	redirect := login.RedirectURI + "?code=ok-code&state=" + url.QueryEscape(authURL.Query().Get("state")) + "&iss=" + url.QueryEscape(oauth.Issuer)
	var complete appwire.MCPServerOAuthCompleteResponse
	if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthComplete, appwire.MCPServerOAuthCompleteParams{
		Name:        "alpha",
		FlowID:      login.FlowID,
		RedirectURL: redirect,
	}, &complete); err != nil {
		t.Fatalf("complete: %v", err)
	}

	var after appwire.SettingsMCPOverview
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &after); err != nil {
		t.Fatalf("after overview: %v", err)
	}
	if len(after.Servers) != 1 || after.Servers[0].Status != "available" || after.Servers[0].OAuthState != "signed_in" || len(after.Servers[0].RequiredScopes) != 0 {
		t.Fatalf("after overview = %+v, want available signed_in with no stale RequiredScopes", after.Servers)
	}
}

func TestHubMCPOAuth_ChallengeRecordHandoff(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	oauth := startHubOAuthTestServer(t, hubOAuthServerOptions{
		customPRMPath: "/challenge/prm",
		prmScopes:     []string{"read"},
	})
	httpClient := trustHubOAuthServers(t, oauth.srv)
	storeRoot := startHubOAuthStoreRoot(t)
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeHubMCPConfig(t, configPath, map[string]map[string]any{
		"alpha": {
			"type":  "http",
			"url":   oauth.Endpoint,
			"oauth": map[string]any{"clientId": "config-client"},
		},
	})
	client := startHubOAuthRPC(t, hubcore.WebConfig{
		MCPOAuthStoreRoot:  storeRoot,
		MCPOAuthHTTPClient: httpClient,
		MCPConfigPath:      configPath,
		MCPDiscoveryDir:    t.TempDir(),
		LaunchConfigRoot:   t.TempDir(),
	})
	oauthConfig := &mcpauth.Config{ClientID: "config-client"}
	configFingerprint := mcpauth.EndpointFingerprint(oauth.Endpoint, oauthConfig)
	resourceMetadataURL := oauth.URL + "/challenge/prm"
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if err := store.SaveChallenge(mcpauth.ChallengeRecord{
		Version:             1,
		Endpoint:            oauth.Endpoint,
		ConfigFingerprint:   configFingerprint,
		ResourceMetadataURL: resourceMetadataURL,
		Scopes:              []string{"files:write"},
		ObservedAt:          time.Now(),
	}); err != nil {
		t.Fatalf("SaveChallenge: %v", err)
	}

	var login appwire.MCPServerOAuthLoginResponse
	if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{
		Name:                        "alpha",
		ExpectedEndpointFingerprint: configFingerprint,
	}, &login); err != nil {
		t.Fatalf("mcpServer/oauth/login using challenge record: %v", err)
	}
	if login.AuthURL == "" || login.FlowID == "" {
		t.Fatalf("login response = %+v, want yield auth URL and flow", login)
	}
	if !slices.Contains(login.Scopes, "files:write") {
		t.Fatalf("login scopes = %v, want challenge scope files:write", login.Scopes)
	}
	query := hubAuthorizeQuery(t, login.AuthURL)
	if !strings.Contains(query.Get("scope"), "files:write") {
		t.Fatalf("authorize scope = %q, want challenge scope files:write", query.Get("scope"))
	}
	paths := oauth.RequestPaths()
	if !slices.Contains(paths, "/challenge/prm") {
		t.Fatalf("login requests = %v, want the challenge resource_metadata URL", paths)
	}
	for _, path := range paths {
		if strings.HasPrefix(path, "/.well-known/oauth-protected-resource") {
			t.Fatalf("login requests = %v, want no well-known protected-resource route when challenge record supplies resource_metadata", paths)
		}
		if path == "/mcp" {
			t.Fatalf("login requests = %v, want no MCP tool replay during login", paths)
		}
	}

	// An expired challenge record is ignored: discovery falls back to the
	// well-known route, which this server does not serve.
	oauth.ResetRequests()
	if err := store.SaveChallenge(mcpauth.ChallengeRecord{
		Version:             1,
		Endpoint:            oauth.Endpoint,
		ConfigFingerprint:   configFingerprint,
		ResourceMetadataURL: resourceMetadataURL,
		Scopes:              []string{"files:write"},
		ObservedAt:          time.Now().Add(-20 * time.Minute),
	}); err != nil {
		t.Fatalf("SaveChallenge expired: %v", err)
	}
	var expired appwire.MCPServerOAuthLoginResponse
	if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{Name: "alpha"}, &expired); err == nil {
		t.Fatal("login succeeded using an expired challenge record")
	}
	if paths := oauth.RequestPaths(); slices.Contains(paths, "/challenge/prm") {
		t.Fatalf("login requests = %v, want expired challenge record ignored", paths)
	}

	// A challenge record bound to a different configuration fingerprint is
	// ignored too.
	oauth.ResetRequests()
	if err := store.SaveChallenge(mcpauth.ChallengeRecord{
		Version:             1,
		Endpoint:            oauth.Endpoint,
		ConfigFingerprint:   "different-config-fingerprint",
		ResourceMetadataURL: resourceMetadataURL,
		Scopes:              []string{"files:write"},
		ObservedAt:          time.Now(),
	}); err != nil {
		t.Fatalf("SaveChallenge changed config: %v", err)
	}
	var changed appwire.MCPServerOAuthLoginResponse
	if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogin, appwire.MCPServerOAuthLoginParams{Name: "alpha"}, &changed); err == nil {
		t.Fatal("login succeeded using a challenge record for another configuration")
	}
	if paths := oauth.RequestPaths(); slices.Contains(paths, "/challenge/prm") {
		t.Fatalf("login requests = %v, want config-changed challenge record ignored", paths)
	}
}

func TestHubMCPOAuth_LogoutRefusesStaleFingerprint(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	serverA := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
	serverB := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
	httpClient := trustHubOAuthServers(t, serverA.srv, serverB.srv)
	storeRoot := startHubOAuthStoreRoot(t)
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	serverConfig := func(endpoint string) map[string]map[string]any {
		return map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   endpoint,
				"oauth": map[string]any{"clientId": "config-client"},
			},
		}
	}
	writeHubMCPConfig(t, configPath, serverConfig(serverA.Endpoint))
	tokenFor := func(server *hubOAuthTestServer, accessToken string) mcpauth.TokenRecord {
		return mcpauth.TokenRecord{
			Version:          1,
			Issuer:           server.URL,
			Endpoint:         server.Endpoint,
			Resource:         server.Endpoint,
			TokenEndpoint:    server.URL + "/token",
			ClientID:         "config-client",
			ClientSource:     mcpauth.ClientSourceConfig,
			RedirectURI:      mcpauth.DefaultRedirectURI,
			RequestedScopes:  []string{"read"},
			GrantedScopes:    []string{"read"},
			SignInGeneration: 1,
			AccessToken:      accessToken,
			TokenType:        "Bearer",
			State:            mcpauth.TokenStateOK,
		}
	}
	seedHubOAuthToken(t, storeRoot, tokenFor(serverA, "endpoint-a-access-token"))
	seedHubOAuthToken(t, storeRoot, tokenFor(serverB, "endpoint-b-access-token"))
	client := startHubOAuthRPC(t, hubcore.WebConfig{
		MCPOAuthStoreRoot:  storeRoot,
		MCPOAuthHTTPClient: httpClient,
		MCPConfigPath:      configPath,
		MCPDiscoveryDir:    t.TempDir(),
		LaunchConfigRoot:   t.TempDir(),
	})
	var overview appwire.SettingsMCPOverview
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &overview); err != nil {
		t.Fatalf("evener/mcp/overview: %v", err)
	}
	rowA, ok := findHubMCPOverviewRow(overview, "alpha")
	if !ok || rowA.EndpointFingerprint == "" || rowA.LogoutEndpointFingerprint == "" {
		t.Fatalf("overview rows = %+v, want alpha with endpoint fingerprints", overview.Servers)
	}

	// Repoint the name to endpoint B; endpoint A's row is now stale.
	writeHubMCPConfig(t, configPath, serverConfig(serverB.Endpoint))
	var refused appwire.MCPServerOAuthLogoutResponse
	err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogout, appwire.MCPServerOAuthLogoutParams{
		Name:                        "alpha",
		ExpectedEndpointFingerprint: rowA.LogoutEndpointFingerprint,
	}, &refused)
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("stale logout error = %T %v, want appwire.WireError", err, err)
	}
	data, ok := appwire.DecodedErrorData(wire.Data)
	if !ok || data.EvenerErrorInfo != appwire.ErrorEndpointConflict {
		t.Fatalf("stale logout error info = %#v, want %s", wire.Data, appwire.ErrorEndpointConflict)
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if records, err := store.ListTokens(serverB.Endpoint); err != nil || len(records) != 1 {
		t.Fatalf("endpoint B tokens after stale refusal = %+v, err=%v; want one untouched record", records, err)
	}
	if records, err := store.ListTokens(serverA.Endpoint); err != nil || len(records) != 1 {
		t.Fatalf("endpoint A tokens after stale refusal = %+v, err=%v; want one untouched record", records, err)
	}

	// The refreshed overview row for endpoint B matches, so logout removes it
	// and leaves endpoint A's record alone.
	var refreshed appwire.SettingsMCPOverview
	if err := client.Request(context.Background(), appwire.MethodEvenerMCPOverview, appwire.MCPOverviewParams{}, &refreshed); err != nil {
		t.Fatalf("refreshed evener/mcp/overview: %v", err)
	}
	rowB, ok := findHubMCPOverviewRow(refreshed, "alpha")
	if !ok || rowB.EndpointFingerprint == "" || rowB.LogoutEndpointFingerprint == "" || rowB.LogoutEndpointFingerprint == rowA.LogoutEndpointFingerprint {
		t.Fatalf("refreshed overview alpha row = %+v, want a new endpoint fingerprint", rowB)
	}
	var logout appwire.MCPServerOAuthLogoutResponse
	if err := client.Request(context.Background(), appwire.MethodMCPServerOAuthLogout, appwire.MCPServerOAuthLogoutParams{
		Name:                        "alpha",
		ExpectedEndpointFingerprint: rowB.LogoutEndpointFingerprint,
	}, &logout); err != nil {
		t.Fatalf("matching logout: %v", err)
	}
	if !logout.Removed {
		t.Fatalf("matching logout = %+v, want removed", logout)
	}
	if records, err := store.ListTokens(serverB.Endpoint); err != nil || len(records) != 0 {
		t.Fatalf("endpoint B tokens after logout = %+v, err=%v; want none", records, err)
	}
	if records, err := store.ListTokens(serverA.Endpoint); err != nil || len(records) != 1 {
		t.Fatalf("endpoint A tokens after endpoint B logout = %+v, err=%v; want one untouched record", records, err)
	}
}

func findHubMCPOverviewRow(overview appwire.SettingsMCPOverview, name string) (appwire.SettingsMCPServerEntry, bool) {
	for _, row := range overview.Servers {
		if row.Name == name {
			return row, true
		}
	}
	return appwire.SettingsMCPServerEntry{}, false
}

func TestHubMCPOAuth_RemoteForwarding(t *testing.T) {
	t.Run("forwards all four methods without touching local store", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("EVENER_NO_USER_SKILLS", "")
		local := startHubOAuthTestServer(t, hubOAuthServerOptions{prmScopes: []string{"read"}})
		httpClient := trustHubOAuthServers(t, local.srv)
		storeRoot := startHubOAuthStoreRoot(t)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeHubMCPConfig(t, configPath, map[string]map[string]any{
			"local-server": {
				"type":  "http",
				"url":   local.Endpoint,
				"oauth": map[string]any{"clientId": "config-client"},
			},
		})
		seedHubOAuthToken(t, storeRoot, mcpauth.TokenRecord{
			Version:          1,
			Issuer:           local.URL,
			Endpoint:         local.Endpoint,
			Resource:         local.Endpoint,
			TokenEndpoint:    local.URL + "/token",
			ClientID:         "config-client",
			ClientSource:     mcpauth.ClientSourceConfig,
			RedirectURI:      mcpauth.DefaultRedirectURI,
			RequestedScopes:  []string{"read"},
			GrantedScopes:    []string{"read"},
			SignInGeneration: 1,
			AccessToken:      "local-access-token",
			TokenType:        "Bearer",
			State:            mcpauth.TokenStateOK,
		})

		remote, calls, _ := scriptedAdminRemote(t, func(method string, _ json.RawMessage) hostAdminReply {
			return hostAdminReply{result: map[string]any{"forwarded": method}}
		}, true)
		sources, hosts := scriptedRemoteHost(t, remote, true)
		server := newHubAppServer(testWebConfig(t, hubcore.WebConfig{
			MCPOAuthStoreRoot:  storeRoot,
			MCPOAuthHTTPClient: httpClient,
			MCPConfigPath:      configPath,
			MCPDiscoveryDir:    t.TempDir(),
			LaunchConfigRoot:   t.TempDir(),
			RemoteHostRegistry: hosts,
		}), sources)
		wire := httptest.NewServer(http.HandlerFunc(server.ServeWebSocket))
		t.Cleanup(wire.Close)
		client := dialHubRPC(t, wire)
		t.Cleanup(func() { _ = client.Close() })
		mustInitializeHubClient(t, client)

		before := snapshotHubTree(t, storeRoot)
		methods := []string{
			appwire.MethodEvenerMCPOverview,
			appwire.MethodMCPServerOAuthLogin,
			appwire.MethodMCPServerOAuthComplete,
			appwire.MethodMCPServerOAuthLogout,
		}
		requested := map[string]string{}
		for _, method := range methods {
			params, err := json.Marshal(map[string]string{"name": "local-server", "requested": method})
			if err != nil {
				t.Fatalf("marshal params for %s: %v", method, err)
			}
			requested[method] = string(params)
			var out json.RawMessage
			if err := client.Request(context.Background(), appwire.MethodEvenerHostRequest, appwire.HostRequestParams{
				Host:   "m4",
				Method: method,
				Params: params,
			}, &out); err != nil {
				t.Fatalf("forwarded %s: %v", method, err)
			}
			var result struct {
				Forwarded string `json:"forwarded"`
			}
			if err := json.Unmarshal(out, &result); err != nil {
				t.Fatalf("decode %s result: %v", method, err)
			}
			if result.Forwarded != method {
				t.Fatalf("%s result = %+v, want remote answer for %s", method, result, method)
			}
		}
		forwarded := calls()
		for _, method := range methods {
			index := slices.IndexFunc(forwarded, func(call hostAdminCall) bool { return call.method == method })
			if index < 0 {
				t.Fatalf("remote never received %s; calls = %+v", method, forwarded)
			}
			if string(forwarded[index].params) != requested[method] {
				t.Fatalf("forwarded %s params = %s, want %s", method, forwarded[index].params, requested[method])
			}
		}
		after := snapshotHubTree(t, storeRoot)
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("remote forwarding touched the local store:\nbefore=%+v\nafter=%+v", before, after)
		}
	})

	t.Run("mutations use outcome-unknown path while overview stays a read", func(t *testing.T) {
		readController, _, _ := scriptedHostAdmin(t, true, func(string, json.RawMessage) hostAdminReply {
			return hostAdminReply{closeConn: true}
		})
		_, err := readController.Request(context.Background(), appwire.HostRequestParams{
			Host:   "m4",
			Method: appwire.MethodEvenerMCPOverview,
		})
		var readWire appwire.WireError
		if !errors.As(err, &readWire) {
			t.Fatalf("overview lost response error = %T %v, want appwire.WireError", err, err)
		}
		readData, ok := readWire.Data.(appwire.ErrorData)
		if !ok || readWire.Code != appwire.CodeUnavailable || readData.EvenerErrorInfo != appwire.ErrorSessionUnavailable {
			t.Fatalf("overview lost response = code %d data %#v, want sessionUnavailable", readWire.Code, readWire.Data)
		}

		for _, method := range []string{
			appwire.MethodMCPServerOAuthLogin,
			appwire.MethodMCPServerOAuthComplete,
			appwire.MethodMCPServerOAuthLogout,
		} {
			mutateController, _, _ := scriptedHostAdmin(t, true, func(string, json.RawMessage) hostAdminReply {
				return hostAdminReply{closeConn: true}
			})
			_, err := mutateController.Request(context.Background(), appwire.HostRequestParams{
				Host:   "m4",
				Method: method,
			})
			var wire appwire.WireError
			if !errors.As(err, &wire) {
				t.Fatalf("%s lost response error = %T %v, want appwire.WireError", method, err, err)
			}
			data, ok := wire.Data.(appwire.ErrorData)
			if !ok || data.EvenerErrorInfo != appwire.ErrorMutationOutcomeUnknown {
				t.Fatalf("%s lost response = code %d data %#v, want mutationOutcomeUnknown", method, wire.Code, wire.Data)
			}
		}
	})

	t.Run("completion notification relays through host notification", func(t *testing.T) {
		client, _, emit := newScriptedAdminClient(t, func(string, json.RawMessage) hostAdminReply {
			return okReply()
		})
		source := appsource.NewRemoteHubSource("m4", nil, func(context.Context, string) (*appwire.Client, error) {
			return client, nil
		})
		source.SetHostOnline(func() bool { return true })
		sources := appsource.NewRegistry()
		hosts, err := hostreg.New([]hostreg.Host{{Name: "m4", SSH: "m4.example"}})
		if err != nil {
			t.Fatalf("hostreg.New: %v", err)
		}
		recorder := newRecordingBroadcaster()
		controller := newHubHostAdminController(recorder, hosts, sources)
		controller.start(t.Context())

		sources.Add(source)
		waitHostSubscribers(t, source, 1)
		emit(appwire.NotifyMCPServerOAuthLoginCompleted, appwire.NotifyMCPServerOAuthLoginCompletedParams{
			Name:    "alpha",
			Success: true,
		})
		testwait.Until(t, "the completion notification to relay through evener/host/notification", func() bool {
			for _, broadcast := range recorder.broadcasts() {
				if broadcast.method != appwire.NotifyEvenerHostNotification {
					continue
				}
				if params, ok := broadcast.params.(appwire.HostNotificationParams); ok && params.Method == appwire.NotifyMCPServerOAuthLoginCompleted {
					return true
				}
			}
			return false
		})
		var wrapped *appwire.HostNotificationParams
		for _, broadcast := range recorder.broadcasts() {
			if broadcast.method != appwire.NotifyEvenerHostNotification {
				continue
			}
			params, ok := broadcast.params.(appwire.HostNotificationParams)
			if ok && params.Method == appwire.NotifyMCPServerOAuthLoginCompleted {
				copied := params
				wrapped = &copied
				break
			}
		}
		if wrapped == nil || wrapped.Host != "m4" {
			t.Fatalf("host notification broadcast = %+v, want wrapped m4 completion notification", recorder.broadcasts())
		}
		var inner appwire.NotifyMCPServerOAuthLoginCompletedParams
		raw, err := json.Marshal(wrapped.Params)
		if err != nil {
			t.Fatalf("marshal wrapped params: %v", err)
		}
		if err := json.Unmarshal(raw, &inner); err != nil {
			t.Fatalf("unmarshal wrapped params: %v", err)
		}
		if inner.Name != "alpha" || !inner.Success {
			t.Fatalf("wrapped completion payload = %+v, want alpha success", inner)
		}
	})
}

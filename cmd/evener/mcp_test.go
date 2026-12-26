package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/internal/testwait"
)

func TestMCPCommandDispatchAndHelp(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	workDir := t.TempDir()

	var stdout, stderr bytes.Buffer
	handled, label, err := dispatchCLICommand(
		[]string{"mcp", "status", "--dir", workDir, "--state-dir", stateDir},
		strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("dispatchCLICommand status error = %v (stderr=%s)", err, stderr.String())
	}
	if !handled || label != "evener mcp" {
		t.Fatalf("handled = %t, label = %q; want the mcp group", handled, label)
	}
	if stderr.Len() != 0 {
		t.Fatalf("status stderr = %q, want empty", stderr.String())
	}

	var help bytes.Buffer
	printRunCommands(&help)
	found := false
	for line := range strings.SplitSeq(help.String(), "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == "mcp" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("top-level command help does not list mcp:\n%s", help.String())
	}

	for _, args := range [][]string{nil, {"help"}, {"-h"}, {"--help"}} {
		var out, errOut bytes.Buffer
		if err := runMCP(args, strings.NewReader(""), &out, &errOut); err != nil {
			t.Fatalf("runMCP(%v) error = %v", args, err)
		}
		if out.Len() != 0 {
			t.Fatalf("runMCP(%v) stdout = %q, want empty", args, out.String())
		}
		for _, token := range []string{"mcp", "status", "login", "logout"} {
			if !strings.Contains(errOut.String(), token) {
				t.Fatalf("runMCP(%v) usage does not mention %q:\n%s", args, token, errOut.String())
			}
		}
	}

	for _, command := range []string{"status", "login", "logout"} {
		var out, errOut bytes.Buffer
		err := runMCP([]string{command, "--help"}, strings.NewReader(""), &out, &errOut)
		if !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("runMCP(%s --help) error = %v, want flag.ErrHelp", command, err)
		}
		if errOut.Len() == 0 {
			t.Fatalf("%s --help produced no usage output", command)
		}
	}

	// The shared and login-only flags parse; --redirect-url is not defined.
	for _, args := range [][]string{
		{"status", "--dir", workDir, "--state-dir", stateDir, "--mcp-config", "x", "--mcp", "name:cmd", "--plugin-dir", "d", "--plugin-root", "r", "--enabled-plugins=alpha", "--help"},
		{"login", "--client-id", "client", "--no-browser", "--scope", "read", "--scope", "write", "--help"},
		{"logout", "--all", "--state-dir", stateDir, "--help"},
	} {
		var out, errOut bytes.Buffer
		if err := runMCP(args, strings.NewReader(""), &out, &errOut); !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("runMCP(%v) error = %v, want flag.ErrHelp after parsing flags", args, err)
		}
	}
	var interactiveOut, interactiveErr bytes.Buffer
	err = runMCP([]string{"login", "--redirect-url", "http://127.0.0.1:18901/mcp-oauth/callback", "--no-browser", "alpha"},
		strings.NewReader(""), &interactiveOut, &interactiveErr)
	if err == nil {
		t.Fatal("login accepted the undefined --redirect-url flag")
	}

	var unknownOut, unknownErr bytes.Buffer
	err = runMCP([]string{"frobnicate"}, strings.NewReader(""), &unknownOut, &unknownErr)
	var unknown *unknownSubcommandError
	if !errors.As(err, &unknown) || unknown.group != "mcp" || unknown.name != "frobnicate" {
		t.Fatalf("unknown subcommand error = %v, want unknownSubcommandError for mcp/frobnicate", err)
	}
}

// mcpSyncBuffer collects command output written from another goroutine.
type mcpSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *mcpSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *mcpSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// mcpCompleteFieldValues returns the values of every newline-terminated
// key=value line for key, ignoring any trailing partial write.
func mcpCompleteFieldValues(out, key string) []string {
	normalized := strings.ReplaceAll(out, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) > 0 {
		lines = lines[:len(lines)-1]
	}
	prefix := key + "="
	var values []string
	for _, line := range lines {
		if value, ok := strings.CutPrefix(line, prefix); ok {
			values = append(values, strings.TrimSpace(value))
		}
	}
	return values
}

func waitForMCPField(t *testing.T, buf *mcpSyncBuffer, key string) string {
	t.Helper()
	testwait.Until(t, "complete "+key+"= line", func() bool {
		return len(mcpCompleteFieldValues(buf.String(), key)) > 0
	})
	return mcpCompleteFieldValues(buf.String(), key)[0]
}

func waitForMCPFields(t *testing.T, buf *mcpSyncBuffer, keys ...string) map[string]string {
	t.Helper()
	fields := make(map[string]string, len(keys))
	for _, key := range keys {
		fields[key] = waitForMCPField(t, buf, key)
	}
	return fields
}

func waitForMCPFieldOccurrences(t *testing.T, buf *mcpSyncBuffer, key string, count int) []string {
	t.Helper()
	testwait.Until(t, fmt.Sprintf("%d complete %s= lines", count, key), func() bool {
		return len(mcpCompleteFieldValues(buf.String(), key)) >= count
	})
	return mcpCompleteFieldValues(buf.String(), key)
}

func waitForMCPChannel(t *testing.T, what string, ch <-chan error) error {
	t.Helper()
	timer := time.NewTimer(testwait.Budget(t))
	defer timer.Stop()
	select {
	case err := <-ch:
		return err
	case <-timer.C:
		t.Fatalf("still waiting for %s", what)
		return nil
	}
}

func waitForMCPSignal(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	timer := time.NewTimer(testwait.Budget(t))
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("still waiting for %s", what)
	}
}

func assertNoMCPSecretLeak(t *testing.T, label, output string, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if strings.Contains(output, secret) {
			t.Fatalf("%s leaked %q:\n%s", label, secret, output)
		}
	}
}

func parseMCPFields(t *testing.T, out string) map[string]string {
	t.Helper()
	fields := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("protocol line %q is not key=value\n%s", line, out)
		}
		fields[key] = value
	}
	return fields
}

func parseMCPStatusOutput(t *testing.T, out string) (map[string]map[string]string, []string) {
	t.Helper()
	rows := map[string]map[string]string{}
	var names []string
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := map[string]string{}
		for token := range strings.FieldsSeq(line) {
			key, value, ok := strings.Cut(token, "=")
			if !ok {
				t.Fatalf("status token %q is not key=value\n%s", token, out)
			}
			fields[key] = value
		}
		name := fields["name"]
		if name == "" {
			t.Fatalf("status line has no name:\n%s", out)
		}
		decodedName, err := url.QueryUnescape(name)
		if err != nil {
			t.Fatalf("status name %q is not URL query-escaped: %v\n%s", name, err, out)
		}
		fields["name"] = decodedName
		name = decodedName
		rows[name] = fields
		names = append(names, name)
	}
	return rows, names
}

func parseMCPWarning(t *testing.T, stderr string) (string, bool) {
	t.Helper()
	for line := range strings.SplitSeq(strings.ReplaceAll(stderr, "\r\n", "\n"), "\n") {
		if value, ok := strings.CutPrefix(line, "warning="); ok {
			return value, true
		}
	}
	return "", false
}

func writeMCPConfigFile(t *testing.T, path string, servers map[string]map[string]any) {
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

func mcpTestTokenRecord(issuer, endpoint string) mcpauth.TokenRecord {
	expiry := time.Now().Add(time.Hour)
	return mcpauth.TokenRecord{
		Version:                 1,
		Issuer:                  issuer,
		Endpoint:                endpoint,
		Resource:                endpoint,
		TokenEndpoint:           issuer + "/token",
		TokenEndpointAuthMethod: "none",
		RevocationAuthMethod:    "none",
		ClientID:                "config-client",
		ClientSource:            mcpauth.ClientSourceConfig,
		RedirectURI:             mcpauth.DefaultRedirectURI,
		RequestedScopes:         []string{"read"},
		GrantedScopes:           []string{"read"},
		SignInGeneration:        1,
		AccessToken:             "stored-access-secret",
		TokenType:               "Bearer",
		Expiry:                  &expiry,
		State:                   mcpauth.TokenStateOK,
	}
}

func seedMCPTokenRecord(t *testing.T, storeRoot string, record mcpauth.TokenRecord) {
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

func mcpCanonicalEndpoint(t *testing.T, raw string) string {
	t.Helper()
	endpoint, err := mcpauth.CanonicalEndpoint(raw)
	if err != nil {
		t.Fatalf("mcpauth.CanonicalEndpoint(%q): %v", raw, err)
	}
	return endpoint
}

func installMCPTestPlugin(t *testing.T, mgr *plugins.Manager, name string, enabled bool, mcpServers map[string]map[string]any) string {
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

func writeMCPExplicitPlugin(t *testing.T, name string, mcpServers map[string]map[string]any) string {
	t.Helper()
	pluginDir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatalf("creating explicit plugin manifest directory: %v", err)
	}
	manifest, err := json.Marshal(map[string]any{"name": name, "version": "1.0.0"})
	if err != nil {
		t.Fatalf("marshaling explicit plugin manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"), manifest, 0o644); err != nil {
		t.Fatalf("writing explicit plugin manifest: %v", err)
	}
	mcpConfig, err := json.Marshal(map[string]any{"mcpServers": mcpServers})
	if err != nil {
		t.Fatalf("marshaling explicit plugin MCP config: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".mcp.json"), mcpConfig, 0o644); err != nil {
		t.Fatalf("writing explicit plugin MCP config: %v", err)
	}
	return pluginDir
}

// mcpOAuthTestOptions configures a local TLS OAuth authorization server whose
// MCP endpoint speaks the real MCP streamable HTTP transport.
type mcpOAuthTestOptions struct {
	requireAuth          bool
	challengeScope       string
	prmScopes            []string
	registrationEndpoint bool
	revocationStatus     int
	revocationBody       string
	expectedClientID     string
	expectedClientSecret string
}

type mcpOAuthAuthCode struct {
	challenge   string
	redirectURI string
	clientID    string
	scope       string
	resource    string
}

type mcpOAuthRecordedRequest struct {
	Method string
	Path   string
	Header http.Header
	Form   url.Values
	Body   []byte
}

// mcpOAuthTestServer hosts a real MCP streamable HTTP endpoint plus OAuth
// protected-resource, authorization-server, token, and revocation routes.
type mcpOAuthTestServer struct {
	t        *testing.T
	srv      *httptest.Server
	URL      string
	Endpoint string
	opts     mcpOAuthTestOptions
	mcp      http.Handler

	mu       sync.Mutex
	accepted map[string]bool
	codes    map[string]mcpOAuthAuthCode
	codeSeq  int
	requests []mcpOAuthRecordedRequest
}

func startMCPOAuthTestServer(t *testing.T, opts mcpOAuthTestOptions) *mcpOAuthTestServer {
	t.Helper()
	mcpServer := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "mcp-cli-test", Version: "v1"}, nil)
	s := &mcpOAuthTestServer{
		t:        t,
		opts:     opts,
		mcp:      mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return mcpServer }, &mcpsdk.StreamableHTTPOptions{JSONResponse: true}),
		accepted: map[string]bool{},
		codes:    map[string]mcpOAuthAuthCode{},
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(s.handle))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	s.srv = srv
	s.URL = srv.URL
	s.Endpoint = srv.URL + "/mcp"
	t.Cleanup(srv.Close)
	return s
}

func (s *mcpOAuthTestServer) acceptToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accepted[token] = true
}

func (s *mcpOAuthTestServer) prmPath() string {
	return "/.well-known/oauth-protected-resource/mcp"
}

func (s *mcpOAuthTestServer) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(body))
	form, _ := url.ParseQuery(r.URL.RawQuery)
	if r.Method == http.MethodPost && strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		if bodyForm, err := url.ParseQuery(string(body)); err == nil {
			maps.Copy(form, bodyForm)
		}
	}
	s.mu.Lock()
	s.requests = append(s.requests, mcpOAuthRecordedRequest{
		Method: r.Method,
		Path:   r.URL.Path,
		Header: r.Header.Clone(),
		Form:   form,
		Body:   append([]byte(nil), body...),
	})
	s.mu.Unlock()

	switch r.URL.Path {
	case "/mcp":
		s.handleMCP(w, r)
	case s.prmPath():
		writeMCPJSON(w, http.StatusOK, map[string]any{
			"resource":              s.Endpoint,
			"authorization_servers": []string{s.URL},
			"scopes_supported":      s.opts.prmScopes,
		})
	case "/.well-known/oauth-authorization-server":
		meta := map[string]any{
			"issuer":                           s.URL,
			"authorization_endpoint":           s.URL + "/authorize",
			"token_endpoint":                   s.URL + "/token",
			"revocation_endpoint":              s.URL + "/revoke",
			"code_challenge_methods_supported": []string{"S256"},
			"authorization_response_iss_parameter_supported": true,
			"token_endpoint_auth_methods_supported":          []string{"none", "client_secret_basic", "client_secret_post"},
			"revocation_endpoint_auth_methods_supported":     []string{"none", "client_secret_basic", "client_secret_post"},
		}
		if s.opts.registrationEndpoint {
			meta["registration_endpoint"] = s.URL + "/register"
		}
		writeMCPJSON(w, http.StatusOK, meta)
	case "/authorize":
		s.handleAuthorize(w, r)
	case "/token":
		s.handleToken(w, r)
	case "/revoke":
		s.handleRevoke(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *mcpOAuthTestServer) handleMCP(w http.ResponseWriter, r *http.Request) {
	if s.opts.requireAuth {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		s.mu.Lock()
		accepted := s.accepted[token]
		s.mu.Unlock()
		if !ok || !accepted {
			challenge := `Bearer resource_metadata="` + s.URL + s.prmPath() + `"`
			if s.opts.challengeScope != "" {
				challenge += `, scope="` + s.opts.challengeScope + `"`
			}
			w.Header().Set("WWW-Authenticate", challenge)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}
	s.mcp.ServeHTTP(w, r)
}

func (s *mcpOAuthTestServer) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("response_type") != "code" || q.Get("client_id") == "" || q.Get("redirect_uri") == "" ||
		q.Get("state") == "" || q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256" ||
		q.Get("resource") != s.Endpoint {
		http.Error(w, "invalid authorization request", http.StatusBadRequest)
		return
	}
	redirect, err := url.Parse(q.Get("redirect_uri"))
	if err != nil {
		http.Error(w, "invalid redirect URI", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.codeSeq++
	code := fmt.Sprintf("auth-code-%d", s.codeSeq)
	s.codes[code] = mcpOAuthAuthCode{
		challenge:   q.Get("code_challenge"),
		redirectURI: q.Get("redirect_uri"),
		clientID:    q.Get("client_id"),
		scope:       q.Get("scope"),
		resource:    q.Get("resource"),
	}
	s.mu.Unlock()
	query := redirect.Query()
	query.Set("code", code)
	query.Set("state", q.Get("state"))
	query.Set("iss", s.URL)
	redirect.RawQuery = query.Encode()
	w.Header().Set("Location", redirect.String())
	w.WriteHeader(http.StatusFound)
}

func (s *mcpOAuthTestServer) handleToken(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	clientID, clientSecret, hasBasic := r.BasicAuth()
	if !hasBasic {
		clientID = r.PostFormValue("client_id")
		clientSecret = r.PostFormValue("client_secret")
	}
	if s.opts.expectedClientID != "" && clientID != s.opts.expectedClientID {
		writeMCPTokenError(w, "invalid_client", 401)
		return
	}
	if s.opts.expectedClientSecret != "" && clientSecret != s.opts.expectedClientSecret {
		writeMCPTokenError(w, "invalid_client", 401)
		return
	}
	if r.PostFormValue("grant_type") != "authorization_code" {
		writeMCPTokenError(w, "unsupported_grant_type", 400)
		return
	}
	code := r.PostFormValue("code")
	s.mu.Lock()
	authorized, ok := s.codes[code]
	s.mu.Unlock()
	if !ok || clientID != authorized.clientID {
		writeMCPTokenError(w, "invalid_grant", 400)
		return
	}
	sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != authorized.challenge ||
		r.PostFormValue("redirect_uri") != authorized.redirectURI ||
		r.PostFormValue("resource") != authorized.resource {
		writeMCPTokenError(w, "invalid_grant", 400)
		return
	}
	accessToken := "issued-access-token-value"
	s.acceptToken(accessToken)
	payload := map[string]any{
		"access_token":  accessToken,
		"token_type":    "Bearer",
		"expires_in":    3600,
		"refresh_token": "issued-refresh-token-value",
	}
	if authorized.scope != "" {
		payload["scope"] = authorized.scope
	}
	writeMCPJSON(w, http.StatusOK, payload)
}

func (s *mcpOAuthTestServer) handleRevoke(w http.ResponseWriter, _ *http.Request) {
	if s.opts.revocationStatus != 0 && s.opts.revocationStatus != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(s.opts.revocationStatus)
		_, _ = io.WriteString(w, s.opts.revocationBody)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *mcpOAuthTestServer) RequestsFor(path string) []mcpOAuthRecordedRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []mcpOAuthRecordedRequest
	for _, request := range s.requests {
		if request.Path == path {
			out = append(out, request)
		}
	}
	return out
}

func writeMCPTokenError(w http.ResponseWriter, code string, status int) {
	writeMCPJSON(w, status, map[string]string{
		"error":             code,
		"error_description": "RAW-AS-DESCRIPTION-secret",
	})
}

func writeMCPJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// authorizeMCPURL sends the authorize URL to the scripted authorization
// endpoint and returns the redirect URL it issues.
func authorizeMCPURL(t *testing.T, server *mcpOAuthTestServer, authURL string) string {
	t.Helper()
	base := server.srv.Client()
	client := *base
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Get(authURL)
	if err != nil {
		t.Fatalf("GET authorize URL: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("authorize status = %d, body = %s", resp.StatusCode, body)
	}
	location := resp.Header.Get("Location")
	if location == "" {
		t.Fatal("authorize redirect has no Location")
	}
	return location
}

func trustMCPTestServers(t *testing.T, servers ...*mcpOAuthTestServer) {
	t.Helper()
	pool := x509.NewCertPool()
	for _, server := range servers {
		cert := server.srv.Certificate()
		if cert == nil {
			t.Fatalf("test TLS server %s has no certificate", server.URL)
		}
		pool.AddCert(cert)
	}
	trustMCPTestPool(t, pool)
}

// trustMCPTestPool injects a test CA into http.DefaultTransport for the test.
// Tests using it must not run in parallel because http.DefaultTransport is
// process-wide.
func trustMCPTestPool(t *testing.T, pool *x509.CertPool) {
	t.Helper()
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		t.Fatalf("http.DefaultTransport = %T, want *http.Transport", http.DefaultTransport)
	}
	transport := base.Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	previous := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() {
		http.DefaultTransport = previous
		transport.CloseIdleConnections()
	})
}

func installMCPTestCATransport(caPEM []byte) error {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return errors.New("test CA PEM did not parse")
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return fmt.Errorf("http.DefaultTransport = %T, want *http.Transport", http.DefaultTransport)
	}
	transport := base.Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	http.DefaultTransport = transport
	return nil
}

func writeMCPTestCAFile(t *testing.T, server *mcpOAuthTestServer) string {
	t.Helper()
	cert := server.srv.Certificate()
	if cert == nil {
		t.Fatalf("test TLS server %s has no certificate", server.URL)
	}
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	path := filepath.Join(t.TempDir(), "test-ca.pem")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("writing test CA: %v", err)
	}
	return path
}

func TestMCPStatusResolvesAndReports(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state and the
	// test injects its TLS CA into http.DefaultTransport.
	gated := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, challengeScope: "files:read", prmScopes: []string{"read", "files:read"}})
	reauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, prmScopes: []string{"read"}})
	refreshing := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, prmScopes: []string{"read"}})
	pending := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, prmScopes: []string{"read", "files:write"}})
	static := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, prmScopes: []string{"read"}})
	fromLaunch := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	pluginRemote := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	explicitExtra := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	localOnly := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	trustMCPTestServers(t, gated, reauth, refreshing, pending, static, fromLaunch, pluginRemote, explicitExtra, localOnly)

	static.acceptToken("static-header-secret")
	pending.acceptToken("stored-access-secret")

	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("EVENER_NO_USER_SKILLS", "")

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")

	reauthRecord := mcpTestTokenRecord(reauth.URL, mcpCanonicalEndpoint(t, reauth.Endpoint))
	reauthRecord.AccessToken = "reauth-stale-secret"
	reauthRecord.State = mcpauth.TokenStateReauthRequired
	seedMCPTokenRecord(t, storeRoot, reauthRecord)

	refreshingRecord := mcpTestTokenRecord(refreshing.URL, mcpCanonicalEndpoint(t, refreshing.Endpoint))
	refreshingRecord.AccessToken = "refreshing-stale-secret"
	refreshingRecord.State = mcpauth.TokenStateRefreshPending
	seedMCPTokenRecord(t, storeRoot, refreshingRecord)
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("mcpauth.OpenStore: %v", err)
	}
	refreshLock, err := store.AcquireTokenLock(context.Background(), refreshingRecord.Issuer, refreshingRecord.Endpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock(refreshing): %v", err)
	}
	defer refreshLock.Unlock()

	pendingRecord := mcpTestTokenRecord(pending.URL, mcpCanonicalEndpoint(t, pending.Endpoint))
	pendingRecord.AccessToken = "stored-access-secret"
	pendingRecord.PendingRequiredScopes = []string{"files:write"}
	seedMCPTokenRecord(t, storeRoot, pendingRecord)

	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"gated":      {"type": "http", "url": gated.Endpoint},
		"reauth":     {"type": "http", "url": reauth.Endpoint},
		"refreshing": {"type": "http", "url": refreshing.Endpoint},
		"pending":    {"type": "http", "url": pending.Endpoint},
		"static": {
			"type":    "http",
			"url":     static.Endpoint,
			"headers": map[string]string{"Authorization": "Bearer static-header-secret"},
		},
	})

	// The global launch layer contributes from-launch; the project's
	// launch.local.toml contributes local-only once it is approved.
	launchConfigs := filepath.Join(t.TempDir(), "launch-configs")
	launchConfigPath := filepath.Join(launchConfigs, "from-launch.json")
	writeMCPConfigFile(t, launchConfigPath, map[string]map[string]any{
		"from-launch": {"type": "http", "url": fromLaunch.Endpoint},
	})
	globalConfigDir := filepath.Join(configHome, "evener")
	if err := os.MkdirAll(globalConfigDir, 0o755); err != nil {
		t.Fatalf("creating global config dir: %v", err)
	}
	launchTOML := fmt.Sprintf("mcp_configs = [%q]\n", launchConfigPath)
	if err := os.WriteFile(filepath.Join(globalConfigDir, "launch.toml"), []byte(launchTOML), 0o644); err != nil {
		t.Fatalf("writing global launch.toml: %v", err)
	}
	workDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workDir, ".evener"), 0o755); err != nil {
		t.Fatalf("creating .evener dir: %v", err)
	}
	localOnlyConfig := filepath.Join(t.TempDir(), "local-only.json")
	writeMCPConfigFile(t, localOnlyConfig, map[string]map[string]any{
		"local-only": {"type": "http", "url": localOnly.Endpoint},
	})
	localTOML := fmt.Sprintf("mcp_configs = [%q]\n", localOnlyConfig)
	if err := os.WriteFile(filepath.Join(workDir, ".evener", "launch.local.toml"), []byte(localTOML), 0o644); err != nil {
		t.Fatalf("writing launch.local.toml: %v", err)
	}

	pluginRoot := filepath.Join(t.TempDir(), "plugins")
	pluginManager := plugins.NewManager(pluginRoot)
	installMCPTestPlugin(t, pluginManager, "fixture", true, map[string]map[string]any{
		"remote": {"type": "http", "url": pluginRemote.Endpoint},
	})
	explicitDir := writeMCPExplicitPlugin(t, "explicit", map[string]map[string]any{
		"extra": {"type": "http", "url": explicitExtra.Endpoint},
	})

	statusArgs := []string{
		"status",
		"--dir", workDir,
		"--state-dir", stateDir,
		"--mcp-config", configPath,
		"--plugin-root", pluginRoot,
		"--plugin-dir", explicitDir,
		"--enabled-plugins=fixture,explicit",
	}
	var stdout, stderr bytes.Buffer
	if err := runMCP(statusArgs, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}

	rows, names := parseMCPStatusOutput(t, stdout.String())
	if !slices.IsSorted(names) {
		t.Fatalf("status rows are not sorted by name: %v\n%s", names, stdout.String())
	}
	assertRow := func(name string, want map[string]string) {
		t.Helper()
		row, ok := rows[name]
		if !ok {
			t.Fatalf("status rows missing %q: %v\n%s", name, names, stdout.String())
		}
		for key, value := range want {
			if row[key] != value {
				t.Errorf("row %s = %v, want %s=%s", name, row, key, value)
			}
		}
	}
	assertRow("gated", map[string]string{"transport": "http", "status": "needs_auth", "oauth": "needs_auth", "pending_scopes": "files:read"})
	assertRow("reauth", map[string]string{"transport": "http", "status": "needs_auth", "oauth": "reauth_required"})
	assertRow("refreshing", map[string]string{"transport": "http", "status": "unreachable", "oauth": "refreshing"})
	assertRow("pending", map[string]string{"transport": "http", "status": "available", "oauth": "signed_in", "pending_scopes": "files:write"})
	assertRow("static", map[string]string{"transport": "http", "status": "available", "oauth": "none"})
	assertRow("from-launch", map[string]string{"transport": "http", "status": "available", "oauth": "unsigned"})
	assertRow("plugin_fixture_remote", map[string]string{"transport": "http", "status": "available", "oauth": "unsigned"})
	assertRow("plugin_explicit_extra", map[string]string{"transport": "http", "status": "available", "oauth": "unsigned"})
	if _, ok := rows["local-only"]; ok {
		t.Fatalf("status resolved a server from an unapproved launch.local.toml: %v", rows["local-only"])
	}
	if !strings.Contains(stderr.String(), launchconfig.ProjectLaunchConfigFile) {
		t.Errorf("stderr = %q, want the left-out launch.local.toml named", stderr.String())
	}

	for _, secret := range []string{
		"stored-access-secret",
		"reauth-stale-secret",
		"refreshing-stale-secret",
		"static-header-secret",
		"issued-access-token-value",
		"issued-refresh-token-value",
	} {
		if strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) {
			t.Fatalf("status output leaked secret %q:\nstdout=%s\nstderr=%s", secret, stdout.String(), stderr.String())
		}
	}

	paths, err := launchconfig.PathsFor(globalConfigDir, workDir)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := launchconfig.CanonicalHashTOML([]byte(localTOML))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := launchconfig.UpdateMeta(paths.Meta, workDir, now, func(m *launchconfig.Meta) { m.LocalTrust = m.LocalTrust.Approve(hash, now) }); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if err := runMCP(statusArgs, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status with an approved launch.local.toml: %v (stderr=%s)", err, stderr.String())
	}
	rows, names = parseMCPStatusOutput(t, stdout.String())
	assertRow("local-only", map[string]string{"transport": "http", "status": "available"})
	if strings.Contains(stderr.String(), launchconfig.ProjectLaunchConfigFile) {
		t.Errorf("stderr = %q, want no note about an approved launch.local.toml", stderr.String())
	}
}

// TestMCPLoginHelperProcess is the re-exec child for the subprocess login
// tests; it runs the real CLI entry path with the test CA trusted.
func TestMCPLoginHelperProcess(t *testing.T) {
	caPath := os.Getenv("MCP_OAUTH_HELPER_CA_FILE")
	if caPath == "" {
		t.Skip("helper process for subprocess CLI tests")
	}
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "reading test CA: %v\n", err)
		os.Exit(1)
	}
	if err := installMCPTestCATransport(caPEM); err != nil {
		fmt.Fprintf(os.Stderr, "installing test CA: %v\n", err)
		os.Exit(1)
	}
	mainWithDeps(mainDeps{
		args:     slices.Clone(flag.Args()),
		stdin:    os.Stdin,
		stdout:   os.Stdout,
		stderr:   os.Stderr,
		exit:     os.Exit,
		dispatch: dispatchCLICommand,
	})
	os.Exit(0)
}

func startMCPLoginSubprocess(t *testing.T, caFile string, args []string) *exec.Cmd {
	t.Helper()
	budget := testwait.Budget(t)
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	t.Cleanup(cancel)
	cmdArgs := append([]string{"-test.run=^TestMCPLoginHelperProcess$", "--"}, args...)
	cmd := exec.CommandContext(ctx, os.Args[0], cmdArgs...)
	cmd.Env = append(os.Environ(), "MCP_OAUTH_HELPER_CA_FILE="+caFile)
	return cmd
}

func TestMCPLoginSubprocessReadsURLAndStdin(t *testing.T) {
	t.Parallel()
	oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, prmScopes: []string{"read"}})
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"alpha": {
			"type":  "http",
			"url":   oauth.Endpoint,
			"oauth": map[string]any{"clientId": "config-client", "scopes": []string{"read"}},
		},
	})
	workDir := t.TempDir()
	caFile := writeMCPTestCAFile(t, oauth)

	t.Run("reads flushed authorize fields and stores token from redirected stdin", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "state")
		cmd := startMCPLoginSubprocess(t, caFile, []string{
			"mcp", "login", "--dir", workDir, "--state-dir", stateDir,
			"--mcp-config", configPath, "--no-browser", "alpha",
		})
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatalf("StdinPipe: %v", err)
		}
		stdoutPipe, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatalf("StdoutPipe: %v", err)
		}
		stderr := &mcpSyncBuffer{}
		cmd.Stderr = stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("starting helper process: %v", err)
		}
		reader := bufio.NewReader(stdoutPipe)
		lines := make([]string, 0, 3)
		for range 3 {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatalf("reading flushed login fields: %v (stderr=%s)", err, stderr.String())
			}
			lines = append(lines, strings.TrimSpace(line))
		}
		fields := map[string]string{}
		for _, line := range lines {
			key, value, ok := strings.Cut(line, "=")
			if !ok {
				t.Fatalf("login protocol line %q is not key=value", line)
			}
			fields[key] = value
		}
		if fields["authorize_url"] == "" || fields["flow_id"] == "" || fields["redirect_uri"] == "" {
			t.Fatalf("login fields = %v, want authorize_url, flow_id, redirect_uri", fields)
		}
		authURL, err := url.Parse(fields["authorize_url"])
		if err != nil {
			t.Fatalf("parsing authorize_url: %v", err)
		}
		query := authURL.Query()
		if query.Get("client_id") != "config-client" || query.Get("redirect_uri") != fields["redirect_uri"] ||
			query.Get("state") == "" || query.Get("code_challenge") == "" || query.Get("resource") != oauth.Endpoint ||
			query.Get("scope") != "read" {
			t.Fatalf("authorize query = %v", query)
		}
		redirectURL := authorizeMCPURL(t, oauth, fields["authorize_url"])
		if _, err := io.WriteString(stdin, redirectURL+"\n"); err != nil {
			t.Fatalf("writing redirect URL: %v", err)
		}
		_ = stdin.Close()
		rest, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("reading remaining helper output: %v (stderr=%s)", err, stderr.String())
		}
		if err := cmd.Wait(); err != nil {
			t.Fatalf("helper process error = %v (stderr=%s)", err, stderr.String())
		}
		combined := strings.Join(lines, "\n") + "\n" + string(rest) + stderr.String()
		for _, secret := range []string{
			"issued-access-token-value",
			"issued-refresh-token-value",
			"auth-code-",
			redirectURL,
		} {
			if strings.Contains(combined, secret) {
				t.Fatalf("login output echoed sensitive value %q:\n%s", secret, combined)
			}
		}

		store, err := mcpauth.OpenStore(filepath.Join(stateDir, "mcp-oauth"))
		if err != nil {
			t.Fatalf("OpenStore(shared state root): %v", err)
		}
		records, err := store.ListTokens(mcpCanonicalEndpoint(t, oauth.Endpoint))
		if err != nil || len(records) != 1 {
			t.Fatalf("stored tokens = %+v, err = %v; want one record", records, err)
		}
		if records[0].AccessToken != "issued-access-token-value" || records[0].Issuer != oauth.URL || !slices.Equal(records[0].GrantedScopes, []string{"read"}) {
			t.Fatalf("stored token record = %+v, want issued token for %s with read scope", records[0], oauth.URL)
		}
	})

	t.Run("EOF without redirect fails cleanly", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "state")
		cmd := startMCPLoginSubprocess(t, caFile, []string{
			"mcp", "login", "--dir", workDir, "--state-dir", stateDir,
			"--mcp-config", configPath, "--no-browser", "alpha",
		})
		cmd.Stdin = strings.NewReader("")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		if err == nil {
			t.Fatal("login with EOF stdin succeeded, want a clean failure")
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() == 0 {
			t.Fatalf("login EOF error = %v, want non-zero process exit", err)
		}
		if stderr.Len() == 0 {
			t.Fatal("login EOF failure printed nothing to stderr")
		}
		if strings.Contains(stdout.String(), "issued-access-token-value") || strings.Contains(stderr.String(), "issued-access-token-value") {
			t.Fatalf("login EOF output leaked a token: stdout=%s stderr=%s", stdout.String(), stderr.String())
		}
		store, err := mcpauth.OpenStore(filepath.Join(stateDir, "mcp-oauth"))
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		records, err := store.ListTokens(mcpCanonicalEndpoint(t, oauth.Endpoint))
		if err != nil || len(records) != 0 {
			t.Fatalf("EOF login stored tokens = %+v, err = %v; want none", records, err)
		}
	})

	t.Run("rejects --redirect-url", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "state")
		cmd := startMCPLoginSubprocess(t, caFile, []string{
			"mcp", "login", "--dir", workDir, "--state-dir", stateDir,
			"--mcp-config", configPath, "--no-browser",
			"--redirect-url", "http://127.0.0.1:18901/mcp-oauth/callback", "alpha",
		})
		cmd.Stdin = strings.NewReader("")
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		if err == nil {
			t.Fatal("login accepted --redirect-url")
		}
		if stderr.Len() == 0 {
			t.Fatal("rejected --redirect-url printed no error")
		}
		store, err := mcpauth.OpenStore(filepath.Join(stateDir, "mcp-oauth"))
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		records, err := store.ListTokens(mcpCanonicalEndpoint(t, oauth.Endpoint))
		if err != nil || len(records) != 0 {
			t.Fatalf("rejected login stored tokens = %+v, err = %v; want none", records, err)
		}
	})
}

func TestMCPStatusMultiIssuerInsufficientScopeUsesProbeIssuer(t *testing.T) {
	// Not parallel: injects TLS CA into package-wide mcpTestHTTPClient and mutates XDG_CONFIG_HOME.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")

	var srvURL, endpoint string
	multiSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			if r.Header.Get("Authorization") == "Bearer tok-a-cli" {
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srvURL+`/prm", error="insufficient_scope", scope="files:write"`)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srvURL+`/prm"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/prm":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              endpoint,
				"authorization_servers": []string{srvURL + "/as-a"},
				"scopes_supported":      []string{"files:read", "files:write"},
			})
		case "/.well-known/oauth-authorization-server/as-a":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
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
	t.Cleanup(multiSrv.Close)
	srvURL = multiSrv.URL
	endpoint = mcpCanonicalEndpoint(t, srvURL+"/mcp")
	issuerA := srvURL + "/as-a"
	issuerB := "https://unadvertised-cli-b.example.test"

	sameSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="files:write"`)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(sameSrv.Close)
	trustMCPTestServers(t, &mcpOAuthTestServer{srv: multiSrv}, &mcpOAuthTestServer{srv: sameSrv})

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")

	recA := mcpTestTokenRecord(issuerA, endpoint)
	recA.AccessToken = "tok-a-cli"
	recA.GrantedScopes = []string{"files:read"}
	recA.DeniedScopeSets = [][]string{{"issuer-a:denied"}}
	recA.SignInGeneration = 1
	seedMCPTokenRecord(t, storeRoot, recA)

	recB := mcpTestTokenRecord(issuerB, endpoint)
	recB.AccessToken = "tok-b-cli"
	recB.State = mcpauth.TokenStateReauthRequired
	recB.GrantedScopes = []string{"files:read", "files:write"}
	recB.PendingRequiredScopes = []string{"stale-b:scope"}
	recB.DeniedScopeSets = [][]string{{"issuer-b:denied"}}
	recB.SignInGeneration = 2
	seedMCPTokenRecord(t, storeRoot, recB)

	sameEndpoint := mcpCanonicalEndpoint(t, sameSrv.URL+"/mcp")
	sameRec := mcpTestTokenRecord(sameSrv.URL, sameEndpoint)
	sameRec.GrantedScopes = []string{"files:read"}
	sameRec.DeniedScopeSets = [][]string{{"same:denied"}}
	seedMCPTokenRecord(t, storeRoot, sameRec)

	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"multi": {
			"type":  "http",
			"url":   endpoint,
			"oauth": map[string]any{"clientId": "config-client"},
		},
		"same": {
			"type":  "http",
			"url":   sameEndpoint,
			"oauth": map[string]any{"clientId": "config-client"},
		},
	})

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	multi := rows["multi"]
	if multi["status"] != "needs_auth" || multi["oauth"] != "signed_in" {
		t.Fatalf("multi row = %v, want status=needs_auth oauth=signed_in\nstdout=%s", multi, stdout.String())
	}
	if multi["pending_scopes"] != "files:write" || multi["denied_scopes"] != "issuer-a:denied" {
		t.Fatalf("multi scopes = (pending=%q, denied=%q), want (files:write, issuer-a:denied)\nstdout=%s",
			multi["pending_scopes"], multi["denied_scopes"], stdout.String())
	}
	same := rows["same"]
	if same["status"] != "needs_auth" || same["oauth"] != "signed_in" || same["pending_scopes"] != "files:write" || same["denied_scopes"] != "same:denied" {
		t.Fatalf("same row = %v, want status=needs_auth oauth=signed_in pending_scopes=files:write denied_scopes=same:denied", same)
	}
}

func TestMCPStatusDistinguishesNeedsAuthFromInsufficientScope(t *testing.T) {
	// Not parallel: injects TLS CA into http.DefaultTransport.
	needsAuthSrv := startMCPOAuthTestServer(t, mcpOAuthTestOptions{
		requireAuth:    true,
		challengeScope: "files:read",
		prmScopes:      []string{"files:read"},
	})
	stepUpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="files:write"`)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(stepUpSrv.Close)
	trustMCPTestServers(t, needsAuthSrv, &mcpOAuthTestServer{srv: stepUpSrv})

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")

	// Old OK record under an unadvertised issuer with pending + denied scopes:
	// live probe gets 401 ErrKindNeedsAuth, so oauth MUST report needs_auth.
	oldRec := mcpTestTokenRecord("https://old-issuer.example", mcpCanonicalEndpoint(t, needsAuthSrv.Endpoint))
	oldRec.GrantedScopes = []string{"files:read"}
	oldRec.PendingRequiredScopes = []string{"files:write"}
	oldRec.DeniedScopeSets = [][]string{{"admin:all"}}
	seedMCPTokenRecord(t, storeRoot, oldRec)

	// Old reauth_required record under an unadvertised issuer on a second server
	// whose PRM migrated to needsAuthSrv.
	reauthSwitchedSrv := startMCPOAuthTestServer(t, mcpOAuthTestOptions{
		requireAuth:    true,
		challengeScope: "files:read",
		prmScopes:      []string{"files:read"},
	})
	trustMCPTestServers(t, needsAuthSrv, reauthSwitchedSrv, &mcpOAuthTestServer{srv: stepUpSrv})
	oldReauthRec := mcpTestTokenRecord("https://old-reauth-issuer.example", mcpCanonicalEndpoint(t, reauthSwitchedSrv.Endpoint))
	oldReauthRec.State = mcpauth.TokenStateReauthRequired
	oldReauthRec.GrantedScopes = []string{"files:read"}
	oldReauthRec.PendingRequiredScopes = []string{"stale:write"}
	oldReauthRec.DeniedScopeSets = [][]string{{"admin:all"}}
	seedMCPTokenRecord(t, storeRoot, oldReauthRec)

	// Valid OK record where live probe gets 403 ErrKindInsufficientScope:
	// oauth MUST stay signed_in with pending_scopes=files:write.
	stepUpEndpoint := mcpCanonicalEndpoint(t, stepUpSrv.URL+"/mcp")
	stepUpRec := mcpTestTokenRecord(stepUpSrv.URL, stepUpEndpoint)
	seedMCPTokenRecord(t, storeRoot, stepUpRec)

	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"switched": {
			"type":  "http",
			"url":   needsAuthSrv.Endpoint,
			"oauth": map[string]any{"clientId": "config-client"},
		},
		"reauth-switched": {
			"type":  "http",
			"url":   reauthSwitchedSrv.Endpoint,
			"oauth": map[string]any{"clientId": "config-client"},
		},
		"stepup": {
			"type":  "http",
			"url":   stepUpSrv.URL + "/mcp",
			"oauth": map[string]any{"clientId": "config-client"},
		},
	})

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	if got := rows["switched"]; got["status"] != "needs_auth" || got["oauth"] != "needs_auth" || got["pending_scopes"] != "files:read" || got["denied_scopes"] != "" {
		t.Fatalf("switched row = %v, want status=needs_auth oauth=needs_auth pending_scopes=files:read and no denied_scopes\nstdout=%s", got, stdout.String())
	}
	if got := rows["reauth-switched"]; got["status"] != "needs_auth" || got["oauth"] != "needs_auth" || got["pending_scopes"] != "files:read" || got["denied_scopes"] != "" {
		t.Fatalf("reauth-switched row = %v, want status=needs_auth oauth=needs_auth pending_scopes=files:read and no denied_scopes\nstdout=%s", got, stdout.String())
	}
	if got := rows["stepup"]; got["status"] != "needs_auth" || got["oauth"] != "signed_in" || got["pending_scopes"] != "files:write" {
		t.Fatalf("stepup row = %v, want status=needs_auth oauth=signed_in pending_scopes=files:write\nstdout=%s", got, stdout.String())
	}
}

func TestMCPStatusDrainsPendingRefreshBeforeReturn(t *testing.T) {
	// Not parallel: shrinks package-wide mcpStatusProbeTimeout and injects TLS CA.
	prevTimeout := mcpStatusProbeTimeout
	mcpStatusProbeTimeout = 120 * time.Millisecond
	t.Cleanup(func() { mcpStatusProbeTimeout = prevTimeout })

	tokenStarted := make(chan struct{})
	releaseToken := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	unblockToken := func() { releaseOnce.Do(func() { close(releaseToken) }) }

	var srvURL string
	var endpoint string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srvURL+`/prm"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/prm":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"resource":"`+endpoint+`","authorization_servers":["`+srvURL+`"],"scopes_supported":["read"]}`)
		case "/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"issuer":"`+srvURL+`","authorization_endpoint":"`+srvURL+`/authorize","token_endpoint":"`+srvURL+`/token","code_challenge_methods_supported":["S256"]}`)
		case "/token":
			_, _ = io.Copy(io.Discard, r.Body)
			startOnce.Do(func() { close(tokenStarted) })
			select {
			case <-releaseToken:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"rotated-status-access","refresh_token":"rotated-status-refresh","token_type":"Bearer","expires_in":3600}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(unblockToken)
	srvURL = srv.URL
	endpoint = mcpCanonicalEndpoint(t, srvURL+"/mcp")
	trustMCPTestServers(t, &mcpOAuthTestServer{srv: srv})

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	expiredAt := time.Now().Add(-time.Minute)
	rec := mcpTestTokenRecord(srvURL, endpoint)
	rec.RefreshToken = "initial-status-refresh"
	rec.Expiry = &expiredAt
	seedMCPTokenRecord(t, storeRoot, rec)

	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"slow": {
			"type":  "http",
			"url":   endpoint,
			"oauth": map[string]any{"clientId": "config-client"},
		},
	})

	stdout := &mcpSyncBuffer{}
	stderr := &mcpSyncBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- runMCP([]string{
			"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
		}, strings.NewReader(""), stdout, stderr)
	}()

	waitForMCPSignal(t, "slow /token refresh to start", tokenStarted)

	// Wait for status output to be flushed while /token is still blocked.
	testwait.Until(t, "status row flushed while refresh is in flight", func() bool {
		return strings.Contains(stdout.String(), "name=slow ")
	})
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	if got := rows["slow"]; got["status"] != "unreachable" || got["oauth"] != "refreshing" {
		t.Fatalf("slow row while refresh in flight = %v, want status=unreachable oauth=refreshing", got)
	}

	// runMCP must NOT have returned yet while /token is still settling.
	select {
	case err := <-done:
		t.Fatalf("evener mcp status returned before detached refresh settled (err=%v)", err)
	default:
	}

	unblockToken()
	if err := waitForMCPChannel(t, "evener mcp status exit after refresh", done); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}

	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	stored, found, err := store.LoadToken(srvURL, endpoint)
	if err != nil || !found {
		t.Fatalf("LoadToken after status return = (%+v, found=%v, err=%v)", stored, found, err)
	}
	if stored.State != mcpauth.TokenStateOK || stored.AccessToken != "rotated-status-access" {
		t.Fatalf("stored token after status return = (%q, %q), want (ok, rotated-status-access)", stored.State, stored.AccessToken)
	}
}

func TestMCPLoginRejectsConflictingOrBlankClientID(t *testing.T) {
	cases := []struct {
		name      string
		serverCfg func(endpoint string) map[string]any
		clientID  string
	}{
		{
			name: "conflicts with configured clientId",
			serverCfg: func(endpoint string) map[string]any {
				return map[string]any{
					"type":  "http",
					"url":   endpoint,
					"oauth": map[string]any{"clientId": "configured-client"},
				}
			},
			clientID: "manual-override",
		},
		{
			name: "blank --client-id rejected",
			serverCfg: func(endpoint string) map[string]any {
				return map[string]any{
					"type": "http",
					"url":  endpoint,
				}
			},
			clientID: "   ",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
			trustMCPTestServers(t, oauth)
			configPath := filepath.Join(t.TempDir(), "mcp.json")
			writeMCPConfigFile(t, configPath, map[string]map[string]any{
				"alpha": tc.serverCfg(oauth.Endpoint),
			})
			var stdout, stderr bytes.Buffer
			err := runMCP([]string{
				"login", "--dir", t.TempDir(), "--state-dir", filepath.Join(t.TempDir(), "state"),
				"--mcp-config", configPath, "--no-browser", "--client-id", tc.clientID, "alpha",
			}, strings.NewReader(""), &stdout, &stderr)
			if err == nil {
				t.Fatalf("mcp login unexpectedly succeeded (stdout=%q stderr=%q)", stdout.String(), stderr.String())
			}
			authErr, ok := errors.AsType[*mcpauth.AuthError](err)
			if !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
				t.Fatalf("error = %T %v, want configuration *mcpauth.AuthError", err, err)
			}
		})
	}

	t.Run("--client-id allowed when only clientMetadataUrl is configured", func(t *testing.T) {
		const (
			manualID     = "manual-over-cimd"
			manualSecret = "manual-over-cimd-secret"
		)
		oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{
			prmScopes:            []string{"read"},
			expectedClientID:     manualID,
			expectedClientSecret: manualSecret,
		})
		trustMCPTestServers(t, oauth)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   oauth.Endpoint,
				"oauth": map[string]any{"clientMetadataUrl": "https://client.example.test/meta.json"},
			},
		})
		stdinR, stdinW := io.Pipe()
		defer stdinW.Close()
		stdout := &mcpSyncBuffer{}
		stderr := &mcpSyncBuffer{}
		errCh := make(chan error, 1)
		go func() {
			defer stdinR.Close()
			errCh <- runMCP([]string{
				"login", "--dir", t.TempDir(), "--state-dir", filepath.Join(t.TempDir(), "state"),
				"--mcp-config", configPath, "--no-browser", "--client-id", manualID, "alpha",
			}, stdinR, stdout, stderr)
		}()
		if _, err := fmt.Fprintln(stdinW, manualSecret); err != nil {
			if runErr := waitForMCPChannel(t, "manual over cimd login", errCh); runErr != nil {
				t.Fatalf("mcp login --client-id under clientMetadataUrl failed before secret prompt: %v (stderr=%s)", runErr, stderr.String())
			}
			t.Fatalf("writing client secret: %v", err)
		}
		fields := waitForMCPFields(t, stdout, "authorize_url", "flow_id", "redirect_uri")
		_, _ = fmt.Fprintln(stdinW, authorizeMCPURL(t, oauth, fields["authorize_url"]))
		if err := waitForMCPChannel(t, "manual over cimd login", errCh); err != nil {
			t.Fatalf("mcp login --client-id under clientMetadataUrl failed: %v (stderr=%s)", err, stderr.String())
		}
	})
}

func TestMCPStatusHonorsLaunchConfigRoot(t *testing.T) {
	// Not parallel: mutates XDG_CONFIG_HOME / EVENER_LAUNCH_CONFIG_ROOT and TLS CA.
	defaultSrv := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	customSrv := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	trustMCPTestServers(t, defaultSrv, customSrv)

	writeLaunchLayer := func(t *testing.T, root, name, endpoint string) {
		t.Helper()
		cfgPath := filepath.Join(t.TempDir(), name+".json")
		writeMCPConfigFile(t, cfgPath, map[string]map[string]any{
			name: {"type": "http", "url": endpoint},
		})
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", root, err)
		}
		if err := os.WriteFile(filepath.Join(root, "launch.toml"), []byte(fmt.Sprintf("mcp_configs = [%q]\n", cfgPath)), 0o644); err != nil {
			t.Fatalf("WriteFile(launch.toml): %v", err)
		}
	}

	xdgConfig := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgConfig)
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	writeLaunchLayer(t, filepath.Join(xdgConfig, "evener"), "from-xdg", defaultSrv.Endpoint)

	customRoot := filepath.Join(t.TempDir(), "custom-launch")
	writeLaunchLayer(t, customRoot, "from-custom", customSrv.Endpoint)

	workDir := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "state")

	t.Run("absolute EVENER_LAUNCH_CONFIG_ROOT replaces XDG default", func(t *testing.T) {
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", customRoot)
		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{"status", "--dir", workDir, "--state-dir", stateDir}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
		}
		rows, _ := parseMCPStatusOutput(t, stdout.String())
		if _, ok := rows["from-custom"]; !ok {
			t.Fatalf("status missing from-custom server: %v\n%s", rows, stdout.String())
		}
		if _, ok := rows["from-xdg"]; ok {
			t.Fatalf("status unexpectedly loaded XDG default layer when EVENER_LAUNCH_CONFIG_ROOT was set: %v", rows)
		}
	})

	t.Run("an unusable project settings file in the state directory is named and skipped", func(t *testing.T) {
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", customRoot)
		projectDir := t.TempDir()
		paths, err := launchconfig.PathsFor(customRoot, projectDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(paths.LegacyProject), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paths.LegacyProject, []byte("invalid {{{"), 0o644); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{"status", "--dir", projectDir, "--state-dir", stateDir}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
		}
		if rows, _ := parseMCPStatusOutput(t, stdout.String()); rows["from-custom"] == nil {
			t.Fatalf("status missing from-custom server: %v", rows)
		}
		if !strings.Contains(stderr.String(), paths.LegacyProject) {
			t.Fatalf("stderr = %q, want the unusable file named", stderr.String())
		}
	})

	t.Run("explicit empty EVENER_LAUNCH_CONFIG_ROOT disables user layer", func(t *testing.T) {
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{"status", "--dir", workDir, "--state-dir", stateDir}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
		}
		rows, _ := parseMCPStatusOutput(t, stdout.String())
		if _, ok := rows["from-xdg"]; ok {
			t.Fatalf("status unexpectedly loaded XDG default layer when EVENER_LAUNCH_CONFIG_ROOT was empty: %v", rows)
		}
		if _, ok := rows["from-custom"]; ok {
			t.Fatalf("status unexpectedly loaded custom layer when EVENER_LAUNCH_CONFIG_ROOT was empty: %v", rows)
		}
	})

	t.Run("relative EVENER_LAUNCH_CONFIG_ROOT is refused", func(t *testing.T) {
		t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "relative/launch")
		var stdout, stderr bytes.Buffer
		err := runMCP([]string{"status", "--dir", workDir, "--state-dir", stateDir}, strings.NewReader(""), &stdout, &stderr)
		if err == nil {
			t.Fatalf("mcp status succeeded with relative EVENER_LAUNCH_CONFIG_ROOT (stdout=%q)", stdout.String())
		}
		authErr, ok := errors.AsType[*mcpauth.AuthError](err)
		if !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
			t.Fatalf("error = %T %v, want configuration *mcpauth.AuthError", err, err)
		}
	})
}

func TestMCPLoginClientRequiredAndSecrets(t *testing.T) {
	// Not parallel: the test injects its TLS CA into http.DefaultTransport.
	const (
		clientID     = "manual-client"
		clientSecret = "manual-secret-value"
	)

	t.Run("piped client ID and secret continue registration and complete", func(t *testing.T) {
		oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{
			prmScopes:            []string{"read"},
			expectedClientID:     clientID,
			expectedClientSecret: clientSecret,
		})
		trustMCPTestServers(t, oauth)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"alpha": {"type": "http", "url": oauth.Endpoint},
		})
		workDir := t.TempDir()
		stateDir := filepath.Join(t.TempDir(), "state")

		stdinR, stdinW := io.Pipe()
		defer stdinW.Close()
		stdout := &mcpSyncBuffer{}
		stderr := &mcpSyncBuffer{}
		errCh := make(chan error, 1)
		go func() {
			errCh <- runMCP([]string{
				"login", "--dir", workDir, "--state-dir", stateDir,
				"--mcp-config", configPath, "--no-browser", "alpha",
			}, stdinR, stdout, stderr)
		}()
		waitForMCPFields(t, stdout, "name", "client_required", "continuation", "issuer", "resource", "redirect_uri", "scopes")
		fields := parseMCPFields(t, stdout.String())
		if fields["client_required"] != "true" || fields["continuation"] == "" ||
			fields["issuer"] != oauth.URL || fields["resource"] != oauth.Endpoint ||
			fields["redirect_uri"] != mcpauth.DefaultRedirectURI || fields["scopes"] != "read" {
			t.Fatalf("clientRequired fields = %v", fields)
		}
		if _, err := fmt.Fprintln(stdinW, clientID); err != nil {
			t.Fatalf("writing client ID: %v", err)
		}
		if _, err := fmt.Fprintln(stdinW, clientSecret); err != nil {
			t.Fatalf("writing client secret: %v", err)
		}
		authorizeFields := waitForMCPFields(t, stdout, "authorize_url", "flow_id", "redirect_uri")
		authorizeURL := authorizeFields["authorize_url"]
		redirectURL := authorizeMCPURL(t, oauth, authorizeURL)
		if _, err := fmt.Fprintln(stdinW, redirectURL); err != nil {
			t.Fatalf("writing redirect URL: %v", err)
		}
		if err := waitForMCPChannel(t, "piped client-required login", errCh); err != nil {
			t.Fatalf("login error = %v (stderr=%s)", err, stderr.String())
		}
		assertNoMCPSecretLeak(t, "piped login output", stdout.String()+stderr.String(), clientSecret, "issued-access-token-value", "issued-refresh-token-value", "auth-code-", redirectURL)
		store, err := mcpauth.OpenStore(filepath.Join(stateDir, "mcp-oauth"))
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		endpoint := mcpCanonicalEndpoint(t, oauth.Endpoint)
		records, err := store.ListTokens(endpoint)
		if err != nil || len(records) != 1 || records[0].ClientSource != mcpauth.ClientSourceManual || records[0].ClientID != clientID {
			t.Fatalf("stored tokens = %+v, err = %v; want one manual client record", records, err)
		}
		cached, found, err := store.LoadManualClient(oauth.URL, endpoint, mcpauth.DefaultRedirectURI)
		if err != nil || !found || cached.Source != mcpauth.ClientSourceManual {
			t.Fatalf("cached client = (%+v, %t, %v), want a manual registration", cached, found, err)
		}
	})

	t.Run("terminal secret input does not echo", func(t *testing.T) {
		master, slave, ok := openMCPTestPTY(t)
		if !ok {
			t.Skip("pseudo terminal unavailable")
		}
		defer master.Close()
		defer slave.Close()

		oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{
			prmScopes:            []string{"read"},
			expectedClientID:     clientID,
			expectedClientSecret: clientSecret,
		})
		trustMCPTestServers(t, oauth)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"alpha": {"type": "http", "url": oauth.Endpoint},
		})
		workDir := t.TempDir()
		stateDir := filepath.Join(t.TempDir(), "state")

		output := &mcpSyncBuffer{}
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			buf := make([]byte, 4096)
			for {
				n, err := master.Read(buf)
				if n > 0 {
					_, _ = output.Write(buf[:n])
				}
				if err != nil {
					return
				}
			}
		}()
		errCh := make(chan error, 1)
		go func() {
			errCh <- runMCP([]string{
				"login", "--dir", workDir, "--state-dir", stateDir,
				"--mcp-config", configPath, "--no-browser", "alpha",
			}, slave, slave, slave)
		}()
		waitForMCPFields(t, output, "name", "client_required", "continuation", "issuer", "resource", "redirect_uri", "scopes")
		if _, err := master.WriteString(clientID + "\n"); err != nil {
			t.Fatalf("writing client ID to terminal: %v", err)
		}
		waitForMCPEcho(t, slave, false)
		if _, err := master.WriteString(clientSecret + "\n"); err != nil {
			t.Fatalf("writing client secret to terminal: %v", err)
		}
		authorizeFields := waitForMCPFields(t, output, "authorize_url", "flow_id", "redirect_uri")
		authorizeURL := authorizeFields["authorize_url"]
		redirectURL := authorizeMCPURL(t, oauth, authorizeURL)
		waitForMCPEcho(t, slave, false)
		if _, err := master.WriteString(redirectURL + "\n"); err != nil {
			t.Fatalf("writing redirect URL to terminal: %v", err)
		}
		if err := waitForMCPChannel(t, "terminal login", errCh); err != nil {
			t.Fatalf("login error = %v (terminal output=%s)", err, output.String())
		}
		_ = slave.Close()
		_ = master.Close()
		<-readDone
		assertNoMCPSecretLeak(t, "terminal login", output.String(), clientSecret, "issued-access-token-value", "issued-refresh-token-value", "auth-code-", redirectURL)
		store, err := mcpauth.OpenStore(filepath.Join(stateDir, "mcp-oauth"))
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		records, err := store.ListTokens(mcpCanonicalEndpoint(t, oauth.Endpoint))
		if err != nil || len(records) != 1 || records[0].ClientID != clientID {
			t.Fatalf("stored tokens = %+v, err = %v; want one manual client record", records, err)
		}
	})

	t.Run("--client-id prompts for a piped secret and uses repeatable scopes", func(t *testing.T) {
		oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{
			prmScopes:            []string{"read", "files:write"},
			expectedClientID:     clientID,
			expectedClientSecret: clientSecret,
		})
		trustMCPTestServers(t, oauth)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"alpha": {"type": "http", "url": oauth.Endpoint},
		})
		workDir := t.TempDir()
		stateDir := filepath.Join(t.TempDir(), "state")

		stdinR, stdinW := io.Pipe()
		defer stdinW.Close()
		stdout := &mcpSyncBuffer{}
		stderr := &mcpSyncBuffer{}
		errCh := make(chan error, 1)
		go func() {
			errCh <- runMCP([]string{
				"login", "--dir", workDir, "--state-dir", stateDir,
				"--mcp-config", configPath, "--no-browser",
				"--client-id", clientID, "--scope", "read", "--scope", "files:write", "alpha",
			}, stdinR, stdout, stderr)
		}()
		if _, err := fmt.Fprintln(stdinW, clientSecret); err != nil {
			t.Fatalf("writing client secret: %v", err)
		}
		authorizeFields := waitForMCPFields(t, stdout, "authorize_url", "flow_id", "redirect_uri")
		authorizeURL := authorizeFields["authorize_url"]
		parsed, err := url.Parse(authorizeURL)
		if err != nil {
			t.Fatalf("parsing authorize URL: %v", err)
		}
		query := parsed.Query()
		if query.Get("client_id") != clientID || query.Get("scope") != "read files:write" {
			t.Fatalf("authorize query = %v, want manual client and both explicit scopes", query)
		}
		if strings.Contains(stdout.String(), "client_required=true") {
			t.Fatalf("--client-id flow unexpectedly required client registration:\n%s", stdout.String())
		}
		redirectURL := authorizeMCPURL(t, oauth, authorizeURL)
		if _, err := fmt.Fprintln(stdinW, redirectURL); err != nil {
			t.Fatalf("writing redirect URL: %v", err)
		}
		if err := waitForMCPChannel(t, "--client-id login", errCh); err != nil {
			t.Fatalf("login error = %v (stderr=%s)", err, stderr.String())
		}
		assertNoMCPSecretLeak(t, "--client-id login output", stdout.String()+stderr.String(), clientSecret, "issued-access-token-value", "issued-refresh-token-value", "auth-code-", redirectURL)
		store, err := mcpauth.OpenStore(filepath.Join(stateDir, "mcp-oauth"))
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		records, err := store.ListTokens(mcpCanonicalEndpoint(t, oauth.Endpoint))
		if err != nil || len(records) != 1 || records[0].ClientID != clientID {
			t.Fatalf("stored tokens = %+v, err = %v; want one manual client record", records, err)
		}
		if !slices.Contains(records[0].GrantedScopes, "files:write") || !slices.Contains(records[0].GrantedScopes, "read") {
			t.Fatalf("granted scopes = %v, want read and files:write", records[0].GrantedScopes)
		}
	})

	t.Run("--client-id rejected at code exchange prompts for a fresh client and secret", func(t *testing.T) {
		const (
			rejectedClientID     = "rejected-client"
			rejectedClientSecret = "rejected-secret-value"
		)
		oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{
			prmScopes:            []string{"read"},
			expectedClientID:     clientID,
			expectedClientSecret: clientSecret,
		})
		trustMCPTestServers(t, oauth)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"alpha": {"type": "http", "url": oauth.Endpoint},
		})
		workDir := t.TempDir()
		stateDir := filepath.Join(t.TempDir(), "state")

		stdinR, stdinW := io.Pipe()
		defer stdinW.Close()
		stdout := &mcpSyncBuffer{}
		stderr := &mcpSyncBuffer{}
		errCh := make(chan error, 1)
		go func() {
			errCh <- runMCP([]string{
				"login", "--dir", workDir, "--state-dir", stateDir,
				"--mcp-config", configPath, "--no-browser",
				"--client-id", rejectedClientID, "alpha",
			}, stdinR, stdout, stderr)
		}()
		if _, err := fmt.Fprintln(stdinW, rejectedClientSecret); err != nil {
			t.Fatalf("writing rejected client secret: %v", err)
		}
		initialFields := waitForMCPFields(t, stdout, "authorize_url", "flow_id", "redirect_uri")
		initialURL, err := url.Parse(initialFields["authorize_url"])
		if err != nil {
			t.Fatalf("parsing initial authorize URL: %v", err)
		}
		if got := initialURL.Query().Get("client_id"); got != rejectedClientID {
			t.Fatalf("initial authorize client_id = %q, want %q", got, rejectedClientID)
		}
		initialRedirect := authorizeMCPURL(t, oauth, initialFields["authorize_url"])
		if _, err := fmt.Fprintln(stdinW, initialRedirect); err != nil {
			t.Fatalf("writing rejected redirect URL: %v", err)
		}

		waitForMCPFields(t, stdout, "name", "client_required", "continuation", "issuer", "resource")
		waitForMCPField(t, stdout, "scopes")
		promptFields := parseMCPFields(t, stdout.String())
		if promptFields["client_required"] != "true" || promptFields["continuation"] == "" ||
			promptFields["issuer"] != oauth.URL || promptFields["resource"] != oauth.Endpoint ||
			promptFields["redirect_uri"] != mcpauth.DefaultRedirectURI || promptFields["scopes"] != "read" {
			t.Fatalf("clientRequired prompt fields = %v", promptFields)
		}
		if _, err := fmt.Fprintln(stdinW, clientID); err != nil {
			t.Fatalf("writing fresh client ID: %v", err)
		}
		if _, err := fmt.Fprintln(stdinW, clientSecret); err != nil {
			t.Fatalf("writing fresh client secret: %v", err)
		}

		authorizeURLs := waitForMCPFieldOccurrences(t, stdout, "authorize_url", 2)
		waitForMCPFieldOccurrences(t, stdout, "flow_id", 2)
		waitForMCPFieldOccurrences(t, stdout, "redirect_uri", 2)
		authorizeURL := authorizeURLs[1]
		parsed, err := url.Parse(authorizeURL)
		if err != nil {
			t.Fatalf("parsing restarted authorize URL: %v", err)
		}
		if got := parsed.Query().Get("client_id"); got != clientID {
			t.Fatalf("restarted authorize client_id = %q, want fresh %q", got, clientID)
		}
		redirectURL := authorizeMCPURL(t, oauth, authorizeURL)
		if _, err := fmt.Fprintln(stdinW, redirectURL); err != nil {
			t.Fatalf("writing fresh redirect URL: %v", err)
		}
		if err := waitForMCPChannel(t, "fresh-client login", errCh); err != nil {
			t.Fatalf("login error = %v (stderr=%s)", err, stderr.String())
		}
		assertNoMCPSecretLeak(t, "fresh-client login output", stdout.String()+stderr.String(), rejectedClientSecret, clientSecret, "issued-access-token-value", "issued-refresh-token-value", "auth-code-", initialRedirect, redirectURL)
		store, err := mcpauth.OpenStore(filepath.Join(stateDir, "mcp-oauth"))
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		records, err := store.ListTokens(mcpCanonicalEndpoint(t, oauth.Endpoint))
		if err != nil || len(records) != 1 || records[0].ClientID != clientID || records[0].ClientSource != mcpauth.ClientSourceManual {
			t.Fatalf("stored tokens = %+v, err = %v; want one fresh manual client record", records, err)
		}
	})

	t.Run("same-issuer restart reuses explicit client secret without another read", func(t *testing.T) {
		oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{
			prmScopes:            []string{"read", "write"},
			expectedClientID:     clientID,
			expectedClientSecret: clientSecret,
		})
		trustMCPTestServers(t, oauth)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   oauth.Endpoint,
				"oauth": map[string]any{"scopes": []string{"read"}},
			},
		})
		workDir := t.TempDir()
		stateDir := filepath.Join(t.TempDir(), "state")

		stdinR, stdinW := io.Pipe()
		defer stdinW.Close()
		stdout := &mcpSyncBuffer{}
		stderr := &mcpSyncBuffer{}
		errCh := make(chan error, 1)
		go func() {
			errCh <- runMCP([]string{
				"login", "--dir", workDir, "--state-dir", stateDir,
				"--mcp-config", configPath, "--no-browser",
				"--client-id", clientID, "alpha",
			}, stdinR, stdout, stderr)
		}()
		if _, err := fmt.Fprintln(stdinW, clientSecret); err != nil {
			t.Fatalf("writing explicit client secret: %v", err)
		}
		initialFields := waitForMCPFields(t, stdout, "authorize_url", "flow_id", "redirect_uri")
		initialRedirect := authorizeMCPURL(t, oauth, initialFields["authorize_url"])
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   oauth.Endpoint,
				"oauth": map[string]any{"scopes": []string{"read", "write"}},
			},
		})
		if _, err := fmt.Fprintln(stdinW, initialRedirect); err != nil {
			t.Fatalf("writing initial redirect URL: %v", err)
		}

		authorizeURLs := waitForMCPFieldOccurrences(t, stdout, "authorize_url", 2)
		waitForMCPFieldOccurrences(t, stdout, "flow_id", 2)
		waitForMCPFieldOccurrences(t, stdout, "redirect_uri", 2)
		if requests := oauth.RequestsFor("/token"); len(requests) != 0 {
			t.Fatalf("stale endpoint received %d token requests, want none before restart", len(requests))
		}
		restartedURL := authorizeURLs[1]
		parsed, err := url.Parse(restartedURL)
		if err != nil {
			t.Fatalf("parsing restarted authorize URL: %v", err)
		}
		if got := parsed.Query().Get("client_id"); got != clientID {
			t.Fatalf("restarted authorize client_id = %q, want %q", got, clientID)
		}
		restartedRedirect := authorizeMCPURL(t, oauth, restartedURL)
		if _, err := fmt.Fprintln(stdinW, restartedRedirect); err != nil {
			t.Fatalf("writing restarted redirect URL: %v", err)
		}
		if err := waitForMCPChannel(t, "restarted login", errCh); err != nil {
			t.Fatalf("login error = %v (stderr=%s)", err, stderr.String())
		}
		assertNoMCPSecretLeak(t, "restarted login output", stdout.String()+stderr.String(), clientSecret, "issued-access-token-value", "issued-refresh-token-value", "auth-code-", initialRedirect, restartedRedirect)
		store, err := mcpauth.OpenStore(filepath.Join(stateDir, "mcp-oauth"))
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		records, err := store.ListTokens(mcpCanonicalEndpoint(t, oauth.Endpoint))
		if err != nil || len(records) != 1 || records[0].Issuer != oauth.URL || records[0].ClientID != clientID {
			t.Fatalf("stored tokens = %+v, err = %v; want one record from the restarted endpoint", records, err)
		}
	})

	for _, tc := range []struct {
		name                   string
		interactive            bool
		clientA, secretA       string
		clientB, secretB       string
		wantRestartPromptCount int
	}{
		{
			name:                   "cross-issuer restart does not send issuer A secret to issuer B",
			clientA:                "issuer-a-client",
			secretA:                "issuer-a-super-secret",
			clientB:                "issuer-b-client",
			secretB:                "issuer-b-super-secret",
			wantRestartPromptCount: 1,
		},
		{
			name:                   "cross-issuer restart after interactive clientRequired clears issuer A secret",
			interactive:            true,
			clientA:                "interactive-a-client",
			secretA:                "interactive-a-secret",
			clientB:                "interactive-b-client",
			secretB:                "interactive-b-secret",
			wantRestartPromptCount: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			issuerA := startMCPOAuthTestServer(t, mcpOAuthTestOptions{
				prmScopes:            []string{"read"},
				expectedClientID:     tc.clientA,
				expectedClientSecret: tc.secretA,
			})
			issuerB := startMCPOAuthTestServer(t, mcpOAuthTestOptions{
				prmScopes:            []string{"read"},
				expectedClientID:     tc.clientB,
				expectedClientSecret: tc.secretB,
			})
			trustMCPTestServers(t, issuerA, issuerB)
			configPath := filepath.Join(t.TempDir(), "mcp.json")
			writeMCPConfigFile(t, configPath, map[string]map[string]any{
				"alpha": {"type": "http", "url": issuerA.Endpoint},
			})
			workDir := t.TempDir()
			stateDir := filepath.Join(t.TempDir(), "state")

			stdinR, stdinW := io.Pipe()
			defer stdinW.Close()
			stdout := &mcpSyncBuffer{}
			stderr := &mcpSyncBuffer{}
			args := []string{"login", "--dir", workDir, "--state-dir", stateDir, "--mcp-config", configPath, "--no-browser"}
			if !tc.interactive {
				args = append(args, "--client-id", tc.clientA)
			}
			args = append(args, "alpha")
			errCh := make(chan error, 1)
			go func() { errCh <- runMCP(args, stdinR, stdout, stderr) }()

			writeLine := func(label, value string) {
				t.Helper()
				if _, err := fmt.Fprintln(stdinW, value); err != nil {
					t.Fatalf("writing %s: %v", label, err)
				}
			}
			if tc.interactive {
				waitForMCPFieldOccurrences(t, stdout, "client_required", 1)
				writeLine("client A", tc.clientA)
			}
			writeLine("secret A", tc.secretA)
			initialFields := waitForMCPFields(t, stdout, "authorize_url", "flow_id", "redirect_uri")
			initialRedirect := authorizeMCPURL(t, issuerA, initialFields["authorize_url"])

			// Repoint alpha to issuer B before completion so CompleteLogin returns Restart.
			writeMCPConfigFile(t, configPath, map[string]map[string]any{
				"alpha": {"type": "http", "url": issuerB.Endpoint},
			})
			writeLine("initial redirect", initialRedirect)

			waitForMCPFieldOccurrences(t, stdout, "client_required", tc.wantRestartPromptCount)
			waitForMCPFields(t, stdout, "continuation", "issuer")
			if gotIssuer := mcpCompleteFieldValues(stdout.String(), "issuer"); len(gotIssuer) < tc.wantRestartPromptCount || gotIssuer[len(gotIssuer)-1] != issuerB.URL {
				t.Fatalf("client_required issuer = %v, want %q", gotIssuer, issuerB.URL)
			}
			writeLine("client B", tc.clientB)
			writeLine("secret B", tc.secretB)

			authorizeURLs := waitForMCPFieldOccurrences(t, stdout, "authorize_url", 2)
			restartedRedirect := authorizeMCPURL(t, issuerB, authorizeURLs[1])
			writeLine("issuer B redirect", restartedRedirect)
			if err := waitForMCPChannel(t, tc.name, errCh); err != nil {
				t.Fatalf("login error = %v (stderr=%s)", err, stderr.String())
			}
			if requests := issuerA.RequestsFor("/token"); len(requests) != 0 {
				t.Fatalf("issuer A received %d token requests, want 0", len(requests))
			}
			issuerB.mu.Lock()
			bRequests := slices.Clone(issuerB.requests)
			issuerB.mu.Unlock()
			for _, req := range bRequests {
				if strings.Contains(string(req.Body), tc.secretA) || strings.Contains(req.Header.Get("Authorization"), tc.secretA) {
					t.Fatalf("issuer B received issuer A's secret in %s %s", req.Method, req.Path)
				}
				if _, encoded, ok := strings.Cut(req.Header.Get("Authorization"), "Basic "); ok {
					if decoded, err := base64.StdEncoding.DecodeString(encoded); err == nil && strings.Contains(string(decoded), tc.secretA) {
						t.Fatalf("issuer B received issuer A's secret in Basic auth on %s %s", req.Method, req.Path)
					}
				}
			}
			store, err := mcpauth.OpenStore(filepath.Join(stateDir, "mcp-oauth"))
			if err != nil {
				t.Fatalf("OpenStore: %v", err)
			}
			records, err := store.ListTokens(mcpCanonicalEndpoint(t, issuerB.Endpoint))
			if err != nil || len(records) != 1 || records[0].Issuer != issuerB.URL || records[0].ClientID != tc.clientB {
				t.Fatalf("stored tokens = %+v, err=%v; want one record for issuer B under %q", records, err, tc.clientB)
			}
		})
	}
}

func TestMCPStatusDegradesUnreadableRowAndFlushes(t *testing.T) {
	// Not parallel: injects TLS CA into http.DefaultTransport.
	healthyA := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	broken := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	badChallenge := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	healthyZ := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	trustMCPTestServers(t, healthyA, broken, badChallenge, healthyZ)

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	healthyRec := mcpTestTokenRecord(healthyA.URL, mcpCanonicalEndpoint(t, healthyA.Endpoint))
	healthyRec.AccessToken = "healthy-access-secret"
	seedMCPTokenRecord(t, storeRoot, healthyRec)

	brokenEndpoint := mcpCanonicalEndpoint(t, broken.Endpoint)
	brokenRec := mcpTestTokenRecord(broken.URL, brokenEndpoint)
	brokenRec.AccessToken = "broken-access-secret"
	seedMCPTokenRecord(t, storeRoot, brokenRec)
	brokenTokenPath := filepath.Join(storeRoot, "tokens", mcpauth.EndpointKey(brokenEndpoint), mcpauth.CredentialKey(broken.URL, brokenEndpoint)+".json")
	if err := os.WriteFile(brokenTokenPath, []byte("{malformed json"), 0o600); err != nil {
		t.Fatalf("corrupting broken token file: %v", err)
	}

	badChallengeEndpoint := mcpCanonicalEndpoint(t, badChallenge.Endpoint)
	badChallengePath := filepath.Join(storeRoot, "challenges", mcpauth.EndpointKey(badChallengeEndpoint)+".json")
	if err := os.WriteFile(badChallengePath, []byte("{malformed challenge"), 0o600); err != nil {
		t.Fatalf("corrupting challenge file: %v", err)
	}

	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"healthy-a":     {"type": "http", "url": healthyA.Endpoint},
		"broken":        {"type": "http", "url": broken.Endpoint},
		"bad-challenge": {"type": "http", "url": badChallenge.Endpoint},
		"healthy-z":     {"type": "http", "url": healthyZ.Endpoint},
	})

	var rawStdout, stderr bytes.Buffer
	bufferedStdout := bufio.NewWriter(&rawStdout)
	if err := runMCP([]string{
		"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
	}, strings.NewReader(""), bufferedStdout, &stderr); err != nil {
		t.Fatalf("mcp status with one corrupt server row failed = %v (stderr=%s)", err, stderr.String())
	}
	// Do not flush bufferedStdout here: runMCPStatus must flush stdout itself.
	rows, names := parseMCPStatusOutput(t, rawStdout.String())
	if !slices.Equal(names, []string{"bad-challenge", "broken", "healthy-a", "healthy-z"}) {
		t.Fatalf("status row names = %v, want [bad-challenge broken healthy-a healthy-z]\nstdout=%s", names, rawStdout.String())
	}
	if rows["healthy-a"]["status"] != "available" || rows["healthy-a"]["oauth"] != "signed_in" {
		t.Fatalf("healthy-a row = %v, want available signed_in", rows["healthy-a"])
	}
	if rows["healthy-z"]["status"] != "available" || rows["healthy-z"]["oauth"] != "unsigned" {
		t.Fatalf("healthy-z row = %v, want available unsigned", rows["healthy-z"])
	}
	if rows["broken"]["transport"] != "http" || rows["broken"]["status"] != "available" || rows["broken"]["oauth"] != "error" || rows["broken"]["error"] == "" {
		t.Fatalf("broken row = %v, want transport=http status=available oauth=error with non-empty error field", rows["broken"])
	}
	if rows["bad-challenge"]["transport"] != "http" || rows["bad-challenge"]["status"] != "available" || rows["bad-challenge"]["oauth"] != "unsigned" || rows["bad-challenge"]["error"] == "" {
		t.Fatalf("bad-challenge row = %v, want transport=http status=available oauth=unsigned with non-empty error field", rows["bad-challenge"])
	}
	combined := rawStdout.String() + stderr.String()
	for _, secret := range []string{"healthy-access-secret", "broken-access-secret", brokenTokenPath, badChallengePath} {
		if strings.Contains(combined, secret) {
			t.Fatalf("degraded status output leaked %q:\n%s", secret, combined)
		}
	}
}

func TestMCPStatusEncodesWhitespaceAndControlCharactersInNames(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", t.TempDir())

	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	endpointURL := closed.URL + "/mcp"
	closed.Close()
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"Google Drive":        {"type": "http", "url": endpointURL},
		"Control\tName\nLine": {"type": "http", "url": endpointURL},
	})

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status", "--dir", t.TempDir(), "--state-dir", filepath.Join(t.TempDir(), "state"), "--mcp-config", configPath,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}
	rows, names := parseMCPStatusOutput(t, stdout.String())
	wantNames := []string{"Control\tName\nLine", "Google Drive"}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("status row names = %q, want %q\nstdout=%s", names, wantNames, stdout.String())
	}
	if lines := strings.Split(strings.TrimSpace(stdout.String()), "\n"); len(lines) != 2 {
		t.Fatalf("status emitted %d lines for two configured names, want 2:\n%s", len(lines), stdout.String())
	}
	for _, name := range wantNames {
		row, ok := rows[name]
		if !ok {
			t.Fatalf("status rows missing recovered name %q: %v\nstdout=%s", name, rows, stdout.String())
		}
		if row["name"] != name || row["transport"] != "http" {
			t.Fatalf("row for %q = %v, want recovered name and transport=http", name, row)
		}
	}
}

func TestMCPLoginRedirectInputErrors(t *testing.T) {
	// Not parallel: injects TLS CA into http.DefaultTransport.
	newLoginEnv := func(t *testing.T) (*mcpOAuthTestServer, string, string) {
		t.Helper()
		oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, prmScopes: []string{"read"}})
		trustMCPTestServers(t, oauth)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   oauth.Endpoint,
				"oauth": map[string]any{"clientId": "config-client", "scopes": []string{"read"}},
			},
		})
		return oauth, configPath, filepath.Join(t.TempDir(), "state")
	}
	wrongStateRedirect := func(t *testing.T, redirectURL string) string {
		t.Helper()
		parsed, err := url.Parse(redirectURL)
		if err != nil {
			t.Fatalf("parse redirect URL: %v", err)
		}
		query := parsed.Query()
		query.Set("state", "wrong-state")
		parsed.RawQuery = query.Encode()
		return parsed.String()
	}
	storeHasToken := func(t *testing.T, oauth *mcpOAuthTestServer, stateDir string) bool {
		t.Helper()
		store, err := mcpauth.OpenStore(filepath.Join(stateDir, "mcp-oauth"))
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		records, err := store.ListTokens(mcpCanonicalEndpoint(t, oauth.Endpoint))
		if err != nil {
			t.Fatalf("ListTokens: %v", err)
		}
		return len(records) > 0
	}

	t.Run("terminal redirect prompt reprompts and completes with same flow", func(t *testing.T) {
		master, slave, ok := openMCPTestPTY(t)
		if !ok {
			t.Skip("pseudo terminal unavailable")
		}
		defer master.Close()
		defer slave.Close()
		oauth, configPath, stateDir := newLoginEnv(t)
		workDir := t.TempDir()

		output := &mcpSyncBuffer{}
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			buf := make([]byte, 4096)
			for {
				n, err := master.Read(buf)
				if n > 0 {
					_, _ = output.Write(buf[:n])
				}
				if err != nil {
					return
				}
			}
		}()
		errCh := make(chan error, 1)
		go func() {
			errCh <- runMCP([]string{
				"login", "--dir", workDir, "--state-dir", stateDir,
				"--mcp-config", configPath, "--no-browser", "alpha",
			}, slave, slave, slave)
		}()
		fields := waitForMCPFields(t, output, "authorize_url", "flow_id", "redirect_uri")
		redirectURL := authorizeMCPURL(t, oauth, fields["authorize_url"])
		badRedirectURL := wrongStateRedirect(t, redirectURL)
		waitForMCPEcho(t, slave, false)
		beforeLines := strings.Count(output.String(), "\n")
		if _, err := master.WriteString(badRedirectURL + "\n"); err != nil {
			t.Fatalf("writing bad redirect URL to terminal: %v", err)
		}
		testwait.Until(t, "terminal redirect rejection output", func() bool {
			return strings.Count(output.String(), "\n") > beforeLines
		})
		waitForMCPEcho(t, slave, false)
		if _, err := master.WriteString(redirectURL + "\n"); err != nil {
			t.Fatalf("writing corrected redirect URL to terminal: %v", err)
		}
		if err := waitForMCPChannel(t, "terminal login after corrected redirect", errCh); err != nil {
			t.Fatalf("login error = %v (terminal output=%s)", err, output.String())
		}
		_ = slave.Close()
		_ = master.Close()
		<-readDone
		if !storeHasToken(t, oauth, stateDir) {
			t.Fatal("corrected terminal redirect did not store a token")
		}
		assertNoMCPSecretLeak(t, "terminal redirect reprompt", output.String(),
			"issued-access-token-value", "issued-refresh-token-value", "auth-code-", redirectURL)
	})

	t.Run("pipe returns first correctable redirect error without reprompt", func(t *testing.T) {
		oauth, configPath, stateDir := newLoginEnv(t)
		workDir := t.TempDir()

		stdinR, stdinW, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe: %v", err)
		}
		defer stdinR.Close()
		defer stdinW.Close()
		stdout := &mcpSyncBuffer{}
		stderr := &mcpSyncBuffer{}
		errCh := make(chan error, 1)
		go func() {
			errCh <- runMCP([]string{
				"login", "--dir", workDir, "--state-dir", stateDir,
				"--mcp-config", configPath, "--no-browser", "alpha",
			}, stdinR, stdout, stderr)
		}()
		fields := waitForMCPFields(t, stdout, "authorize_url", "flow_id", "redirect_uri")
		redirectURL := authorizeMCPURL(t, oauth, fields["authorize_url"])
		badRedirectURL := wrongStateRedirect(t, redirectURL)
		if _, err := fmt.Fprintf(stdinW, "%s\n%s\n", badRedirectURL, redirectURL); err != nil {
			t.Fatalf("writing redirect lines: %v", err)
		}
		_ = stdinW.Close()
		err = waitForMCPChannel(t, "piped login with wrong state", errCh)
		if err == nil {
			t.Fatalf("piped login succeeded on a wrong-state redirect (stdout=%s stderr=%s)", stdout.String(), stderr.String())
		}
		authErr, ok := errors.AsType[*mcpauth.AuthError](err)
		if !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
			t.Fatalf("piped login error = %T %v, want configuration AuthError", err, err)
		}
		if storeHasToken(t, oauth, stateDir) || len(oauth.RequestsFor("/token")) != 0 {
			t.Fatal("piped login retried or exchanged a token after the first bad redirect line")
		}
		assertNoMCPSecretLeak(t, "piped redirect failure", stdout.String()+stderr.String(),
			"issued-access-token-value", "issued-refresh-token-value", "auth-code-", redirectURL)
	})
}

func TestMCPStatusUsesSharedLiveChallengeValidation(t *testing.T) {
	// Not parallel: injects TLS CA into http.DefaultTransport.
	invalidURLSrv := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	oversizedURLSrv := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	trustMCPTestServers(t, invalidURLSrv, oversizedURLSrv)

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	if _, err := mcpauth.OpenStore(storeRoot); err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	writeRawChallenge := func(endpoint, metadataURL string, scopes []string) {
		t.Helper()
		data, err := json.Marshal(mcpauth.ChallengeRecord{
			Version:             1,
			Endpoint:            endpoint,
			ConfigFingerprint:   mcpauth.EndpointFingerprint(endpoint, &mcpauth.Config{}),
			ResourceMetadataURL: metadataURL,
			Scopes:              scopes,
			ObservedAt:          time.Now(),
		})
		if err != nil {
			t.Fatalf("marshal challenge: %v", err)
		}
		path := filepath.Join(storeRoot, "challenges", mcpauth.EndpointKey(endpoint)+".json")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatalf("write raw challenge: %v", err)
		}
	}

	invalidEndpoint := mcpCanonicalEndpoint(t, invalidURLSrv.Endpoint)
	writeRawChallenge(invalidEndpoint, "http://evil.example.test/prm", []string{"files:read"})

	oversizedEndpoint := mcpCanonicalEndpoint(t, oversizedURLSrv.Endpoint)
	writeRawChallenge(oversizedEndpoint, "https://oversized.example.test/"+strings.Repeat("a", 8192), []string{"files:write"})

	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"invalid-url":   {"type": "http", "url": invalidURLSrv.Endpoint},
		"oversized-url": {"type": "http", "url": oversizedURLSrv.Endpoint},
	})

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	if got := rows["invalid-url"]; got["oauth"] != "needs_auth" || got["pending_scopes"] != "files:read" || got["error"] != "" {
		t.Fatalf("invalid-url row = %v, want oauth=needs_auth pending_scopes=files:read without error", got)
	}
	if got := rows["oversized-url"]; got["error"] != "challenge_unreadable" {
		t.Fatalf("oversized-url row = %v, want error=challenge_unreadable", got)
	}
}

func TestMCPStatusEmitsResolverWarningsAndProbeErrorsAndFlushes(t *testing.T) {
	// Not parallel: mutates process-wide XDG_CONFIG_HOME and injects TLS CA.
	healthy := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	gated := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, challengeScope: "files:admin", prmScopes: []string{"files:admin"}})
	trustMCPTestServers(t, healthy, gated)

	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	globalDir := filepath.Join(configHome, "evener")
	if err := os.MkdirAll(globalDir, 0o755); err != nil {
		t.Fatalf("mkdir global config dir: %v", err)
	}
	// Global config contains one healthy server, one gated server, one missing
	// stdio command, and one malformed server row (unset variable).
	globalBody := fmt.Sprintf(`{"mcpServers":{
		"healthy":{"type":"http","url":%q},
		"gated":{"type":"http","url":%q},
		"missing-bin":{"type":"stdio","command":"evener-definitely-missing-mcp-cmd"},
		"malformed":{"type":"http","url":"${EVENER_TEST_UNSET_MCP_URL}"}
	}}`, healthy.Endpoint, gated.Endpoint)
	if err := os.WriteFile(filepath.Join(globalDir, "mcp.json"), []byte(globalBody), 0o600); err != nil {
		t.Fatalf("write global mcp.json: %v", err)
	}

	stateDir := filepath.Join(t.TempDir(), "state")
	var rawStdout, rawStderr bytes.Buffer
	bufferedStdout := bufio.NewWriter(&rawStdout)
	bufferedStderr := bufio.NewWriter(&rawStderr)
	if err := runMCP([]string{
		"status", "--dir", t.TempDir(), "--state-dir", stateDir,
	}, strings.NewReader(""), bufferedStdout, bufferedStderr); err != nil {
		t.Fatalf("mcp status failed = %v (stderr=%s)", err, rawStderr.String())
	}
	// Do NOT manually flush bufferedStdout or bufferedStderr: runMCPStatus must flush both.
	rows, names := parseMCPStatusOutput(t, rawStdout.String())
	if !slices.Equal(names, []string{"gated", "healthy", "missing-bin"}) {
		t.Fatalf("status rows = %v, want [gated healthy missing-bin]\nstdout=%s\nstderr=%s", names, rawStdout.String(), rawStderr.String())
	}
	if rows["healthy"]["status"] != "available" {
		t.Fatalf("healthy row = %v, want available", rows["healthy"])
	}
	if rows["missing-bin"]["status"] != "missing" {
		t.Fatalf("missing-bin row = %v, want missing", rows["missing-bin"])
	}
	errOut := rawStderr.String()
	if !strings.Contains(errOut, "malformed") {
		t.Fatalf("stderr did not surface resolver warning for malformed row:\n%s", errOut)
	}
	if !strings.Contains(errOut, "missing-bin") {
		t.Fatalf("stderr did not surface per-probe error for missing-bin:\n%s", errOut)
	}
	if !strings.Contains(errOut, "gated") || !strings.Contains(errOut, "files:admin") {
		t.Fatalf("stderr did not surface per-probe auth error detail with required scopes for gated:\n%s", errOut)
	}
}

func TestMCPStatusSurfacesDeniedScopesAndUsesStatusForConfig(t *testing.T) {
	// Not parallel: injects TLS CA into http.DefaultTransport.
	deniedOnly := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read", "files:write"}})
	mixed := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read", "files:write", "notes:write"}})
	mismatch := startMCPOAuthTestServer(t, mcpOAuthTestOptions{prmScopes: []string{"read"}})
	trustMCPTestServers(t, deniedOnly, mixed, mismatch)

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")

	deniedRec := mcpTestTokenRecord(deniedOnly.URL, mcpCanonicalEndpoint(t, deniedOnly.Endpoint))
	deniedRec.RequestedScopes = []string{"read", "admin:read", "admin:write"}
	deniedRec.GrantedScopes = []string{"read"}
	deniedRec.PendingRequiredScopes = []string{"admin:read", "admin:write"}
	deniedRec.DeniedScopeSets = [][]string{{"admin:read", "admin:write"}}
	seedMCPTokenRecord(t, storeRoot, deniedRec)

	mixedRec := mcpTestTokenRecord(mixed.URL, mcpCanonicalEndpoint(t, mixed.Endpoint))
	mixedRec.RequestedScopes = []string{"read", "files:write"}
	mixedRec.GrantedScopes = []string{"read"}
	mixedRec.PendingRequiredScopes = []string{"files:write", "notes:write"}
	mixedRec.DeniedScopeSets = [][]string{{"files:write"}}
	seedMCPTokenRecord(t, storeRoot, mixedRec)

	mismatchRec := mcpTestTokenRecord(mismatch.URL, mcpCanonicalEndpoint(t, mismatch.Endpoint))
	mismatchRec.ClientID = "other-client"
	seedMCPTokenRecord(t, storeRoot, mismatchRec)

	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"denied-only": {"type": "http", "url": deniedOnly.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
		"mixed":       {"type": "http", "url": mixed.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
		"mismatch":    {"type": "http", "url": mismatch.Endpoint, "oauth": map[string]any{"clientId": "config-client"}},
	})

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	if rows["denied-only"]["oauth"] != "signed_in" || rows["denied-only"]["denied_scopes"] != "admin:read+admin:write" || rows["denied-only"]["pending_scopes"] != "" {
		t.Fatalf("denied-only row = %v, want signed_in with denied_scopes=admin:read+admin:write and no pending_scopes", rows["denied-only"])
	}
	if rows["mixed"]["oauth"] != "signed_in" || rows["mixed"]["pending_scopes"] != "notes:write" || rows["mixed"]["denied_scopes"] != "files:write" {
		t.Fatalf("mixed row = %v, want signed_in with pending_scopes=notes:write and denied_scopes=files:write", rows["mixed"])
	}
	if rows["mismatch"]["oauth"] != "unsigned" {
		t.Fatalf("mismatch row = %v, want unsigned when stored token client does not match configured clientId", rows["mismatch"])
	}
}

func waitForMCPEcho(t *testing.T, terminal *os.File, want bool) {
	t.Helper()
	testwait.Until(t, fmt.Sprintf("terminal echo enabled=%t", want), func() bool {
		enabled, err := mcpPTYEchoEnabled(terminal)
		return err == nil && enabled == want
	})
}

func TestMCPLogoutAndAll(t *testing.T) {
	// Not parallel: injection of the TLS CA into http.DefaultTransport is
	// process-wide.
	t.Run("removes endpoint token and challenge offline and keeps clients", func(t *testing.T) {
		closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		endpointURL := closed.URL + "/mcp"
		closed.Close()
		endpoint := mcpCanonicalEndpoint(t, endpointURL)
		issuer := "https://issuer.example.test"

		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"alpha": {"type": "http", "url": endpointURL},
		})
		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		record := mcpTestTokenRecord(issuer, endpoint)
		record.AccessToken = "offline-access-secret"
		seedMCPTokenRecord(t, storeRoot, record)

		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		if err := store.SaveChallenge(mcpauth.ChallengeRecord{
			Version:           1,
			Endpoint:          endpoint,
			ConfigFingerprint: mcpauth.EndpointFingerprint(endpoint, &mcpauth.Config{}),
			ObservedAt:        time.Now(),
			Scopes:            []string{"read"},
		}); err != nil {
			t.Fatalf("SaveChallenge: %v", err)
		}
		if err := store.SaveClient(mcpauth.ClientRecord{
			Version:     1,
			Issuer:      issuer,
			Source:      mcpauth.ClientSourceManual,
			ClientID:    "manual-client",
			RedirectURI: mcpauth.DefaultRedirectURI,
			Endpoint:    endpoint,
		}); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}

		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
			"--mcp-config", configPath, "alpha",
		}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("mcp logout error = %v (stderr=%s)", err, stderr.String())
		}
		if got := parseMCPFields(t, stdout.String())["deleted"]; got != "true" {
			t.Fatalf("logout stdout = %q, want deleted=true", stdout.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("logout stderr = %q, want empty", stderr.String())
		}
		if strings.Contains(stdout.String()+stderr.String(), "offline-access-secret") {
			t.Fatal("logout output leaked the stored access token")
		}
		if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 0 {
			t.Fatalf("tokens after logout = %+v, err = %v; want none", tokens, err)
		}
		if _, found, err := store.LoadChallenge(endpoint); err != nil || found {
			t.Fatalf("challenge after logout found=%t, err=%v; want none", found, err)
		}
		if client, found, err := store.LoadManualClient(issuer, endpoint, mcpauth.DefaultRedirectURI); err != nil || !found || client.ClientID != "manual-client" {
			t.Fatalf("cached client after logout = (%+v, found=%v, err=%v), want cached manual client retained", client, found, err)
		}

		stdout.Reset()
		stderr.Reset()
		if err := runMCP([]string{
			"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
			"--mcp-config", configPath, "alpha",
		}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("second logout error = %v", err)
		}
		if got := parseMCPFields(t, stdout.String())["deleted"]; got != "false" {
			t.Fatalf("second logout stdout = %q, want deleted=false", stdout.String())
		}
	})

	t.Run("shares host state root with a session and clears CLI token on logout", func(t *testing.T) {
		stateHome := t.TempDir()
		t.Setenv("XDG_STATE_HOME", stateHome)
		t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", "")
		oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, prmScopes: []string{"read"}})
		trustMCPTestServers(t, oauth)
		oauthCfg := mcpauth.Config{ClientID: "config-client", Scopes: []string{"read"}}
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   oauth.Endpoint,
				"oauth": map[string]any{"clientId": oauthCfg.ClientID, "scopes": oauthCfg.Scopes},
			},
		})
		workDir := t.TempDir()
		storeRoot := filepath.Join(stateHome, "evener", "mcp-oauth")
		endpoint := mcpCanonicalEndpoint(t, oauth.Endpoint)

		stdinR, stdinW := io.Pipe()
		defer stdinW.Close()
		stdout := &mcpSyncBuffer{}
		stderr := &mcpSyncBuffer{}
		errCh := make(chan error, 1)
		go func() {
			errCh <- runMCP([]string{
				"login", "--dir", workDir, "--mcp-config", configPath, "--no-browser", "alpha",
			}, stdinR, stdout, stderr)
		}()
		authorizeFields := waitForMCPFields(t, stdout, "authorize_url", "flow_id", "redirect_uri")
		redirectURL := authorizeMCPURL(t, oauth, authorizeFields["authorize_url"])
		if _, err := fmt.Fprintln(stdinW, redirectURL); err != nil {
			t.Fatalf("writing redirect URL: %v", err)
		}
		if err := waitForMCPChannel(t, "shared-store login", errCh); err != nil {
			t.Fatalf("login error = %v (stderr=%s)", err, stderr.String())
		}
		for _, secret := range []string{"issued-access-token-value", "issued-refresh-token-value", "auth-code-", redirectURL} {
			if strings.Contains(stdout.String()+stderr.String(), secret) {
				t.Fatalf("shared-store login output leaked %q", secret)
			}
		}

		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore(shared state root): %v", err)
		}
		records, err := store.ListTokens(endpoint)
		if err != nil || len(records) != 1 || records[0].AccessToken != "issued-access-token-value" {
			t.Fatalf("stored tokens = %+v, err = %v; want the CLI login token", records, err)
		}

		auth := mcpauth.NewAuthenticator(store, oauth.srv.Client())
		sessionClient, err := auth.NewHTTPClient(oauth.srv.Client(), endpoint, oauthCfg, mcpauth.ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient(session): %v", err)
		}
		response, err := sessionClient.Get(oauth.Endpoint)
		if err != nil {
			t.Fatalf("session request using CLI token: %v", err)
		}
		if response.StatusCode == http.StatusUnauthorized {
			response.Body.Close()
			t.Fatal("session request using CLI token was unauthorized")
		}
		response.Body.Close()
		requests := oauth.RequestsFor("/mcp")
		if len(requests) == 0 || requests[len(requests)-1].Header.Get("Authorization") != "Bearer issued-access-token-value" {
			t.Fatalf("session request did not use the stored CLI token: %+v", requests)
		}

		var logoutOut, logoutErr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--dir", workDir, "--mcp-config", configPath, "alpha",
		}, strings.NewReader(""), &logoutOut, &logoutErr); err != nil {
			t.Fatalf("shared-store logout error = %v (stderr=%s)", err, logoutErr.String())
		}
		if got := parseMCPFields(t, logoutOut.String())["deleted"]; got != "true" {
			t.Fatalf("shared-store logout stdout = %q, want deleted=true", logoutOut.String())
		}
		if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 0 {
			t.Fatalf("tokens after shared-store logout = %+v, err = %v; want none", tokens, err)
		}
		fresh := mcpauth.NewAuthenticator(store, oauth.srv.Client())
		freshClient, err := fresh.NewHTTPClient(oauth.srv.Client(), endpoint, oauthCfg, mcpauth.ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient(fresh session): %v", err)
		}
		if response, err := freshClient.Get(oauth.Endpoint); err == nil {
			defer response.Body.Close()
			if response.StatusCode != http.StatusUnauthorized {
				t.Fatalf("fresh session after logout status = %d, want unauthorized", response.StatusCode)
			}
		} else {
			if _, ok := errors.AsType[*mcpauth.AuthError](err); !ok {
				t.Fatalf("fresh session after logout error = %v, want auth failure", err)
			}
		}
	})

	t.Run("local deletion failure returns an error", func(t *testing.T) {
		endpointURL := "http://127.0.0.1:1/mcp"
		endpoint := mcpCanonicalEndpoint(t, endpointURL)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"alpha": {"type": "http", "url": endpointURL},
		})
		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		issuer := "https://issuer.example.test"
		record := mcpTestTokenRecord(issuer, endpoint)
		record.AccessToken = "local-failure-access-secret"
		seedMCPTokenRecord(t, storeRoot, record)
		lockPath := filepath.Join(storeRoot, "locks", "token-"+mcpauth.CredentialKey(issuer, endpoint)+".lock")
		if err := os.Remove(lockPath); err != nil {
			t.Fatalf("removing token lock file: %v", err)
		}
		if err := os.Mkdir(lockPath, 0o700); err != nil {
			t.Fatalf("blocking token lock file: %v", err)
		}

		var stdout, stderr bytes.Buffer
		err := runMCP([]string{
			"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
			"--mcp-config", configPath, "alpha",
		}, strings.NewReader(""), &stdout, &stderr)
		if err == nil {
			t.Fatal("logout reported success despite a local lock failure")
		}
		if strings.Contains(stdout.String(), "deleted=true") {
			t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
		}
		if strings.Contains(stdout.String()+stderr.String(), "local-failure-access-secret") {
			t.Fatal("failed logout output leaked the stored access token")
		}
		if err := os.Remove(lockPath); err != nil {
			t.Fatalf("removing blocked token lock path: %v", err)
		}
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 1 {
			t.Fatalf("tokens after failed logout = %+v, err = %v; want the record preserved", tokens, err)
		}
	})

	t.Run("revocation failure emits a sanitized warning after removal", func(t *testing.T) {
		const (
			rawBody       = `{"error":"server_error","error_description":"RAW-AS-BODY-secret-should-not-print"}`
			refreshSecret = "stored-revocation-refresh-secret"
			accessSecret  = "stored-revocation-access-secret"
		)
		oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{
			revocationStatus: http.StatusInternalServerError,
			revocationBody:   rawBody,
		})
		trustMCPTestServers(t, oauth)
		endpoint := mcpCanonicalEndpoint(t, oauth.Endpoint)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"alpha": {
				"type":  "http",
				"url":   oauth.Endpoint,
				"oauth": map[string]any{"clientId": "config-client"},
			},
		})
		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		record := mcpTestTokenRecord(oauth.URL, endpoint)
		record.AccessToken = accessSecret
		record.RefreshToken = refreshSecret
		record.RevocationEndpoint = oauth.URL + "/revoke"
		record.RevocationAuthMethod = "none"
		seedMCPTokenRecord(t, storeRoot, record)

		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
			"--mcp-config", configPath, "alpha",
		}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("logout with revocation failure error = %v (stderr=%s)", err, stderr.String())
		}
		if got := parseMCPFields(t, stdout.String())["deleted"]; got != "true" {
			t.Fatalf("logout stdout = %q, want deleted=true", stdout.String())
		}
		warning, ok := parseMCPWarning(t, stderr.String())
		if !ok || strings.TrimSpace(warning) == "" {
			t.Fatalf("logout stderr = %q, want a sanitized warning= line", stderr.String())
		}
		output := stdout.String() + stderr.String()
		for _, leaked := range []string{refreshSecret, accessSecret, rawBody, "RAW-AS-BODY-secret-should-not-print"} {
			if strings.Contains(output, leaked) {
				t.Fatalf("logout output leaked %q:\n%s", leaked, output)
			}
		}
		if requests := oauth.RequestsFor("/revoke"); len(requests) != 1 {
			t.Fatalf("revocation requests = %d, want 1", len(requests))
		}
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 0 {
			t.Fatalf("tokens after revocation warning = %+v, err = %v; want none", tokens, err)
		}
	})

	t.Run("--all removes tokens challenges and cached clients", func(t *testing.T) {
		endpoint := mcpCanonicalEndpoint(t, "https://all.example.test/mcp")
		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", endpoint)
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}

		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{"logout", "--all", "--state-dir", stateDir},
			strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("logout --all error = %v (stderr=%s)", err, stderr.String())
		}
		if got := parseMCPFields(t, stdout.String())["deleted"]; got != "true" {
			t.Fatalf("logout --all stdout = %q, want deleted=true", stdout.String())
		}
		if _, found, err := store.LoadToken("https://issuer.example.test", endpoint); err != nil || found {
			t.Fatalf("token after --all: found=%v err=%v; want absent", found, err)
		}
		if _, found, err := store.LoadChallenge(endpoint); err != nil || found {
			t.Fatalf("challenge after --all: found=%v err=%v; want absent", found, err)
		}
		if _, found, err := store.LoadManualClient("https://issuer.example.test", endpoint, mcpauth.DefaultRedirectURI); err != nil || found {
			t.Fatalf("client after --all: found=%v err=%v; want absent", found, err)
		}
	})

	t.Run("--all revokes confidential configured client using resolved secret and tolerates broken config", func(t *testing.T) {
		const (
			clientID      = "bulk-conf-client"
			clientSecret  = "bulk-conf-secret-marker"
			refreshSecret = "bulk-conf-refresh-marker"
		)
		oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{})
		trustMCPTestServers(t, oauth)
		endpoint := mcpCanonicalEndpoint(t, oauth.Endpoint)
		configPath := filepath.Join(t.TempDir(), "mcp.json")
		writeMCPConfigFile(t, configPath, map[string]map[string]any{
			"alpha": {
				"type": "http",
				"url":  oauth.Endpoint,
				"oauth": map[string]any{
					"clientId":     clientID,
					"clientSecret": clientSecret,
				},
			},
		})
		stateDir := filepath.Join(t.TempDir(), "state")
		storeRoot := filepath.Join(stateDir, "mcp-oauth")
		record := mcpTestTokenRecord(oauth.URL, endpoint)
		record.ClientID = clientID
		record.ClientSource = mcpauth.ClientSourceConfig
		record.RefreshToken = refreshSecret
		record.RevocationEndpoint = oauth.URL + "/revoke"
		record.RevocationAuthMethod = "client_secret_basic"
		seedMCPTokenRecord(t, storeRoot, record)

		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--all", "--dir", t.TempDir(), "--state-dir", stateDir,
			"--mcp-config", configPath,
		}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("logout --all error = %v (stderr=%s)", err, stderr.String())
		}
		if got := parseMCPFields(t, stdout.String())["deleted"]; got != "true" {
			t.Fatalf("logout --all stdout = %q, want deleted=true", stdout.String())
		}
		if strings.TrimSpace(stderr.String()) != "" {
			t.Fatalf("logout --all stderr = %q, want no revocation warning", stderr.String())
		}
		requests := oauth.RequestsFor("/revoke")
		if len(requests) != 1 {
			t.Fatalf("revocation requests = %d, want 1", len(requests))
		}
		req := &http.Request{Header: requests[0].Header}
		gotID, gotSecret, ok := req.BasicAuth()
		if !ok || gotID != clientID || gotSecret != clientSecret {
			t.Fatalf("revocation BasicAuth = (%q, %q, ok=%v), want (%q, %q, true)", gotID, gotSecret, ok, clientID, clientSecret)
		}
		for _, secret := range []string{clientSecret, refreshSecret} {
			if strings.Contains(stdout.String()+stderr.String(), secret) {
				t.Fatalf("logout --all output leaked secret %q", secret)
			}
		}

		// If config resolution fails, logout --all still removes local records
		// and surfaces a sanitized revocation warning instead of failing.
		seedMCPTokenRecord(t, storeRoot, record)
		var brokenOut, brokenErr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--all", "--dir", t.TempDir(), "--state-dir", stateDir,
			"--mcp-config", filepath.Join(t.TempDir(), "missing.mcp.json"),
		}, strings.NewReader(""), &brokenOut, &brokenErr); err != nil {
			t.Fatalf("logout --all with missing config error = %v (stderr=%s)", err, brokenErr.String())
		}
		if got := parseMCPFields(t, brokenOut.String())["deleted"]; got != "true" {
			t.Fatalf("logout --all (broken config) stdout = %q, want deleted=true", brokenOut.String())
		}
		if warning, ok := parseMCPWarning(t, brokenErr.String()); !ok || strings.TrimSpace(warning) == "" {
			t.Fatalf("logout --all (broken config) stderr = %q, want sanitized revocation warning", brokenErr.String())
		}
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		if _, found, err := store.LoadToken(record.Issuer, endpoint); err != nil || found {
			t.Fatalf("token after broken-config logout --all: found=%v err=%v; want absent", found, err)
		}
	})

	t.Run("validates the target argument", func(t *testing.T) {
		stateDir := t.TempDir()
		for _, args := range [][]string{
			{"logout", "--state-dir", stateDir},
			{"logout", "--all", "--state-dir", stateDir, "alpha"},
		} {
			var stdout, stderr bytes.Buffer
			if err := runMCP(args, strings.NewReader(""), &stdout, &stderr); err == nil {
				t.Fatalf("runMCP(%v) succeeded, want a target-argument error", args)
			}
		}
	})
}

func seedMCPTokenChallengeClient(t *testing.T, storeRoot, issuer, endpoint string) {
	t.Helper()
	seedMCPTokenRecord(t, storeRoot, mcpTestTokenRecord(issuer, endpoint))
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore(%s): %v", storeRoot, err)
	}
	if err := store.SaveChallenge(mcpauth.ChallengeRecord{
		Version:           1,
		Endpoint:          endpoint,
		ConfigFingerprint: mcpauth.EndpointFingerprint(endpoint, &mcpauth.Config{}),
		ObservedAt:        time.Now(),
	}); err != nil {
		t.Fatalf("SaveChallenge(%s): %v", storeRoot, err)
	}
	if err := store.SaveClient(mcpauth.ClientRecord{
		Version:     1,
		Issuer:      issuer,
		Source:      mcpauth.ClientSourceManual,
		ClientID:    "manual-client",
		RedirectURI: mcpauth.DefaultRedirectURI,
		Endpoint:    endpoint,
	}); err != nil {
		t.Fatalf("SaveClient(%s): %v", storeRoot, err)
	}
}

func TestMCPStateRootResolution(t *testing.T) {
	// Not parallel: t.Setenv and t.Chdir mutate process-wide state.
	const issuer = "https://issuer.example.test"

	t.Run("explicit --state-dir overrides hub-carried root", func(t *testing.T) {
		envRoot := filepath.Join(t.TempDir(), "hub-carried")
		t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", envRoot)
		t.Setenv("EVENER_HUB_SPAWNED", "1")
		envEndpoint := mcpCanonicalEndpoint(t, "https://env.example.test/mcp")
		seedMCPTokenChallengeClient(t, envRoot, issuer, envEndpoint)

		overrideDir := filepath.Join(t.TempDir(), "override-state")
		overrideRoot := filepath.Join(overrideDir, "mcp-oauth")
		overrideEndpoint := mcpCanonicalEndpoint(t, "https://override.example.test/mcp")
		seedMCPTokenChallengeClient(t, overrideRoot, issuer, overrideEndpoint)

		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--all", "--state-dir", overrideDir,
		}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("mcp logout --all error = %v (stderr=%s)", err, stderr.String())
		}
		if got := parseMCPFields(t, stdout.String())["deleted"]; got != "true" {
			t.Fatalf("logout stdout = %q, want deleted=true from the override root", stdout.String())
		}
		overrideStore, err := mcpauth.OpenStore(overrideRoot)
		if err != nil {
			t.Fatalf("OpenStore(override): %v", err)
		}
		if tokens, err := overrideStore.ListTokens(overrideEndpoint); err != nil || len(tokens) != 0 {
			t.Fatalf("override tokens after logout = %+v, err = %v; want none", tokens, err)
		}
		if _, found, err := overrideStore.LoadChallenge(overrideEndpoint); err != nil || found {
			t.Fatalf("override challenge after logout: found=%v err=%v; want absent", found, err)
		}
		if _, found, err := overrideStore.LoadManualClient(issuer, overrideEndpoint, mcpauth.DefaultRedirectURI); err != nil || found {
			t.Fatalf("override client after logout: found=%v err=%v; want absent", found, err)
		}

		envStore, err := mcpauth.OpenStore(envRoot)
		if err != nil {
			t.Fatalf("OpenStore(env): %v", err)
		}
		if tokens, err := envStore.ListTokens(envEndpoint); err != nil || len(tokens) != 1 {
			t.Fatalf("hub-carried tokens after override logout = %+v, err = %v; want preserved", tokens, err)
		}
		if _, found, err := envStore.LoadChallenge(envEndpoint); err != nil || !found {
			t.Fatalf("hub-carried challenge after override logout found=%t, err=%v; want preserved", found, err)
		}
		if client, found, err := envStore.LoadManualClient(issuer, envEndpoint, mcpauth.DefaultRedirectURI); err != nil || !found || client.ClientID != "manual-client" {
			t.Fatalf("hub-carried client after override logout = (%+v, found=%v, err=%v); want preserved", client, found, err)
		}
	})

	t.Run("without --state-dir uses hub-carried root", func(t *testing.T) {
		stateHome := t.TempDir()
		t.Setenv("XDG_STATE_HOME", stateHome)
		envRoot := filepath.Join(t.TempDir(), "hub-carried")
		t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", envRoot)
		envEndpoint := mcpCanonicalEndpoint(t, "https://carried.example.test/mcp")
		seedMCPTokenRecord(t, envRoot, mcpTestTokenRecord(issuer, envEndpoint))
		defaultRoot := filepath.Join(stateHome, "evener", "mcp-oauth")
		defaultEndpoint := mcpCanonicalEndpoint(t, "https://default.example.test/mcp")
		seedMCPTokenRecord(t, defaultRoot, mcpTestTokenRecord(issuer, defaultEndpoint))

		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{"logout", "--all"}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("mcp logout --all error = %v (stderr=%s)", err, stderr.String())
		}
		if got := parseMCPFields(t, stdout.String())["deleted"]; got != "true" {
			t.Fatalf("logout stdout = %q, want deleted=true from the hub-carried root", stdout.String())
		}
		envStore, err := mcpauth.OpenStore(envRoot)
		if err != nil {
			t.Fatalf("OpenStore(env): %v", err)
		}
		if tokens, err := envStore.ListTokens(envEndpoint); err != nil || len(tokens) != 0 {
			t.Fatalf("hub-carried tokens after logout = %+v, err = %v; want none", tokens, err)
		}
		defaultStore, err := mcpauth.OpenStore(defaultRoot)
		if err != nil {
			t.Fatalf("OpenStore(default): %v", err)
		}
		if tokens, err := defaultStore.ListTokens(defaultEndpoint); err != nil || len(tokens) != 1 {
			t.Fatalf("default-root tokens after carried logout = %+v, err = %v; want preserved", tokens, err)
		}
	})

	t.Run("explicit --state-dir preserves trailing space", func(t *testing.T) {
		t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", "")
		parent := t.TempDir()
		exactDir := filepath.Join(parent, "state ")
		siblingDir := filepath.Join(parent, "state")
		exactRoot := filepath.Join(exactDir, "mcp-oauth")
		siblingRoot := filepath.Join(siblingDir, "mcp-oauth")
		exactEndpoint := mcpCanonicalEndpoint(t, "https://exact-space.example.test/mcp")
		siblingEndpoint := mcpCanonicalEndpoint(t, "https://sibling.example.test/mcp")
		seedMCPTokenRecord(t, exactRoot, mcpTestTokenRecord(issuer, exactEndpoint))
		seedMCPTokenRecord(t, siblingRoot, mcpTestTokenRecord(issuer, siblingEndpoint))

		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{"logout", "--all", "--state-dir", exactDir}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("mcp logout --all error = %v (stderr=%s)", err, stderr.String())
		}
		exactStore, err := mcpauth.OpenStore(exactRoot)
		if err != nil {
			t.Fatalf("OpenStore(exact): %v", err)
		}
		if tokens, err := exactStore.ListTokens(exactEndpoint); err != nil || len(tokens) != 0 {
			t.Fatalf("exact-root tokens after logout = %+v, err = %v; want none", tokens, err)
		}
		siblingStore, err := mcpauth.OpenStore(siblingRoot)
		if err != nil {
			t.Fatalf("OpenStore(sibling): %v", err)
		}
		if tokens, err := siblingStore.ListTokens(siblingEndpoint); err != nil || len(tokens) != 1 {
			t.Fatalf("sibling-root tokens after logout = %+v, err = %v; want preserved", tokens, err)
		}
	})

	for _, tc := range []struct {
		name  string
		chdir bool
		args  []string
	}{
		{name: "without --state-dir uses default host root", args: []string{"logout", "--all"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.chdir {
				t.Chdir(t.TempDir())
			}
			stateHome := t.TempDir()
			t.Setenv("XDG_STATE_HOME", stateHome)
			t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", "")
			defaultRoot := filepath.Join(stateHome, "evener", "mcp-oauth")
			endpoint := mcpCanonicalEndpoint(t, "https://default.example.test/mcp")
			seedMCPTokenRecord(t, defaultRoot, mcpTestTokenRecord(issuer, endpoint))

			var stdout, stderr bytes.Buffer
			if err := runMCP(tc.args, strings.NewReader(""), &stdout, &stderr); err != nil {
				t.Fatalf("mcp logout --all error = %v (stderr=%s)", err, stderr.String())
			}
			if got := parseMCPFields(t, stdout.String())["deleted"]; got != "true" {
				t.Fatalf("logout stdout = %q, want deleted=true from the default root", stdout.String())
			}
			store, err := mcpauth.OpenStore(defaultRoot)
			if err != nil {
				t.Fatalf("OpenStore(default): %v", err)
			}
			if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 0 {
				t.Fatalf("default tokens after logout = %+v, err = %v; want none", tokens, err)
			}
		})
	}
}

func TestMCPLogoutNamedServerWithUnsetClientSecretVar(t *testing.T) {
	const missingSecretEnv = "EVENER_TEST_UNSET_MCP_CLIENT_SECRET"
	const unrelatedMissingEnv = "EVENER_TEST_UNSET_MCP_UNRELATED_URL"
	for _, name := range []string{missingSecretEnv, unrelatedMissingEnv} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("Unsetenv(%s): %v", name, err)
		}
	}

	endpointURL := "https://logout-missing-secret.example.test/mcp"
	endpoint := mcpCanonicalEndpoint(t, endpointURL)
	issuer := "https://issuer.example.test"
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"alpha": {
			"type": "http",
			"url":  endpointURL,
			"oauth": map[string]any{
				"clientId":     "config-client",
				"clientSecret": "${" + missingSecretEnv + "}",
			},
		},
		"unrelated": {
			"type": "http",
			"url":  "https://${" + unrelatedMissingEnv + "}.example.test/mcp",
		},
	})
	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenRecord(t, storeRoot, mcpTestTokenRecord(issuer, endpoint))

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
		"--mcp-config", configPath, "alpha",
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp logout error = %v (stderr=%s)", err, stderr.String())
	}
	if got := parseMCPFields(t, stdout.String())["deleted"]; got != "true" {
		t.Fatalf("logout stdout = %q, want deleted=true", stdout.String())
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 0 {
		t.Fatalf("tokens after logout = %+v, err = %v; want none", tokens, err)
	}
}

func TestMCPLogoutNamedServerWithUnsetSignInOAuthFieldVar(t *testing.T) {
	const missingEnv = "EVENER_TEST_UNSET_MCP_SIGN_IN_FIELD"
	t.Setenv(missingEnv, "")
	if err := os.Unsetenv(missingEnv); err != nil {
		t.Fatalf("Unsetenv(%s): %v", missingEnv, err)
	}

	endpointURL := "https://logout-signin-field.example.test/mcp"
	endpoint := mcpCanonicalEndpoint(t, endpointURL)
	issuer := "https://issuer.example.test"
	for _, tc := range []struct {
		name  string
		oauth map[string]any
	}{
		{
			name: "redirect uri",
			oauth: map[string]any{
				"clientId":     "config-client",
				"clientSecret": "config-secret",
				"redirectUri":  "${" + missingEnv + "}",
			},
		},
		{
			name: "scopes",
			oauth: map[string]any{
				"clientId": "config-client",
				"scopes":   []string{"${" + missingEnv + "}"},
			},
		},
		{
			name: "client metadata url",
			oauth: map[string]any{
				"clientMetadataUrl": "${" + missingEnv + "}",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configPath := filepath.Join(t.TempDir(), "mcp.json")
			writeMCPConfigFile(t, configPath, map[string]map[string]any{
				"alpha": {
					"type":  "http",
					"url":   endpointURL,
					"oauth": tc.oauth,
				},
			})
			stateDir := filepath.Join(t.TempDir(), "state")
			storeRoot := filepath.Join(stateDir, "mcp-oauth")
			seedMCPTokenChallengeClient(t, storeRoot, issuer, endpoint)

			var stdout, stderr bytes.Buffer
			if err := runMCP([]string{
				"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
				"--mcp-config", configPath, "alpha",
			}, strings.NewReader(""), &stdout, &stderr); err != nil {
				t.Fatalf("mcp logout error = %v (stderr=%s)", err, stderr.String())
			}
			if got := parseMCPFields(t, stdout.String())["deleted"]; got != "true" {
				t.Fatalf("logout stdout = %q, want deleted=true", stdout.String())
			}
			store, err := mcpauth.OpenStore(storeRoot)
			if err != nil {
				t.Fatalf("OpenStore: %v", err)
			}
			if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 0 {
				t.Fatalf("tokens after logout = %+v, err = %v; want none", tokens, err)
			}
			if _, found, err := store.LoadChallenge(endpoint); err != nil || found {
				t.Fatalf("challenge after logout found=%t, err=%v; want none", found, err)
			}
		})
	}
}

func TestMCPLogoutNamedServerWithUnsetEndpointVar(t *testing.T) {
	const missingEnv = "EVENER_TEST_UNSET_MCP_ENDPOINT_FIELD"
	t.Setenv(missingEnv, "")
	if err := os.Unsetenv(missingEnv); err != nil {
		t.Fatalf("Unsetenv(%s): %v", missingEnv, err)
	}

	endpoint := mcpCanonicalEndpoint(t, "https://logout-unresolved-endpoint.example.test/mcp")
	issuer := "https://issuer.example.test"
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"alpha": {
			"type": "http",
			"url":  "${" + missingEnv + "}",
		},
	})
	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenChallengeClient(t, storeRoot, issuer, endpoint)

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
		"--mcp-config", configPath, "alpha",
	}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatalf("logout with unresolved endpoint variable succeeded: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "deleted=true") {
		t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 1 {
		t.Fatalf("tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
	}
	if _, found, err := store.LoadChallenge(endpoint); err != nil || !found {
		t.Fatalf("challenge after failed logout found=%t, err=%v; want preserved", found, err)
	}
}

func TestMCPLogoutProjectServerShadowingGlobalWithUnsetEndpointVar(t *testing.T) {
	const missingEnv = "EVENER_TEST_UNSET_SHADOWED_PROJECT_ENDPOINT"
	t.Setenv(missingEnv, "")
	if err := os.Unsetenv(missingEnv); err != nil {
		t.Fatalf("Unsetenv(%s): %v", missingEnv, err)
	}
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")

	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	globalEndpointURL := "https://logout-shadowed-global.example.test/mcp"
	globalEndpoint := mcpCanonicalEndpoint(t, globalEndpointURL)
	globalPath := filepath.Join(configHome, "evener", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(globalPath), 0o755); err != nil {
		t.Fatalf("MkdirAll global config: %v", err)
	}
	writeMCPConfigFile(t, globalPath, map[string]map[string]any{
		"alpha": {
			"type": "http",
			"url":  globalEndpointURL,
			"oauth": map[string]any{
				"clientId":     "global-client",
				"clientSecret": "global-secret",
			},
		},
	})

	projectDir := t.TempDir()
	gittest.Run(t, projectDir, "init", "-q")
	if err := os.MkdirAll(filepath.Join(projectDir, ".evener"), 0o755); err != nil {
		t.Fatalf("MkdirAll project config dir: %v", err)
	}
	projectBody := []byte(`{"mcpServers":{"alpha":{"type":"http","url":"https://${` + missingEnv + `}.example.test/mcp"}}}`)
	if err := os.WriteFile(filepath.Join(projectDir, ".evener", "mcp.json"), projectBody, 0o600); err != nil {
		t.Fatalf("writing project mcp.json: %v", err)
	}
	approveProjectMCP(t, projectDir)

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", globalEndpoint)

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"logout", "--dir", projectDir, "--state-dir", stateDir, "alpha",
	}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatalf("logout accepted shadowing project server with unresolved endpoint: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "deleted=true") {
		t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if tokens, err := store.ListTokens(globalEndpoint); err != nil || len(tokens) != 1 {
		t.Fatalf("global tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
	}
	if _, found, err := store.LoadChallenge(globalEndpoint); err != nil || !found {
		t.Fatalf("global challenge after failed logout found=%t, err=%v; want preserved", found, err)
	}
}

func TestMCPLogoutProjectServerShadowingGlobalWithMalformedEndpointExpression(t *testing.T) {
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")

	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	globalEndpointURL := "https://logout-malformed-shadowed-global.example.test/mcp"
	globalEndpoint := mcpCanonicalEndpoint(t, globalEndpointURL)
	globalPath := filepath.Join(configHome, "evener", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(globalPath), 0o755); err != nil {
		t.Fatalf("MkdirAll global config: %v", err)
	}
	writeMCPConfigFile(t, globalPath, map[string]map[string]any{
		"alpha": {
			"type": "http",
			"url":  globalEndpointURL,
			"oauth": map[string]any{
				"clientId":     "global-client",
				"clientSecret": "global-secret",
			},
		},
	})

	projectDir := t.TempDir()
	gittest.Run(t, projectDir, "init", "-q")
	if err := os.MkdirAll(filepath.Join(projectDir, ".evener"), 0o755); err != nil {
		t.Fatalf("MkdirAll project config dir: %v", err)
	}
	projectBody := []byte(`{"mcpServers":{"alpha":{"type":"http","url":"https://${EVENER_TEST_MALFORMED_PROJECT_ENDPOINT.example.test/mcp"}}}`)
	if err := os.WriteFile(filepath.Join(projectDir, ".evener", "mcp.json"), projectBody, 0o600); err != nil {
		t.Fatalf("writing project mcp.json: %v", err)
	}
	approveProjectMCP(t, projectDir)

	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", globalEndpoint)

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"logout", "--dir", projectDir, "--state-dir", stateDir, "alpha",
	}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatalf("logout accepted shadowing project server with malformed endpoint expression: stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), "deleted=true") {
		t.Fatalf("failed logout printed deleted=true: %q", stdout.String())
	}
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if tokens, err := store.ListTokens(globalEndpoint); err != nil || len(tokens) != 1 {
		t.Fatalf("global tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
	}
	if _, found, err := store.LoadChallenge(globalEndpoint); err != nil || !found {
		t.Fatalf("global challenge after failed logout found=%t, err=%v; want preserved", found, err)
	}
}

func TestMCPLogoutExplicitConfigWithUnreadablePluginRegistry(t *testing.T) {
	endpointURL := "https://logout-broken-registry.example.test/mcp"
	endpoint := mcpCanonicalEndpoint(t, endpointURL)
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"alpha": {"type": "http", "url": endpointURL},
	})
	pluginRoot := filepath.Join(t.TempDir(), "plugins")
	if err := os.MkdirAll(pluginRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll plugin root: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginRoot, "installed_plugins.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("writing broken plugin registry: %v", err)
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", endpoint)

	t.Run("resolves explicit config", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
			"--plugin-root", pluginRoot, "--mcp-config", configPath, "alpha",
		}, strings.NewReader(""), &stdout, &stderr); err != nil {
			t.Fatalf("mcp logout error = %v (stderr=%s)", err, stderr.String())
		}
		if got := parseMCPFields(t, stdout.String())["deleted"]; got != "true" {
			t.Fatalf("logout stdout = %q, want deleted=true", stdout.String())
		}
	})

	t.Run("required selection fails", func(t *testing.T) {
		seedMCPTokenChallengeClient(t, storeRoot, "https://issuer.example.test", endpoint)
		var stdout, stderr bytes.Buffer
		if err := runMCP([]string{
			"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
			"--plugin-root", pluginRoot, "--mcp-config", configPath,
			"--enabled-plugins=missing", "alpha",
		}, strings.NewReader(""), &stdout, &stderr); err == nil {
			t.Fatalf("logout accepted required selection with unreadable registry: stdout=%q", stdout.String())
		}
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 1 {
			t.Fatalf("tokens after failed logout = %+v, err = %v; want preserved", tokens, err)
		}
	})
}

func runMCPLogoutCase(t *testing.T, c mcpLogoutCase) {
	t.Helper()
	result := invokeMCPLogout(t, c.args...)
	if c.wantErr {
		if result.err == nil {
			t.Fatalf("logout succeeded, want an error: stdout=%q stderr=%q", result.stdout, result.stderr)
		}
	} else if result.err != nil {
		t.Fatalf("mcp logout error = %v (stderr=%s)", result.err, result.stderr)
	}
	if c.checkOutput {
		if c.wantDeleted {
			if got := parseMCPFields(t, result.stdout)["deleted"]; got != "true" {
				t.Fatalf("logout stdout = %q, want deleted=true", result.stdout)
			}
		} else if strings.Contains(result.stdout, "deleted=true") {
			t.Fatalf("failed logout printed deleted=true: %q", result.stdout)
		}
	}
	if c.verify != nil {
		c.verify(t, result)
	}
	if c.checkTokens || c.checkChallenge {
		store, err := mcpauth.OpenStore(c.storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		if c.checkTokens {
			if tokens, err := store.ListTokens(c.endpoint); err != nil || len(tokens) != c.wantTokens {
				t.Fatalf("tokens after logout = %+v, err = %v; want %d", tokens, err, c.wantTokens)
			}
		}
		if c.checkChallenge {
			if _, found, err := store.LoadChallenge(c.endpoint); err != nil || found != c.wantChallenge {
				t.Fatalf("challenge after logout found=%t, err=%v; want %t", found, err, c.wantChallenge)
			}
		}
	}
}

func mcpLogoutUnsetSignInFieldCase(t *testing.T, oauth map[string]any) mcpLogoutCase {
	t.Helper()
	const endpointURL = "https://logout-signin-field.example.test/mcp"
	endpoint := mcpCanonicalEndpoint(t, endpointURL)
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"alpha": {
			"type":  "http",
			"url":   endpointURL,
			"oauth": oauth,
		},
	})
	stateDir, storeRoot := newMCPLogoutStore(t, "https://issuer.example.test", endpoint)
	return mcpLogoutCase{
		args:           []string{"--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath, "alpha"},
		storeRoot:      storeRoot,
		endpoint:       endpoint,
		checkOutput:    true,
		wantDeleted:    true,
		checkTokens:    true,
		wantTokens:     0,
		checkChallenge: true,
		wantChallenge:  false,
	}
}

func mcpLogoutShadowedProjectCase(t *testing.T, globalEndpointURL string, projectBody []byte) mcpLogoutCase {
	t.Helper()
	t.Setenv("EVENER_NO_USER_SKILLS", "")
	t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", "")
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	globalEndpoint := mcpCanonicalEndpoint(t, globalEndpointURL)
	writeMCPConfigFile(t, filepath.Join(configHome, "evener", "mcp.json"), map[string]map[string]any{
		"alpha": {
			"type": "http",
			"url":  globalEndpointURL,
			"oauth": map[string]any{
				"clientId":     "global-client",
				"clientSecret": "global-secret",
			},
		},
	})
	projectDir := newMCPGitProject(t)
	writeMCPProjectConfigRaw(t, projectDir, projectBody)
	approveProjectMCP(t, projectDir)
	stateDir, storeRoot := newMCPLogoutStore(t, "https://issuer.example.test", globalEndpoint)
	return mcpLogoutCase{
		args:           []string{"--dir", projectDir, "--state-dir", stateDir, "alpha"},
		storeRoot:      storeRoot,
		endpoint:       globalEndpoint,
		wantErr:        true,
		checkOutput:    true,
		checkTokens:    true,
		wantTokens:     1,
		checkChallenge: true,
		wantChallenge:  true,
	}
}

func mcpLogoutBrokenRegistryCase(t *testing.T, extraArgs ...string) mcpLogoutCase {
	t.Helper()
	const endpointURL = "https://logout-broken-registry.example.test/mcp"
	endpoint := mcpCanonicalEndpoint(t, endpointURL)
	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"alpha": {"type": "http", "url": endpointURL},
	})
	pluginRoot := filepath.Join(t.TempDir(), "plugins")
	if err := os.MkdirAll(pluginRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll plugin root: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginRoot, "installed_plugins.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("writing broken plugin registry: %v", err)
	}
	stateDir, storeRoot := newMCPLogoutStore(t, "https://issuer.example.test", endpoint)
	args := []string{"--dir", t.TempDir(), "--state-dir", stateDir, "--plugin-root", pluginRoot, "--mcp-config", configPath}
	args = append(args, extraArgs...)
	args = append(args, "alpha")
	return mcpLogoutCase{
		args:      args,
		storeRoot: storeRoot,
		endpoint:  endpoint,
	}
}

// TestMCPLogoutNamedServerResolutionCases covers named logout when OAuth
// fields, endpoints, config layers or plugin selections cannot be resolved.
// Each row builds its own config files and seeded credentials, runs one
// logout, and checks the outcome and stored credentials its case asserts.
func TestMCPLogoutNamedServerResolutionCases(t *testing.T) {
	// Not parallel: rows mutate process-wide environment state with t.Setenv.
	const (
		issuer             = "https://issuer.example.test"
		missingSignInEnv   = "EVENER_TEST_UNSET_MCP_SIGN_IN_FIELD"
		missingEndpointEnv = "EVENER_TEST_UNSET_MCP_ENDPOINT_FIELD"
	)
	for _, tc := range []mcpLogoutTargetCase{
		{
			name: "unset client secret variable does not block logout",
			run: func(t *testing.T) mcpLogoutCase {
				const (
					missingSecretEnv    = "EVENER_TEST_UNSET_MCP_CLIENT_SECRET"
					unrelatedMissingEnv = "EVENER_TEST_UNSET_MCP_UNRELATED_URL"
				)
				unsetMCPTestEnv(t, missingSecretEnv)
				unsetMCPTestEnv(t, unrelatedMissingEnv)
				const endpointURL = "https://logout-missing-secret.example.test/mcp"
				endpoint := mcpCanonicalEndpoint(t, endpointURL)
				configPath := filepath.Join(t.TempDir(), "mcp.json")
				writeMCPConfigFile(t, configPath, map[string]map[string]any{
					"alpha": {
						"type": "http",
						"url":  endpointURL,
						"oauth": map[string]any{
							"clientId":     "config-client",
							"clientSecret": "${" + missingSecretEnv + "}",
						},
					},
					"unrelated": {
						"type": "http",
						"url":  "https://${" + unrelatedMissingEnv + "}.example.test/mcp",
					},
				})
				stateDir := filepath.Join(t.TempDir(), "state")
				storeRoot := filepath.Join(stateDir, "mcp-oauth")
				seedMCPTokenRecord(t, storeRoot, mcpTestTokenRecord(issuer, endpoint))
				return mcpLogoutCase{
					args:        []string{"--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath, "alpha"},
					storeRoot:   storeRoot,
					endpoint:    endpoint,
					checkOutput: true,
					wantDeleted: true,
					checkTokens: true,
					wantTokens:  0,
				}
			},
		},
		{
			name: "unset redirect URI variable is ignored during logout",
			run: func(t *testing.T) mcpLogoutCase {
				unsetMCPTestEnv(t, missingSignInEnv)
				return mcpLogoutUnsetSignInFieldCase(t, map[string]any{
					"clientId":     "config-client",
					"clientSecret": "config-secret",
					"redirectUri":  "${" + missingSignInEnv + "}",
				})
			},
		},
		{
			name: "unset scopes variable is ignored during logout",
			run: func(t *testing.T) mcpLogoutCase {
				unsetMCPTestEnv(t, missingSignInEnv)
				return mcpLogoutUnsetSignInFieldCase(t, map[string]any{
					"clientId": "config-client",
					"scopes":   []string{"${" + missingSignInEnv + "}"},
				})
			},
		},
		{
			name: "unset client metadata URL variable is ignored during logout",
			run: func(t *testing.T) mcpLogoutCase {
				unsetMCPTestEnv(t, missingSignInEnv)
				return mcpLogoutUnsetSignInFieldCase(t, map[string]any{
					"clientMetadataUrl": "${" + missingSignInEnv + "}",
				})
			},
		},
		{
			name: "unset explicit endpoint variable refuses logout",
			run: func(t *testing.T) mcpLogoutCase {
				unsetMCPTestEnv(t, missingEndpointEnv)
				endpoint := mcpCanonicalEndpoint(t, "https://logout-unresolved-endpoint.example.test/mcp")
				configPath := filepath.Join(t.TempDir(), "mcp.json")
				writeMCPConfigFile(t, configPath, map[string]map[string]any{
					"alpha": {
						"type": "http",
						"url":  "${" + missingEndpointEnv + "}",
					},
				})
				stateDir, storeRoot := newMCPLogoutStore(t, issuer, endpoint)
				return mcpLogoutCase{
					args:           []string{"--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath, "alpha"},
					storeRoot:      storeRoot,
					endpoint:       endpoint,
					wantErr:        true,
					checkOutput:    true,
					checkTokens:    true,
					wantTokens:     1,
					checkChallenge: true,
					wantChallenge:  true,
				}
			},
		},
		{
			name: "unset project endpoint variable shadows global server and refuses logout",
			run: func(t *testing.T) mcpLogoutCase {
				const missingEnv = "EVENER_TEST_UNSET_SHADOWED_PROJECT_ENDPOINT"
				unsetMCPTestEnv(t, missingEnv)
				projectBody := []byte(`{"mcpServers":{"alpha":{"type":"http","url":"https://${` + missingEnv + `}.example.test/mcp"}}}`)
				return mcpLogoutShadowedProjectCase(t, "https://logout-shadowed-global.example.test/mcp", projectBody)
			},
		},
		{
			name: "malformed project endpoint expression shadows global server and refuses logout",
			run: func(t *testing.T) mcpLogoutCase {
				projectBody := []byte(`{"mcpServers":{"alpha":{"type":"http","url":"https://${EVENER_TEST_MALFORMED_PROJECT_ENDPOINT.example.test/mcp"}}}`)
				return mcpLogoutShadowedProjectCase(t, "https://logout-malformed-shadowed-global.example.test/mcp", projectBody)
			},
		},
		{
			name: "unreadable plugin registry allows explicit config logout",
			run: func(t *testing.T) mcpLogoutCase {
				c := mcpLogoutBrokenRegistryCase(t)
				c.checkOutput = true
				c.wantDeleted = true
				return c
			},
		},
		{
			name: "required plugin selection with unreadable registry refuses logout",
			run: func(t *testing.T) mcpLogoutCase {
				c := mcpLogoutBrokenRegistryCase(t, "--enabled-plugins=missing")
				c.wantErr = true
				c.checkTokens = true
				c.wantTokens = 1
				return c
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runMCPLogoutCase(t, tc.run(t))
		})
	}
}

// TestMCPLogoutStateRootResolutionCases covers store root selection during
// bulk logout: explicit --state-dir, hub-carried root and default host root.
func TestMCPLogoutStateRootResolutionCases(t *testing.T) {
	// Not parallel: rows mutate process-wide environment state with t.Setenv.
	const issuer = "https://issuer.example.test"
	for _, tc := range []mcpLogoutTargetCase{
		{
			name: "explicit --state-dir overrides hub-carried root",
			run: func(t *testing.T) mcpLogoutCase {
				envRoot := filepath.Join(t.TempDir(), "hub-carried")
				t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", envRoot)
				t.Setenv("EVENER_HUB_SPAWNED", "1")
				envEndpoint := mcpCanonicalEndpoint(t, "https://env.example.test/mcp")
				seedMCPTokenChallengeClient(t, envRoot, issuer, envEndpoint)

				overrideDir := filepath.Join(t.TempDir(), "override-state")
				overrideRoot := filepath.Join(overrideDir, "mcp-oauth")
				overrideEndpoint := mcpCanonicalEndpoint(t, "https://override.example.test/mcp")
				seedMCPTokenChallengeClient(t, overrideRoot, issuer, overrideEndpoint)

				return mcpLogoutCase{
					args:           []string{"--all", "--state-dir", overrideDir},
					storeRoot:      overrideRoot,
					endpoint:       overrideEndpoint,
					checkOutput:    true,
					wantDeleted:    true,
					checkTokens:    true,
					wantTokens:     0,
					checkChallenge: true,
					wantChallenge:  false,
					verify: func(t *testing.T, result mcpLogoutResult) {
						overrideStore, err := mcpauth.OpenStore(overrideRoot)
						if err != nil {
							t.Fatalf("OpenStore(override): %v", err)
						}
						if _, found, err := overrideStore.LoadManualClient(issuer, overrideEndpoint, mcpauth.DefaultRedirectURI); err != nil || found {
							t.Fatalf("override client after logout: found=%v err=%v; want absent", found, err)
						}
						envStore, err := mcpauth.OpenStore(envRoot)
						if err != nil {
							t.Fatalf("OpenStore(env): %v", err)
						}
						if tokens, err := envStore.ListTokens(envEndpoint); err != nil || len(tokens) != 1 {
							t.Fatalf("hub-carried tokens after override logout = %+v, err = %v; want preserved", tokens, err)
						}
						if _, found, err := envStore.LoadChallenge(envEndpoint); err != nil || !found {
							t.Fatalf("hub-carried challenge after override logout found=%t, err=%v; want preserved", found, err)
						}
						if client, found, err := envStore.LoadManualClient(issuer, envEndpoint, mcpauth.DefaultRedirectURI); err != nil || !found || client.ClientID != "manual-client" {
							t.Fatalf("hub-carried client after override logout = (%+v, found=%v, err=%v); want preserved", client, found, err)
						}
					},
				}
			},
		},
		{
			name: "without --state-dir uses hub-carried root",
			run: func(t *testing.T) mcpLogoutCase {
				stateHome := t.TempDir()
				t.Setenv("XDG_STATE_HOME", stateHome)
				envRoot := filepath.Join(t.TempDir(), "hub-carried")
				t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", envRoot)
				envEndpoint := mcpCanonicalEndpoint(t, "https://carried.example.test/mcp")
				seedMCPTokenRecord(t, envRoot, mcpTestTokenRecord(issuer, envEndpoint))
				defaultRoot := filepath.Join(stateHome, "evener", "mcp-oauth")
				defaultEndpoint := mcpCanonicalEndpoint(t, "https://default.example.test/mcp")
				seedMCPTokenRecord(t, defaultRoot, mcpTestTokenRecord(issuer, defaultEndpoint))
				return mcpLogoutCase{
					args:        []string{"--all"},
					storeRoot:   envRoot,
					endpoint:    envEndpoint,
					checkOutput: true,
					wantDeleted: true,
					checkTokens: true,
					wantTokens:  0,
					verify: func(t *testing.T, result mcpLogoutResult) {
						defaultStore, err := mcpauth.OpenStore(defaultRoot)
						if err != nil {
							t.Fatalf("OpenStore(default): %v", err)
						}
						if tokens, err := defaultStore.ListTokens(defaultEndpoint); err != nil || len(tokens) != 1 {
							t.Fatalf("default-root tokens after carried logout = %+v, err = %v; want preserved", tokens, err)
						}
					},
				}
			},
		},
		{
			name: "explicit --state-dir preserves trailing space",
			run: func(t *testing.T) mcpLogoutCase {
				t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", "")
				parent := t.TempDir()
				exactDir := filepath.Join(parent, "state ")
				siblingDir := filepath.Join(parent, "state")
				exactRoot := filepath.Join(exactDir, "mcp-oauth")
				siblingRoot := filepath.Join(siblingDir, "mcp-oauth")
				exactEndpoint := mcpCanonicalEndpoint(t, "https://exact-space.example.test/mcp")
				siblingEndpoint := mcpCanonicalEndpoint(t, "https://sibling.example.test/mcp")
				seedMCPTokenRecord(t, exactRoot, mcpTestTokenRecord(issuer, exactEndpoint))
				seedMCPTokenRecord(t, siblingRoot, mcpTestTokenRecord(issuer, siblingEndpoint))
				return mcpLogoutCase{
					args:        []string{"--all", "--state-dir", exactDir},
					storeRoot:   exactRoot,
					endpoint:    exactEndpoint,
					checkTokens: true,
					wantTokens:  0,
					verify: func(t *testing.T, result mcpLogoutResult) {
						siblingStore, err := mcpauth.OpenStore(siblingRoot)
						if err != nil {
							t.Fatalf("OpenStore(sibling): %v", err)
						}
						if tokens, err := siblingStore.ListTokens(siblingEndpoint); err != nil || len(tokens) != 1 {
							t.Fatalf("sibling-root tokens after logout = %+v, err = %v; want preserved", tokens, err)
						}
					},
				}
			},
		},
		{
			name: "without --state-dir uses default host root",
			run: func(t *testing.T) mcpLogoutCase {
				stateHome := t.TempDir()
				t.Setenv("XDG_STATE_HOME", stateHome)
				t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", "")
				defaultRoot := filepath.Join(stateHome, "evener", "mcp-oauth")
				endpoint := mcpCanonicalEndpoint(t, "https://default.example.test/mcp")
				seedMCPTokenRecord(t, defaultRoot, mcpTestTokenRecord(issuer, endpoint))
				return mcpLogoutCase{
					args:        []string{"--all"},
					storeRoot:   defaultRoot,
					endpoint:    endpoint,
					checkOutput: true,
					wantDeleted: true,
					checkTokens: true,
					wantTokens:  0,
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runMCPLogoutCase(t, tc.run(t))
		})
	}
}

func TestMCPLogoutNamedServerWithStaticAuthorizationHeader(t *testing.T) {
	// Not parallel: injects the test TLS CA into http.DefaultTransport.
	oauth := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, prmScopes: []string{"read"}})
	trustMCPTestServers(t, oauth)
	endpoint := mcpCanonicalEndpoint(t, oauth.Endpoint)
	issuer := "https://issuer.example.test"

	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"alpha": {
			"type":    "http",
			"url":     oauth.Endpoint,
			"headers": map[string]string{"Authorization": "Bearer static-header-secret"},
		},
	})
	stateDir := filepath.Join(t.TempDir(), "state")
	storeRoot := filepath.Join(stateDir, "mcp-oauth")
	record := mcpTestTokenRecord(issuer, endpoint)
	record.AccessToken = "stored-access-secret"
	record.RefreshToken = "stored-refresh-secret"
	record.RevocationEndpoint = oauth.URL + "/revoke"
	record.RevocationAuthMethod = "none"
	seedMCPTokenRecord(t, storeRoot, record)

	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if err := store.SaveChallenge(mcpauth.ChallengeRecord{
		Version:           1,
		Endpoint:          endpoint,
		ConfigFingerprint: mcpauth.EndpointFingerprint(endpoint, &mcpauth.Config{}),
		ObservedAt:        time.Now(),
		Scopes:            []string{"read"},
	}); err != nil {
		t.Fatalf("SaveChallenge: %v", err)
	}

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"logout", "--dir", t.TempDir(), "--state-dir", stateDir,
		"--mcp-config", configPath, "alpha",
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp logout error = %v (stderr=%s)", err, stderr.String())
	}
	if got := parseMCPFields(t, stdout.String())["deleted"]; got != "true" {
		t.Fatalf("logout stdout = %q, want deleted=true", stdout.String())
	}
	if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 0 {
		t.Fatalf("tokens after logout = %+v, err = %v; want none", tokens, err)
	}
	if _, found, err := store.LoadChallenge(endpoint); err != nil || found {
		t.Fatalf("challenge after logout found=%t, err=%v; want none", found, err)
	}
	revocations := oauth.RequestsFor("/revoke")
	if len(revocations) != 1 {
		t.Fatalf("revocation requests = %+v, want one POST to /revoke", revocations)
	}
	if got := revocations[0].Form.Get("token"); got != "stored-refresh-secret" {
		t.Fatalf("revocation token = %q, want stored refresh token", got)
	}
}

func makeReadOnlyStoreStateDir(t *testing.T) string {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes into a mode-0500 parent directory")
	}
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatalf("Chmod read-only parent: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	stateDir := filepath.Join(parent, "state")
	if err := os.MkdirAll(filepath.Join(stateDir, "mcp-oauth"), 0o700); err == nil {
		t.Skip("host permits creating the store under a mode-0500 parent")
	}
	return stateDir
}

func TestMCPStatusSkipsStoreForNonOAuthServers(t *testing.T) {
	// Not parallel: injects TLS CA into http.DefaultTransport.
	static := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, prmScopes: []string{"read"}})
	static.acceptToken("static-header-secret")
	trustMCPTestServers(t, static)
	stateDir := makeReadOnlyStoreStateDir(t)

	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"static": {
			"type":    "http",
			"url":     static.Endpoint,
			"headers": map[string]string{"Authorization": "Bearer static-header-secret"},
		},
		"stdio": {"type": "stdio", "command": "/bin/sh"},
	})

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	for _, name := range []string{"static", "stdio"} {
		if rows[name]["status"] != "available" || rows[name]["oauth"] != "none" {
			t.Fatalf("%s row = %v, want status=available oauth=none\nstdout=%s", name, rows[name], stdout.String())
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir, "mcp-oauth")); !os.IsNotExist(err) {
		t.Fatalf("status created credential store %q: err=%v", filepath.Join(stateDir, "mcp-oauth"), err)
	}
}

func TestMCPStatusReportsStoreFailureForOAuthRowsInMixedConfig(t *testing.T) {
	// Not parallel: injects TLS CA into http.DefaultTransport.
	static := startMCPOAuthTestServer(t, mcpOAuthTestOptions{requireAuth: true, prmScopes: []string{"read"}})
	static.acceptToken("static-header-secret")
	trustMCPTestServers(t, static)
	stateDir := makeReadOnlyStoreStateDir(t)
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	oauthURL := closed.URL + "/mcp"
	closed.Close()

	configPath := filepath.Join(t.TempDir(), "mcp.json")
	writeMCPConfigFile(t, configPath, map[string]map[string]any{
		"static": {
			"type":    "http",
			"url":     static.Endpoint,
			"headers": map[string]string{"Authorization": "Bearer static-header-secret"},
		},
		"oauth": {"type": "http", "url": oauthURL},
	})

	var stdout, stderr bytes.Buffer
	if err := runMCP([]string{
		"status", "--dir", t.TempDir(), "--state-dir", stateDir, "--mcp-config", configPath,
	}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("mcp status error = %v (stderr=%s)", err, stderr.String())
	}
	rows, _ := parseMCPStatusOutput(t, stdout.String())
	if rows["static"]["status"] != "available" || rows["static"]["oauth"] != "none" {
		t.Fatalf("static row = %v, want status=available oauth=none\nstdout=%s", rows["static"], stdout.String())
	}
	if rows["oauth"]["transport"] != "http" || rows["oauth"]["oauth"] != "error" || rows["oauth"]["error"] != "status_unreadable" {
		t.Fatalf("oauth row = %v, want transport=http oauth=error error=status_unreadable\nstdout=%s", rows["oauth"], stdout.String())
	}
	if !strings.Contains(stderr.String(), "warning=oauth:") {
		t.Fatalf("stderr = %q, want a warning reporting the oauth store failure", stderr.String())
	}
}

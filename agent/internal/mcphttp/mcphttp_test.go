package mcphttp_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/internal/mcphttp"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
)

// recordingRoundTripper records the request it was handed so a test can assert
// on injected headers without a real network round trip.
type recordingRoundTripper struct {
	got *http.Request
}

func TestBuildServerTransport_DiscoveryUsesBaseClientStaticHeaders(t *testing.T) {
	t.Parallel()
	const (
		accessToken = "discovery-base-access"
		tenant      = "tenant-a"
	)
	var srv *httptest.Server
	var prmMu sync.Mutex
	var prmHeaders []http.Header
	srv = newMCPHTTPTLSTestServer(t, "http", func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case "/prm":
				prmMu.Lock()
				prmHeaders = append(prmHeaders, request.Header.Clone())
				prmMu.Unlock()
				writeTestJSON(t, w, map[string]any{
					"resource":              srv.URL,
					"authorization_servers": []string{srv.URL},
					"scopes_supported":      []string{"files:read"},
				})
			case "/.well-known/oauth-authorization-server":
				writeTestJSON(t, w, map[string]any{
					"issuer":                           srv.URL,
					"authorization_endpoint":           srv.URL + "/authorize",
					"token_endpoint":                   srv.URL + "/token",
					"registration_endpoint":            srv.URL + "/register",
					"code_challenge_methods_supported": []string{"S256"},
				})
			default:
				if request.Header.Get("Authorization") != "Bearer "+accessToken {
					w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer resource_metadata=%q, scope=%q", srv.URL+"/prm", "files:read"))
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, request)
			}
		})
	})
	endpoint, err := mcpauth.CanonicalEndpoint(srv.URL)
	if err != nil {
		t.Fatalf("CanonicalEndpoint: %v", err)
	}
	store, err := mcpauth.OpenStore(filepath.Join(t.TempDir(), "mcp-oauth"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	authHTTP := newMCPHTTPTLSClient(t, srv)
	authCounter := &countingRoundTripper{base: authHTTP.Transport}
	authHTTP.Transport = authCounter
	auth := mcpauth.NewAuthenticator(store, authHTTP)
	saveMCPHTTPToken(t, store, srv.URL, endpoint, accessToken)

	cfg := mcpconfig.ServerConfig{
		Name:    "discovery-headers",
		Type:    "http",
		URL:     srv.URL,
		Headers: map[string]string{"X-Tenant": tenant},
		OAuth:   &mcpauth.Config{ClientID: "mcphttp-test-client"},
	}
	transport, err := mcphttp.BuildServerTransport(cfg, mcphttp.TransportOptions{
		BaseClient: newMCPHTTPTLSClient(t, srv),
		Auth:       auth,
	})
	if err != nil {
		t.Fatalf("BuildServerTransport: %v", err)
	}
	connectMCPHTTPSession(t, transport)

	prmMu.Lock()
	headers := append([]http.Header(nil), prmHeaders...)
	prmMu.Unlock()
	if len(headers) == 0 {
		t.Fatal("discovery never requested protected resource metadata")
	}
	for _, header := range headers {
		if got := header.Get("X-Tenant"); got != tenant {
			t.Fatalf("discovery X-Tenant = %q, want caller base's static header %q", got, tenant)
		}
	}
	if got := authCounter.requests(); got != 0 {
		t.Fatalf("discovery used authenticator HTTPClient %d times, want caller base client", got)
	}
}

func (r *recordingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	r.got = req
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: http.Header{}}, nil
}

// ClientWithHeaders(nil, ...) must return a usable client whose transport
// injects the configured headers into requests to the configured server.
func TestClientWithHeaders_NilBase_InjectsHeaders(t *testing.T) {
	var gotAuth, gotCustom string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCustom = r.Header.Get("X-Custom")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := mcphttp.ClientWithHeaders(nil, srv.URL, map[string]string{
		"Authorization": "Bearer tok",
		"X-Custom":      "val",
	})
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()

	if gotAuth != "Bearer tok" {
		t.Errorf("Authorization header = %q, want injected value", gotAuth)
	}
	if gotCustom != "val" {
		t.Errorf("X-Custom header = %q, want injected value", gotCustom)
	}
}

// A non-nil base must be copied, not mutated: its own transport is wrapped and
// its other fields survive onto the returned client.
func TestClientWithHeaders_BaseCopiedNotMutated(t *testing.T) {
	rec := &recordingRoundTripper{}
	base := &http.Client{
		Transport: rec,
	}
	baseTransport := base.Transport

	client := mcphttp.ClientWithHeaders(base, "https://example.invalid/", map[string]string{"X-Injected": "yes"})
	if client == base {
		t.Fatal("ClientWithHeaders returned the base client, want a copy")
	}
	if base.Transport != baseTransport {
		t.Fatal("ClientWithHeaders mutated the base client's transport")
	}
	if client.Transport == baseTransport {
		t.Fatal("returned client still carries the base transport, want it wrapped")
	}

	req, err := http.NewRequest(http.MethodGet, "https://example.invalid/", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if _, err := client.Transport.RoundTrip(req); err != nil {
		t.Fatalf("round trip: %v", err)
	}
	if rec.got == nil || rec.got.Header.Get("X-Injected") != "yes" {
		t.Errorf("base transport request = %#v, want injected X-Injected header", rec.got)
	}
	if got := req.Header.Get("X-Injected"); got != "" {
		t.Errorf("original request was mutated: X-Injected = %q", got)
	}
}

// RoundTrip must not mutate the caller-owned request; the base transport must
// receive a distinct clone carrying the injected headers.
func TestHeaderRoundTripper_DoesNotMutateRequest(t *testing.T) {
	rec := &recordingRoundTripper{}
	rt := &mcphttp.HeaderRoundTripper{Base: rec, Origin: "https://example.invalid:443", Headers: map[string]string{"X-Injected": "yes"}}

	req, err := http.NewRequest(http.MethodGet, "https://example.invalid/", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatalf("round trip: %v", err)
	}

	if got := req.Header.Get("X-Injected"); got != "" {
		t.Errorf("original request header = %q, want empty (request must not be mutated)", got)
	}
	if rec.got == nil {
		t.Fatal("base transport received no request")
	}
	if rec.got == req {
		t.Error("base transport received the original request, want a clone")
	}
	if got := rec.got.Header.Get("X-Injected"); got != "yes" {
		t.Errorf("base transport request header = %q, want %q", got, "yes")
	}
}

// closeTrackingRoundTripper records whether CloseIdleConnections reached it.
type closeTrackingRoundTripper struct {
	recordingRoundTripper
	closed bool
}

func (c *closeTrackingRoundTripper) CloseIdleConnections() { c.closed = true }

// CloseIdleConnections on the returned client must reach a wrapped transport
// that supports it, and must be a harmless no-op when it does not.
func TestClientWithHeaders_ForwardsCloseIdleConnections(t *testing.T) {
	rec := &closeTrackingRoundTripper{}
	client := mcphttp.ClientWithHeaders(&http.Client{Transport: rec}, "https://mcp.example/mcp", map[string]string{"X": "y"})
	client.CloseIdleConnections()
	if !rec.closed {
		t.Error("CloseIdleConnections did not reach the wrapped transport")
	}

	plain := mcphttp.ClientWithHeaders(&http.Client{Transport: &recordingRoundTripper{}}, "https://mcp.example/mcp", map[string]string{"X": "y"})
	plain.CloseIdleConnections() // must not panic when the base lacks the method
}

// ClientWithHeaders must scope injection to the configured endpoint's
// normalized origin. Otherwise a cross-origin redirect, which http.Client sends
// without sensitive headers, would have its credentials re-added by the
// transport and leaked to the redirect target.
func TestClientWithHeaders_OriginScopedInjection(t *testing.T) {
	client := mcphttp.ClientWithHeaders(nil, "https://mcp.example/mcp", map[string]string{"Authorization": "Bearer secret"})
	rt, ok := client.Transport.(*mcphttp.HeaderRoundTripper)
	if !ok {
		t.Fatalf("transport = %T, want *mcphttp.HeaderRoundTripper", client.Transport)
	}
	if rt.Origin != "https://mcp.example:443" {
		t.Fatalf("scoped origin = %q, want %q", rt.Origin, "https://mcp.example:443")
	}

	rec := &recordingRoundTripper{}
	rt.Base = rec

	same, err := http.NewRequest(http.MethodGet, "https://mcp.example/mcp", nil)
	if err != nil {
		t.Fatalf("new same-host request: %v", err)
	}
	if _, err := rt.RoundTrip(same); err != nil {
		t.Fatalf("same-host round trip: %v", err)
	}
	if got := rec.got.Header.Get("Authorization"); got != "Bearer secret" {
		t.Errorf("same-host Authorization = %q, want injected value", got)
	}

	rec.got = nil
	other, err := http.NewRequest(http.MethodGet, "https://evil.example/mcp", nil)
	if err != nil {
		t.Fatalf("new cross-host request: %v", err)
	}
	if _, err := rt.RoundTrip(other); err != nil {
		t.Fatalf("cross-host round trip: %v", err)
	}
	if got := rec.got.Header.Get("Authorization"); got != "" {
		t.Errorf("cross-host Authorization = %q, want none (must not leak credentials)", got)
	}

	// Same host, different letter case: DNS hostnames are case-insensitive, so
	// the configured headers must still be injected.
	rec.got = nil
	mixedCase, err := http.NewRequest(http.MethodGet, "https://MCP.Example/mcp", nil)
	if err != nil {
		t.Fatalf("new mixed-case request: %v", err)
	}
	if _, err := rt.RoundTrip(mixedCase); err != nil {
		t.Fatalf("mixed-case round trip: %v", err)
	}
	if got := rec.got.Header.Get("Authorization"); got != "Bearer secret" {
		t.Errorf("mixed-case same-host Authorization = %q, want injected value", got)
	}
}

// End-to-end: a redirect to the same host on a different port is a different
// origin, so the transport must not inject Authorization there. The clone in
// RoundTrip is what makes this hold end-to-end: http.Client copies headers from
// the original (un-injected) request on a same-host redirect, and the transport
// declines to re-add them for the foreign origin.
func TestClientWithHeaders_SameHostDifferentPortRedirectDropsHeaders(t *testing.T) {
	var destAuth string
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		destAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer dest.Close()

	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL+"/next", http.StatusFound)
	}))
	defer src.Close()

	client := mcphttp.ClientWithHeaders(nil, src.URL, map[string]string{"Authorization": "Bearer secret"})
	resp, err := client.Get(src.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()

	if destAuth != "" {
		t.Errorf("same-host different-port redirect received Authorization = %q, want none", destAuth)
	}
}

// End-to-end: a redirect within the same origin keeps the configured headers,
// so scoping does not drop credentials on ordinary in-origin path redirects.
func TestClientWithHeaders_SameOriginRedirectKeepsHeaders(t *testing.T) {
	var finalAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		finalAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := mcphttp.ClientWithHeaders(nil, srv.URL, map[string]string{"Authorization": "Bearer secret"})
	resp, err := client.Get(srv.URL + "/redirect")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()

	if finalAuth != "Bearer secret" {
		t.Errorf("same-origin redirect Authorization = %q, want injected value", finalAuth)
	}
}

// IPv6 origins must be normalized with net.JoinHostPort so a bare host and a
// bracketed host:port cannot collide. A distinct IPv6 origin must not receive
// the configured credentials.
func TestClientWithHeaders_IPv6OriginsDistinct(t *testing.T) {
	client := mcphttp.ClientWithHeaders(nil, "https://[::1]/mcp", map[string]string{"Authorization": "Bearer secret"})
	rt, ok := client.Transport.(*mcphttp.HeaderRoundTripper)
	if !ok {
		t.Fatalf("transport = %T, want *mcphttp.HeaderRoundTripper", client.Transport)
	}
	if rt.Origin != "https://[::1]:443" {
		t.Fatalf("IPv6 origin = %q, want %q", rt.Origin, "https://[::1]:443")
	}

	rec := &recordingRoundTripper{}
	rt.Base = rec

	same, err := http.NewRequest(http.MethodGet, "https://[::1]:443/mcp", nil)
	if err != nil {
		t.Fatalf("new same-origin request: %v", err)
	}
	if _, err := rt.RoundTrip(same); err != nil {
		t.Fatalf("same-origin round trip: %v", err)
	}
	if got := rec.got.Header.Get("Authorization"); got != "Bearer secret" {
		t.Errorf("same IPv6 origin Authorization = %q, want injected value", got)
	}

	rec.got = nil
	other, err := http.NewRequest(http.MethodGet, "https://[::1:1]/mcp", nil)
	if err != nil {
		t.Fatalf("new distinct-origin request: %v", err)
	}
	if _, err := rt.RoundTrip(other); err != nil {
		t.Fatalf("distinct-origin round trip: %v", err)
	}
	if got := rec.got.Header.Get("Authorization"); got != "" {
		t.Errorf("distinct IPv6 origin Authorization = %q, want none", got)
	}
}

// An unparseable or hostless endpoint must fail closed: the returned client
// injects nothing rather than leaking credentials to every host.
func TestClientWithHeaders_HostlessEndpointFailsClosed(t *testing.T) {
	for _, endpoint := range []string{"/relative/mcp", "://bad-url", ""} {
		client := mcphttp.ClientWithHeaders(nil, endpoint, map[string]string{"Authorization": "Bearer secret"})
		rt, ok := client.Transport.(*mcphttp.HeaderRoundTripper)
		if !ok {
			// Fail-closed is implemented by leaving the base transport in place.
			continue
		}
		rec := &recordingRoundTripper{}
		rt.Base = rec
		req, err := http.NewRequest(http.MethodGet, "https://mcp.example/mcp", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		if _, err := rt.RoundTrip(req); err != nil {
			t.Fatalf("round trip: %v", err)
		}
		if got := rec.got.Header.Get("Authorization"); got != "" {
			t.Errorf("endpoint %q: Authorization = %q, want none (must fail closed)", endpoint, got)
		}
	}
}

// recordedMCPHTTPRequest is one request observed by a test MCP server,
// including its cloned headers so concurrent handlers do not race the test.
type recordedMCPHTTPRequest struct {
	Method        string
	Path          string
	Authorization string
	Header        http.Header
}

// mcpHTTPRecorder records every request that reaches a test MCP server.
type mcpHTTPRecorder struct {
	mu       sync.Mutex
	requests []recordedMCPHTTPRequest
}

func (r *mcpHTTPRecorder) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		r.record(request)
		next.ServeHTTP(w, request)
	})
}

func (r *mcpHTTPRecorder) record(request *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, recordedMCPHTTPRequest{
		Method:        request.Method,
		Path:          request.URL.Path,
		Authorization: request.Header.Get("Authorization"),
		Header:        request.Header.Clone(),
	})
}

func (r *mcpHTTPRecorder) snapshot() []recordedMCPHTTPRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedMCPHTTPRequest(nil), r.requests...)
}

// newMCPHTTPTestServer starts a real MCP SDK server for http or sse, behind
// wrap when supplied.
func newMCPHTTPTestServer(t *testing.T, kind string, wrap func(http.Handler) http.Handler) *httptest.Server {
	t.Helper()
	return startMCPHTTPTestServer(t, kind, wrap, false)
}

// newMCPHTTPTLSTestServer is newMCPHTTPTestServer over HTTPS with a test CA
// that callers inject into their client.
func newMCPHTTPTLSTestServer(t *testing.T, kind string, wrap func(http.Handler) http.Handler) *httptest.Server {
	t.Helper()
	return startMCPHTTPTestServer(t, kind, wrap, true)
}

func startMCPHTTPTestServer(t *testing.T, kind string, wrap func(http.Handler) http.Handler, useTLS bool) *httptest.Server {
	t.Helper()
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "mcphttp-test-server", Version: "v1"}, nil)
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
	var srv *httptest.Server
	if useTLS {
		srv = httptest.NewUnstartedServer(handler)
		srv.Config.ErrorLog = log.New(io.Discard, "", 0)
		srv.StartTLS()
	} else {
		srv = httptest.NewServer(handler)
	}
	t.Cleanup(srv.Close)
	return srv
}

// newMCPHTTPTLSClient returns a client trusting the supplied TLS test servers'
// certificates.
func newMCPHTTPTLSClient(t *testing.T, servers ...*httptest.Server) *http.Client {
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

// countingRoundTripper counts requests sent through the base client it wraps.
type countingRoundTripper struct {
	base  http.RoundTripper
	count int
	mu    sync.Mutex
}

func (c *countingRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.count++
	c.mu.Unlock()
	return c.base.RoundTrip(request)
}

func (c *countingRoundTripper) requests() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}

// testOAuthServer is a local TLS server for OAuth metadata routes with its
// test CA wired into client().
type testOAuthServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	routes map[string]http.HandlerFunc
	paths  []string
}

func newTestOAuthServer(t *testing.T) *testOAuthServer {
	t.Helper()
	s := &testOAuthServer{routes: make(map[string]http.HandlerFunc)}
	s.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		s.mu.Lock()
		s.paths = append(s.paths, request.URL.Path)
		handler := s.routes[request.URL.Path]
		s.mu.Unlock()
		if handler == nil {
			http.NotFound(w, request)
			return
		}
		handler(w, request)
	}))
	s.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.srv.StartTLS()
	t.Cleanup(s.srv.Close)
	return s
}

func (s *testOAuthServer) handle(path string, handler http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routes[path] = handler
}

func (s *testOAuthServer) serveMetadata(t *testing.T, endpoint string) {
	t.Helper()
	s.handle("/prm", func(w http.ResponseWriter, request *http.Request) {
		writeTestJSON(t, w, map[string]any{
			"resource":              endpoint,
			"authorization_servers": []string{s.srv.URL},
			"scopes_supported":      []string{"files:read", "files:write"},
		})
	})
	s.handle("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, request *http.Request) {
		writeTestJSON(t, w, map[string]any{
			"issuer":                           s.srv.URL,
			"authorization_endpoint":           s.srv.URL + "/authorize",
			"token_endpoint":                   s.srv.URL + "/token",
			"registration_endpoint":            s.srv.URL + "/register",
			"code_challenge_methods_supported": []string{"S256"},
		})
	})
}

func writeTestJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Errorf("marshal test JSON: %v", err)
		http.Error(w, "encode", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func newMCPHTTPAuth(t *testing.T, client *http.Client) (*mcpauth.Store, *mcpauth.Authenticator) {
	t.Helper()
	store, err := mcpauth.OpenStore(filepath.Join(t.TempDir(), "mcp-oauth"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	return store, mcpauth.NewAuthenticator(store, client)
}

func saveMCPHTTPToken(t *testing.T, store *mcpauth.Store, issuer, endpoint, accessToken string) {
	t.Helper()
	record := mcpauth.TokenRecord{
		Version:                 1,
		Issuer:                  issuer,
		Endpoint:                endpoint,
		Resource:                endpoint,
		TokenEndpoint:           issuer + "/token",
		TokenEndpointAuthMethod: "none",
		RevocationAuthMethod:    "none",
		ClientID:                "mcphttp-test-client",
		ClientSource:            mcpauth.ClientSourceConfig,
		RedirectURI:             mcpauth.DefaultRedirectURI,
		RequestedScopes:         []string{"files:read"},
		GrantedScopes:           []string{"files:read"},
		SignInID:                "mcphttp-test-signin",
		SignInGeneration:        1,
		AccessToken:             accessToken,
		RefreshToken:            "mcphttp-test-refresh",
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

func TestBuildServerTransport_TokenRefreshIgnoresStaticContentType(t *testing.T) {
	t.Parallel()
	const refreshedToken = "refreshed-access-token"
	recorder := &mcpHTTPRecorder{}
	var tokenMu sync.Mutex
	var tokenContentTypes []string
	var srv *httptest.Server
	srv = newMCPHTTPTLSTestServer(t, "http", func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			switch request.URL.Path {
			case "/prm":
				writeTestJSON(t, w, map[string]any{
					"resource":              srv.URL,
					"authorization_servers": []string{srv.URL},
					"scopes_supported":      []string{"files:read", "files:write"},
				})
				return
			case "/.well-known/oauth-authorization-server":
				writeTestJSON(t, w, map[string]any{
					"issuer":                           srv.URL,
					"authorization_endpoint":           srv.URL + "/authorize",
					"token_endpoint":                   srv.URL + "/token",
					"registration_endpoint":            srv.URL + "/register",
					"code_challenge_methods_supported": []string{"S256"},
				})
				return
			case "/token":
				tokenMu.Lock()
				tokenContentTypes = append(tokenContentTypes, request.Header.Get("Content-Type"))
				tokenMu.Unlock()
				writeTestJSON(t, w, map[string]any{
					"access_token":  refreshedToken,
					"token_type":    "Bearer",
					"refresh_token": "mcphttp-test-refresh",
					"expires_in":    3600,
				})
				return
			}
			recorder.record(request)
			if request.Header.Get("Authorization") != "Bearer "+refreshedToken {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer resource_metadata=%q, scope=%q", srv.URL+"/prm", "files:read files:write"))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, request)
		})
	})
	endpoint, err := mcpauth.CanonicalEndpoint(srv.URL)
	if err != nil {
		t.Fatalf("CanonicalEndpoint: %v", err)
	}
	store, err := mcpauth.OpenStore(filepath.Join(t.TempDir(), "mcp-oauth"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	saveMCPHTTPToken(t, store, srv.URL, endpoint, "expired-access-token")
	lock, err := store.AcquireTokenLock(context.Background(), srv.URL, endpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock: %v", err)
	}
	record, found, err := lock.Load()
	if err != nil || !found {
		lock.Unlock()
		t.Fatalf("Load token record = (%+v, found=%v, err=%v)", record, found, err)
	}
	expired := time.Now().Add(-time.Hour)
	record.Expiry = &expired
	err = lock.Save(record)
	lock.Unlock()
	if err != nil {
		t.Fatalf("Save expired token record: %v", err)
	}
	tlsClient := newMCPHTTPTLSClient(t, srv)
	auth := mcpauth.NewAuthenticator(store, tlsClient)
	cfg := mcpconfig.ServerConfig{
		Name:    "refresh-static-content-type",
		Type:    "http",
		URL:     srv.URL,
		Headers: map[string]string{"Content-Type": "application/json", "X-Trace": "trace-value"},
		OAuth:   &mcpauth.Config{ClientID: "mcphttp-test-client"},
	}
	transport, err := mcphttp.BuildServerTransport(cfg, mcphttp.TransportOptions{
		BaseClient: newMCPHTTPTLSClient(t, srv),
		Auth:       auth,
	})
	if err != nil {
		t.Fatalf("BuildServerTransport: %v", err)
	}
	connectMCPHTTPSession(t, transport)

	tokenMu.Lock()
	contentTypes := append([]string(nil), tokenContentTypes...)
	tokenMu.Unlock()
	if len(contentTypes) == 0 {
		t.Fatal("token refresh never reached token endpoint")
	}
	for _, contentType := range contentTypes {
		if !strings.HasPrefix(contentType, "application/x-www-form-urlencoded") {
			t.Fatalf("token refresh Content-Type = %q, want application/x-www-form-urlencoded", contentType)
		}
	}
	var sawRefreshed bool
	for _, request := range recorder.snapshot() {
		if request.Authorization == "Bearer "+refreshedToken {
			sawRefreshed = true
		}
	}
	if !sawRefreshed {
		t.Fatalf("MCP server saw no request with refreshed bearer; requests = %+v", recorder.snapshot())
	}
}

func connectMCPHTTPSession(t *testing.T, transport mcpsdk.Transport) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "mcphttp-test", Version: "v1"}, nil)
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("MCP connect: %v", err)
	}
	if err := session.Close(); err != nil {
		t.Fatalf("MCP session close: %v", err)
	}
}

// TestBuildServerTransport pins the shared server transport builder: static
// headers and base clients keep BuildTransport's behavior, OAuth-eligible
// servers require an authenticator and compose static headers inside the auth
// client, invalid OAuth configuration is a typed configuration error, and the
// streamable transport carries DisableStandaloneSSE.
func TestBuildServerTransport(t *testing.T) {
	t.Parallel()

	t.Run("static-header server uses base client and headers", func(t *testing.T) {
		t.Parallel()
		for _, kind := range []string{"http", "sse"} {
			t.Run(kind, func(t *testing.T) {
				t.Parallel()
				recorder := &mcpHTTPRecorder{}
				srv := newMCPHTTPTestServer(t, kind, recorder.wrap)
				baseTransport := http.DefaultTransport.(*http.Transport).Clone()
				t.Cleanup(baseTransport.CloseIdleConnections)
				base := &http.Client{Transport: &countingRoundTripper{base: baseTransport}}
				counting := base.Transport.(*countingRoundTripper)

				cfg := mcpconfig.ServerConfig{
					Name:    "static",
					Type:    kind,
					URL:     srv.URL,
					Headers: map[string]string{"Authorization": "Bearer static-token", "X-Extra": "extra"},
				}
				transport, err := mcphttp.BuildServerTransport(cfg, mcphttp.TransportOptions{BaseClient: base})
				if err != nil {
					t.Fatalf("BuildServerTransport(%s): %v", kind, err)
				}
				switch built := transport.(type) {
				case *mcpsdk.StreamableClientTransport:
					if built.OAuthHandler != nil {
						t.Error("streamable OAuthHandler is set, want nil")
					}
				case *mcpsdk.SSEClientTransport:
				default:
					t.Fatalf("BuildServerTransport(%s) = %T", kind, transport)
				}

				connectMCPHTTPSession(t, transport)
				if counting.requests() == 0 {
					t.Error("base client transport received no requests")
				}
				requests := recorder.snapshot()
				if len(requests) == 0 {
					t.Fatal("test MCP server saw no requests")
				}
				for _, request := range requests {
					if request.Authorization != "Bearer static-token" {
						t.Errorf("%s %s Authorization = %q, want configured static header", request.Method, request.Path, request.Authorization)
					}
					if got := request.Header.Get("X-Extra"); got != "extra" {
						t.Errorf("%s %s X-Extra = %q, want %q", request.Method, request.Path, got, "extra")
					}
				}
			})
		}
	})

	t.Run("oauth server with stored token authenticates", func(t *testing.T) {
		t.Parallel()
		for _, kind := range []string{"http", "sse"} {
			t.Run(kind, func(t *testing.T) {
				t.Parallel()
				const accessToken = "stored-access-token"
				oauthServer := newTestOAuthServer(t)
				recorder := &mcpHTTPRecorder{}
				srv := newMCPHTTPTestServer(t, kind, func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
						recorder.record(request)
						if request.Header.Get("Authorization") != "Bearer "+accessToken {
							w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer resource_metadata=%q, scope=%q", oauthServer.srv.URL+"/prm", "files:read files:write"))
							w.WriteHeader(http.StatusUnauthorized)
							return
						}
						next.ServeHTTP(w, request)
					})
				})
				endpoint, err := mcpauth.CanonicalEndpoint(srv.URL)
				if err != nil {
					t.Fatalf("CanonicalEndpoint: %v", err)
				}
				oauthServer.serveMetadata(t, endpoint)
				store, auth := newMCPHTTPAuth(t, oauthServer.srv.Client())
				saveMCPHTTPToken(t, store, oauthServer.srv.URL, endpoint, accessToken)

				cfg := mcpconfig.ServerConfig{
					Name:  "oauth",
					Type:  kind,
					URL:   srv.URL,
					OAuth: &mcpauth.Config{ClientID: "mcphttp-test-client"},
				}
				transport, err := mcphttp.BuildServerTransport(cfg, mcphttp.TransportOptions{
					BaseClient: oauthServer.srv.Client(),
					Auth:       auth,
				})
				if err != nil {
					t.Fatalf("BuildServerTransport(%s): %v", kind, err)
				}
				if streamable, ok := transport.(*mcpsdk.StreamableClientTransport); ok && streamable.OAuthHandler != nil {
					t.Error("streamable OAuthHandler is set, want nil")
				}
				connectMCPHTTPSession(t, transport)

				requests := recorder.snapshot()
				var sawToken bool
				for _, request := range requests {
					if request.Authorization == "Bearer "+accessToken {
						sawToken = true
					}
				}
				if !sawToken {
					t.Fatalf("MCP server saw no request carrying stored bearer; requests = %+v", requests)
				}
			})
		}
	})

	t.Run("static headers plus oauth apply on first and retried requests", func(t *testing.T) {
		t.Parallel()
		const accessToken = "stored-access-token"
		oauthServer := newTestOAuthServer(t)
		recorder := &mcpHTTPRecorder{}
		srv := newMCPHTTPTestServer(t, "http", func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				recorder.record(request)
				if request.Header.Get("Authorization") != "Bearer "+accessToken {
					w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer resource_metadata=%q, scope=%q", oauthServer.srv.URL+"/prm", "files:read files:write"))
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, request)
			})
		})
		endpoint, err := mcpauth.CanonicalEndpoint(srv.URL)
		if err != nil {
			t.Fatalf("CanonicalEndpoint: %v", err)
		}
		oauthServer.serveMetadata(t, endpoint)
		store, auth := newMCPHTTPAuth(t, oauthServer.srv.Client())
		saveMCPHTTPToken(t, store, oauthServer.srv.URL, endpoint, accessToken)

		cfg := mcpconfig.ServerConfig{
			Name:    "static-and-oauth",
			Type:    "http",
			URL:     srv.URL,
			Headers: map[string]string{"X-Trace": "trace-value"},
			OAuth:   &mcpauth.Config{ClientID: "mcphttp-test-client"},
		}
		transport, err := mcphttp.BuildServerTransport(cfg, mcphttp.TransportOptions{
			BaseClient: oauthServer.srv.Client(),
			Auth:       auth,
		})
		if err != nil {
			t.Fatalf("BuildServerTransport: %v", err)
		}
		connectMCPHTTPSession(t, transport)

		requests := recorder.snapshot()
		if len(requests) < 2 {
			t.Fatalf("MCP server saw %d requests, want at least the anonymous and retried requests", len(requests))
		}
		for _, request := range requests {
			if got := request.Header.Get("X-Trace"); got != "trace-value" {
				t.Errorf("%s %s X-Trace = %q, want configured static header", request.Method, request.Path, got)
			}
		}
		if requests[0].Authorization != "" {
			t.Errorf("first request Authorization = %q, want anonymous first attempt", requests[0].Authorization)
		}
		var sawRetriedBearer bool
		for _, request := range requests[1:] {
			if request.Authorization == "Bearer "+accessToken {
				sawRetriedBearer = true
				break
			}
		}
		if !sawRetriedBearer {
			t.Fatalf("no retried request carried stored bearer; requests = %+v", requests)
		}
	})

	t.Run("oauth with static headers preserves auth HTTP client when base client is nil", func(t *testing.T) {
		t.Parallel()
		const accessToken = "stored-access-token"
		oauthServer := newTestOAuthServer(t)
		recorder := &mcpHTTPRecorder{}
		srv := newMCPHTTPTLSTestServer(t, "http", func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				recorder.record(request)
				if request.Header.Get("Authorization") != "Bearer "+accessToken {
					w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer resource_metadata=%q, scope=%q", oauthServer.srv.URL+"/prm", "files:read files:write"))
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, request)
			})
		})
		endpoint, err := mcpauth.CanonicalEndpoint(srv.URL)
		if err != nil {
			t.Fatalf("CanonicalEndpoint: %v", err)
		}
		oauthServer.serveMetadata(t, endpoint)
		authClient := newMCPHTTPTLSClient(t, oauthServer.srv, srv)
		authClient.Timeout = 5 * time.Second
		store, auth := newMCPHTTPAuth(t, authClient)
		saveMCPHTTPToken(t, store, oauthServer.srv.URL, endpoint, accessToken)

		cfg := mcpconfig.ServerConfig{
			Name:    "static-and-oauth-tls",
			Type:    "http",
			URL:     srv.URL,
			Headers: map[string]string{"X-Trace": "trace-value"},
			OAuth:   &mcpauth.Config{ClientID: "mcphttp-test-client"},
		}
		transport, err := mcphttp.BuildServerTransport(cfg, mcphttp.TransportOptions{Auth: auth})
		if err != nil {
			t.Fatalf("BuildServerTransport: %v", err)
		}
		streamable, ok := transport.(*mcpsdk.StreamableClientTransport)
		if !ok {
			t.Fatalf("transport = %T, want *mcpsdk.StreamableClientTransport", transport)
		}
		if streamable.HTTPClient == nil {
			t.Fatal("streamable HTTPClient is nil, want auth client copy")
		}
		if streamable.HTTPClient.Timeout != 0 {
			t.Errorf("streamable HTTPClient.Timeout = %v, want 0 so streaming GET keeps its context lifetime", streamable.HTTPClient.Timeout)
		}
		connectMCPHTTPSession(t, transport)

		requests := recorder.snapshot()
		if len(requests) < 2 {
			t.Fatalf("MCP server saw %d requests, want at least the anonymous and retried requests", len(requests))
		}
		for _, request := range requests {
			if got := request.Header.Get("X-Trace"); got != "trace-value" {
				t.Errorf("%s %s X-Trace = %q, want configured static header", request.Method, request.Path, got)
			}
		}
		if requests[0].Authorization != "" {
			t.Errorf("first request Authorization = %q, want anonymous first attempt", requests[0].Authorization)
		}
		var sawRetriedBearer bool
		for _, request := range requests[1:] {
			if request.Authorization == "Bearer "+accessToken {
				sawRetriedBearer = true
				break
			}
		}
		if !sawRetriedBearer {
			t.Fatalf("no retried request carried stored bearer; requests = %+v", requests)
		}
	})

	t.Run("oauth configuration and missing authenticator are rejected", func(t *testing.T) {
		t.Parallel()
		_, auth := newMCPHTTPAuth(t, nil)
		for _, kind := range []string{"http", "sse"} {
			t.Run(kind, func(t *testing.T) {
				t.Parallel()
				cfg := mcpconfig.ServerConfig{
					Name:  "eligible",
					Type:  kind,
					URL:   "https://mcp.example.test/mcp",
					OAuth: &mcpauth.Config{ClientMetadataURL: "http://client.example.test/client.json"},
				}
				transport, err := mcphttp.BuildServerTransport(cfg, mcphttp.TransportOptions{Auth: auth})
				if transport != nil {
					t.Errorf("invalid OAuth config returned transport %T, want nil", transport)
				}
				authErr, ok := errors.AsType[*mcpauth.AuthError](err)
				if !ok {
					t.Fatalf("invalid OAuth config error = %v, want *mcpauth.AuthError", err)
				}
				if authErr.Kind != mcpauth.ErrKindConfiguration {
					t.Errorf("invalid OAuth config kind = %q, want %q", authErr.Kind, mcpauth.ErrKindConfiguration)
				}

				unsigned := mcpconfig.ServerConfig{Name: "unsigned", Type: kind, URL: "https://mcp.example.test/mcp"}
				transport, err = mcphttp.BuildServerTransport(unsigned, mcphttp.TransportOptions{})
				if transport != nil {
					t.Errorf("OAuth-eligible server without authenticator returned transport %T, want nil", transport)
				}
				authErr, ok = errors.AsType[*mcpauth.AuthError](err)
				if !ok {
					t.Fatalf("missing authenticator error = %v, want *mcpauth.AuthError", err)
				}
				if authErr.Kind != mcpauth.ErrKindConfiguration {
					t.Errorf("missing authenticator kind = %q, want %q", authErr.Kind, mcpauth.ErrKindConfiguration)
				}
			})
		}
	})

	t.Run("DisableStandaloneSSE and compatibility refusals", func(t *testing.T) {
		t.Parallel()
		_, auth := newMCPHTTPAuth(t, nil)
		cfg := mcpconfig.ServerConfig{Name: "standalone", Type: "http", URL: "https://mcp.example.test/mcp"}
		for _, disabled := range []bool{false, true} {
			transport, err := mcphttp.BuildServerTransport(cfg, mcphttp.TransportOptions{
				Auth:                 auth,
				DisableStandaloneSSE: disabled,
			})
			if err != nil {
				t.Fatalf("BuildServerTransport(DisableStandaloneSSE=%v): %v", disabled, err)
			}
			streamable, ok := transport.(*mcpsdk.StreamableClientTransport)
			if !ok {
				t.Fatalf("transport = %T, want *mcpsdk.StreamableClientTransport", transport)
			}
			if streamable.DisableStandaloneSSE != disabled {
				t.Errorf("DisableStandaloneSSE = %v, want %v", streamable.DisableStandaloneSSE, disabled)
			}
			if streamable.OAuthHandler != nil {
				t.Error("OAuthHandler is set, want nil")
			}
		}

		if _, err := mcphttp.BuildServerTransport(mcpconfig.ServerConfig{Type: "stdio", Command: "true"}, mcphttp.TransportOptions{}); !errors.Is(err, mcphttp.ErrUnsupportedTransport) {
			t.Errorf("stdio error = %v, want ErrUnsupportedTransport", err)
		}
		if _, err := mcphttp.BuildServerTransport(mcpconfig.ServerConfig{Type: "http", URL: ""}, mcphttp.TransportOptions{Auth: auth}); !errors.Is(err, mcphttp.ErrEndpointRequired) {
			t.Errorf("empty http URL error = %v, want ErrEndpointRequired", err)
		}
	})
}

func TestBuildServerTransport_RequestTimeoutPolicy(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"http", "sse"} {
		for _, oauthEnabled := range []bool{false, true} {
			name := kind + "/static"
			if oauthEnabled {
				name = kind + "/oauth"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					release := make(chan struct{})
					var releaseOnce sync.Once
					closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
					t.Cleanup(closeRelease)
					scripted := &mcpHTTPTimeoutTransport{authorize: oauthEnabled, release: release}
					observer := &mcpHTTPTimeoutObserver{
						base:         scripted,
						observations: make(map[string][]bool),
					}
					base := &http.Client{Transport: observer}
					var (
						callbackMu   sync.Mutex
						callbackSeen = make(map[string]bool)
					)
					cfg := mcpconfig.ServerConfig{Name: "timeout", Type: kind, URL: mcpHTTPTimeoutEndpoint}
					opts := mcphttp.TransportOptions{
						BaseClient: base,
						RequestTimeout: func(request *http.Request) time.Duration {
							callbackMu.Lock()
							callbackSeen[request.Method] = true
							callbackMu.Unlock()
							switch request.Method {
							case http.MethodPost, http.MethodDelete:
								return 80 * time.Millisecond
							default:
								return 0
							}
						},
					}
					if oauthEnabled {
						store, auth := newMCPHTTPAuth(t, base)
						saveMCPHTTPToken(t, store, mcpHTTPTimeoutIssuer, mcpHTTPTimeoutEndpoint, mcpHTTPTimeoutAccessToken)
						cfg.OAuth = &mcpauth.Config{ClientID: "mcphttp-test-client"}
						opts.Auth = auth
					} else {
						cfg.Headers = map[string]string{"Authorization": "Bearer static-token"}
					}
					transport, err := mcphttp.BuildServerTransport(cfg, opts)
					if err != nil {
						t.Fatalf("BuildServerTransport: %v", err)
					}
					client := mcpHTTPTransportClient(t, transport)

					postRequest, err := http.NewRequest(http.MethodPost, mcpHTTPTimeoutEndpoint, strings.NewReader(`{}`))
					if err != nil {
						t.Fatalf("NewRequest POST: %v", err)
					}
					postErr := mcpHTTPDoWithin(t, client, postRequest)
					if !errors.Is(postErr, context.DeadlineExceeded) {
						t.Fatalf("delayed POST error = %v, want context deadline exceeded", postErr)
					}
					deleteRequest, err := http.NewRequest(http.MethodDelete, mcpHTTPTimeoutEndpoint, nil)
					if err != nil {
						t.Fatalf("NewRequest DELETE: %v", err)
					}
					deleteErr := mcpHTTPDoWithin(t, client, deleteRequest)
					if !errors.Is(deleteErr, context.DeadlineExceeded) {
						t.Fatalf("delayed DELETE error = %v, want context deadline exceeded", deleteErr)
					}

					streamResponse, err := client.Get(mcpHTTPTimeoutEndpoint)
					if err != nil {
						t.Fatalf("streaming GET: %v", err)
					}
					defer streamResponse.Body.Close()
					reader := bufio.NewReader(streamResponse.Body)
					firstLine, err := reader.ReadString('\n')
					if err != nil || firstLine != "one\n" {
						t.Fatalf("first stream chunk = (%q, %v), want (%q, nil)", firstLine, err, "one\n")
					}
					closeRelease()
					if secondLine, err := reader.ReadString('\n'); err != nil || secondLine != "two\n" {
						t.Fatalf("second stream chunk = (%q, %v), want (%q, nil)", secondLine, err, "two\n")
					}

					deadlines := observer.deadlinesByMethod()
					for _, method := range []string{http.MethodPost, http.MethodDelete} {
						observed := deadlines[method]
						if len(observed) == 0 {
							t.Fatalf("%s observations = %v, want at least one", method, observed)
						}
						for _, hasDeadline := range observed {
							if !hasDeadline {
								t.Fatalf("%s request had no deadline, want bounded by RequestTimeout", method)
							}
						}
					}
					if oauthEnabled && len(deadlines[http.MethodPost]) < 2 {
						t.Fatalf("OAuth POST observations = %v, want anonymous request and authenticated retry", deadlines[http.MethodPost])
					}
					getDeadlines := deadlines[http.MethodGet]
					if len(getDeadlines) == 0 {
						t.Fatal("streaming GET observations = none, want at least one")
					}
					for _, hasDeadline := range getDeadlines {
						if hasDeadline {
							t.Fatal("streaming GET received a request deadline, want none")
						}
					}

					callbackMu.Lock()
					seen := make(map[string]bool, len(callbackSeen))
					for method := range callbackSeen {
						seen[method] = true
					}
					callbackMu.Unlock()
					for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
						if !seen[method] {
							t.Fatalf("RequestTimeout callback saw %v, want %s", seen, method)
						}
					}
					client.CloseIdleConnections()
					if observer.closeCalls == 0 {
						t.Fatal("CloseIdleConnections did not reach the wrapped transport")
					}
				})
			})
		}
	}
}

const (
	mcpHTTPTimeoutEndpoint    = "https://mcp.example.test/mcp"
	mcpHTTPTimeoutIssuer      = "https://mcp.example.test"
	mcpHTTPTimeoutAccessToken = "mcphttp-timeout-access-token"
)

// mcpHTTPTimeoutTransport is an in-memory MCP/OAuth server transport so the
// request deadline test runs under synctest's deterministic clock instead of
// racing real TLS and discovery round trips.
type mcpHTTPTimeoutTransport struct {
	authorize bool
	release   <-chan struct{}
}

func (t *mcpHTTPTimeoutTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		defer request.Body.Close()
	}
	switch request.URL.Path {
	case "/prm":
		return mcpHTTPTimeoutJSONResponse(request, http.StatusOK, map[string]any{
			"resource":              mcpHTTPTimeoutEndpoint,
			"authorization_servers": []string{mcpHTTPTimeoutIssuer},
			"scopes_supported":      []string{"files:read"},
		}), nil
	case "/.well-known/oauth-authorization-server":
		return mcpHTTPTimeoutJSONResponse(request, http.StatusOK, map[string]any{
			"issuer":                           mcpHTTPTimeoutIssuer,
			"authorization_endpoint":           mcpHTTPTimeoutIssuer + "/authorize",
			"token_endpoint":                   mcpHTTPTimeoutIssuer + "/token",
			"code_challenge_methods_supported": []string{"S256"},
		}), nil
	case "/token":
		return mcpHTTPTimeoutJSONResponse(request, http.StatusOK, map[string]any{
			"access_token":  mcpHTTPTimeoutAccessToken,
			"refresh_token": "mcphttp-timeout-refresh-token",
			"token_type":    "Bearer",
			"expires_in":    3600,
		}), nil
	case "/mcp":
		if t.authorize && request.Header.Get("Authorization") != "Bearer "+mcpHTTPTimeoutAccessToken {
			header := make(http.Header)
			header.Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, mcpHTTPTimeoutIssuer+"/prm"))
			return mcpHTTPTimeoutHTTPResponse(request, http.StatusUnauthorized, header, http.NoBody), nil
		}
		switch request.Method {
		case http.MethodGet:
			header := make(http.Header)
			header.Set("Content-Type", "text/event-stream")
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     header,
				Body:       &mcpHTTPTimeoutStreamBody{release: t.release, ctx: request.Context()},
				Request:    request,
			}, nil
		case http.MethodPost, http.MethodDelete:
			select {
			case <-request.Context().Done():
				return nil, request.Context().Err()
			case <-t.release:
				return mcpHTTPTimeoutHTTPResponse(request, http.StatusOK, make(http.Header), http.NoBody), nil
			}
		default:
			return mcpHTTPTimeoutHTTPResponse(request, http.StatusMethodNotAllowed, make(http.Header), http.NoBody), nil
		}
	default:
		return mcpHTTPTimeoutHTTPResponse(request, http.StatusNotFound, make(http.Header), http.NoBody), nil
	}
}

func (*mcpHTTPTimeoutTransport) CloseIdleConnections() {}

func mcpHTTPTimeoutJSONResponse(request *http.Request, status int, value any) *http.Response {
	data, err := json.Marshal(value)
	if err != nil {
		return mcpHTTPTimeoutHTTPResponse(request, http.StatusInternalServerError, make(http.Header), http.NoBody)
	}
	header := make(http.Header)
	header.Set("Content-Type", "application/json")
	return mcpHTTPTimeoutHTTPResponse(request, status, header, io.NopCloser(bytes.NewReader(data)))
}

func mcpHTTPTimeoutHTTPResponse(request *http.Request, status int, header http.Header, body io.ReadCloser) *http.Response {
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     header,
		Body:       body,
		Request:    request,
	}
}

type mcpHTTPTimeoutStreamBody struct {
	release <-chan struct{}
	ctx     context.Context
	step    int
}

func (b *mcpHTTPTimeoutStreamBody) Read(p []byte) (int, error) {
	switch b.step {
	case 0:
		b.step = 1
		return copy(p, "one\n"), nil
	case 1:
		select {
		case <-b.release:
		case <-b.ctx.Done():
			return 0, b.ctx.Err()
		}
		b.step = 2
		return copy(p, "two\n"), nil
	default:
		return 0, io.EOF
	}
}

func (*mcpHTTPTimeoutStreamBody) Close() error { return nil }

type mcpHTTPTimeoutObserver struct {
	base         http.RoundTripper
	mu           sync.Mutex
	observations map[string][]bool
	closeCalls   int
}

func (o *mcpHTTPTimeoutObserver) RoundTrip(request *http.Request) (*http.Response, error) {
	_, hasDeadline := request.Context().Deadline()
	o.mu.Lock()
	if request.URL.Path == "/mcp" {
		o.observations[request.Method] = append(o.observations[request.Method], hasDeadline)
	}
	o.mu.Unlock()
	return o.base.RoundTrip(request)
}

func (o *mcpHTTPTimeoutObserver) CloseIdleConnections() {
	o.mu.Lock()
	o.closeCalls++
	o.mu.Unlock()
	if closer, ok := o.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (o *mcpHTTPTimeoutObserver) deadlinesByMethod() map[string][]bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	deadlines := make(map[string][]bool, len(o.observations))
	for method, list := range o.observations {
		deadlines[method] = append([]bool(nil), list...)
	}
	return deadlines
}

func mcpHTTPTransportClient(t *testing.T, transport mcpsdk.Transport) *http.Client {
	t.Helper()
	switch typed := transport.(type) {
	case *mcpsdk.StreamableClientTransport:
		if typed.HTTPClient == nil {
			t.Fatal("streamable transport HTTPClient is nil")
		}
		return typed.HTTPClient
	case *mcpsdk.SSEClientTransport:
		if typed.HTTPClient == nil {
			t.Fatal("SSE transport HTTPClient is nil")
		}
		return typed.HTTPClient
	default:
		t.Fatalf("transport = %T, want streamable or SSE transport", transport)
		return nil
	}
}

func mcpHTTPDoWithin(t *testing.T, client *http.Client, request *http.Request) error {
	t.Helper()
	errCh := make(chan error, 1)
	go func() {
		response, err := client.Do(request)
		if response != nil {
			_ = response.Body.Close()
		}
		errCh <- err
	}()
	select {
	case err := <-errCh:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s %s did not finish", request.Method, request.URL)
		return nil
	}
}

func startNonLoopbackMCPServer(t *testing.T, kind string, wrap func(http.Handler) http.Handler) (*httptest.Server, *http.Client, string) {
	t.Helper()
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "nonloopback-test", Version: "v1"}, nil)
	var handler http.Handler
	switch kind {
	case "http":
		handler = mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server {
			return server
		}, &mcpsdk.StreamableHTTPOptions{
			JSONResponse:               true,
			DisableLocalhostProtection: true,
		})
	case "sse":
		handler = mcpsdk.NewSSEHandler(func(*http.Request) *mcpsdk.Server {
			return server
		}, &mcpsdk.SSEOptions{
			DisableLocalhostProtection: true,
		})
	default:
		t.Fatalf("unknown transport %q", kind)
	}
	if wrap != nil {
		handler = wrap(handler)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", srv.URL, err)
	}
	targetAddr := srv.Listener.Addr().String()
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, targetAddr)
	}
	t.Cleanup(transport.CloseIdleConnections)
	endpoint := "http://mcp.nonloopback.test:" + parsed.Port()
	return srv, &http.Client{Transport: transport}, endpoint
}

func TestBuildServerTransport_NonLoopbackAnonymousHTTPAndSSE(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"http", "sse"} {
		t.Run("anonymous "+kind+" handshake succeeds", func(t *testing.T) {
			t.Parallel()
			recorder := &mcpHTTPRecorder{}
			_, baseClient, endpoint := startNonLoopbackMCPServer(t, kind, recorder.wrap)
			_, auth := newMCPHTTPAuth(t, baseClient)

			cfg := mcpconfig.ServerConfig{Name: "anon", Type: kind, URL: endpoint}
			transport, err := mcphttp.BuildServerTransport(cfg, mcphttp.TransportOptions{
				BaseClient:           baseClient,
				Auth:                 auth,
				DisableStandaloneSSE: kind == "http",
			})
			if err != nil {
				t.Fatalf("BuildServerTransport(%s, non-loopback anonymous): %v", kind, err)
			}
			connectMCPHTTPSession(t, transport)

			requests := recorder.snapshot()
			if len(requests) == 0 {
				t.Fatal("server observed no requests")
			}
			for _, req := range requests {
				if req.Authorization != "" {
					t.Errorf("%s %s sent Authorization %q, want anonymous", req.Method, req.Path, req.Authorization)
				}
			}
		})

		t.Run("challenged "+kind+" rejects without bearer or metadata", func(t *testing.T) {
			t.Parallel()
			recorder := &mcpHTTPRecorder{}
			_, baseClient, endpoint := startNonLoopbackMCPServer(t, kind, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					recorder.record(r)
					w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="https://auth.example.test/prm", scope="files:read"`)
					w.WriteHeader(http.StatusUnauthorized)
				})
			})
			store, auth := newMCPHTTPAuth(t, baseClient)
			canonical, err := mcpauth.CanonicalEndpoint(endpoint)
			if err != nil {
				t.Fatalf("CanonicalEndpoint: %v", err)
			}
			saveMCPHTTPToken(t, store, "https://issuer.example.test", canonical, "nonloopback-secret")

			cfg := mcpconfig.ServerConfig{Name: "gated", Type: kind, URL: endpoint}
			transport, err := mcphttp.BuildServerTransport(cfg, mcphttp.TransportOptions{
				BaseClient:           baseClient,
				Auth:                 auth,
				DisableStandaloneSSE: kind == "http",
			})
			if err != nil {
				t.Fatalf("BuildServerTransport(%s): %v", kind, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "mcphttp-test", Version: "v1"}, nil)
			session, err := client.Connect(ctx, transport, nil)
			if session != nil {
				_ = session.Close()
			}
			if err == nil {
				t.Fatal("Connect unexpectedly succeeded on challenged non-loopback HTTP endpoint")
			}
			authErr, ok := errors.AsType[*mcpauth.AuthError](err)
			if !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
				t.Fatalf("Connect error = %v, want configuration *mcpauth.AuthError", err)
			}
			requests := recorder.snapshot()
			if len(requests) == 0 {
				t.Fatal("server observed no requests")
			}
			var handshakeCount int
			for _, req := range requests {
				if req.Authorization != "" {
					t.Fatalf("%s %s carried Authorization %q, want empty", req.Method, req.Path, req.Authorization)
				}
				if req.Method != http.MethodDelete {
					handshakeCount++
				}
			}
			if handshakeCount != 1 {
				t.Fatalf("non-DELETE handshake requests = %d, want 1 (cold anonymous only, no bearer retry): %+v", handshakeCount, requests)
			}
		})
	}
}

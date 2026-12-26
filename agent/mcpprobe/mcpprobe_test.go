package mcpprobe_test

import (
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
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/internal/mcphttp"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/mcpprobe"
	"primeradiant.com/evener/internal/testwait"
)

// newMCPTestServer starts an httptest server speaking real MCP over
// streamable HTTP (JSONResponse, for deterministic single-shot responses,
// mirroring the SDK's own ExampleStreamableHTTPHandler). wrap, if non-nil,
// runs in front of every request before it reaches the MCP handler — used to
// inject artificial latency or capture headers without touching MCP
// internals.
func newMCPTestServer(t *testing.T, wrap func(http.Handler) http.Handler) *httptest.Server {
	t.Helper()
	return startMCPTestServer(t, wrap, false)
}

// newProbeMCPTLSServer is newMCPTestServer over HTTPS with a test CA that
// callers inject into their client.
func newProbeMCPTLSServer(t *testing.T, wrap func(http.Handler) http.Handler) *httptest.Server {
	t.Helper()
	return startMCPTestServer(t, wrap, true)
}

func startMCPTestServer(t *testing.T, wrap func(http.Handler) http.Handler, useTLS bool) *httptest.Server {
	t.Helper()
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "probe-test-server", Version: "v1"}, nil)
	handler := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server {
		return server
	}, &mcpsdk.StreamableHTTPOptions{JSONResponse: true})

	var h http.Handler = handler
	if wrap != nil {
		h = wrap(handler)
	}
	var srv *httptest.Server
	if useTLS {
		srv = httptest.NewUnstartedServer(h)
		srv.Config.ErrorLog = log.New(io.Discard, "", 0)
		srv.StartTLS()
	} else {
		srv = httptest.NewServer(h)
	}
	t.Cleanup(srv.Close)
	return srv
}

// newProbeTLSClient returns a client trusting the supplied TLS test servers'
// certificates.
func newProbeTLSClient(t *testing.T, servers ...*httptest.Server) *http.Client {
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

// A real MCP server that completes the initialize handshake reads "available".
func TestProbe_HTTP_ValidInitialize_Available(t *testing.T) {
	t.Parallel()
	srv := newMCPTestServer(t, nil)

	results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{
		{Name: "good", Type: "http", URL: srv.URL},
	})

	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}
	got := results[0]
	if got.Name != "good" || got.Transport != "http" {
		t.Errorf("Name/Transport = %q/%q, want good/http", got.Name, got.Transport)
	}
	if got.Status != "available" {
		t.Errorf("Status = %q, want available (Error=%q)", got.Status, got.Error)
	}
	if got.Error != "" {
		t.Errorf("Error = %q, want empty on success", got.Error)
	}
}

// A healthy server must still read "available" when some other component
// closes http.DefaultTransport's idle connections mid-handshake — which every
// httptest.Server.Close in the process does, so the parallel tests in this
// file do it to each other (#1486).
//
// The dangerous window is net/http's: after a bodyless response (the 202 to
// "notifications/initialized") the readLoop returns the connection to the
// idle pool BEFORE handing the response to roundTrip. A CloseIdleConnections
// landing in that gap closes the conn, and roundTrip — woken by the close,
// with the response not yet on its channel — reports the request as
// "connection broken: http: CloseIdleConnections called". The SDK does not
// retry a POST with a body, so Connect fails and the probe reads unreachable.
//
// httptrace.PutIdleConn fires on the readLoop exactly inside that gap, so the
// hook reaps the default pool there; the Gosched lets roundTrip observe the
// closed conn before the readLoop reaches its response send (measured on the
// unfixed probe: 3/50 failures without the yield, 47/50 with it). A probe
// that owns its transport has nothing in that pool, so the outcome no longer
// depends on scheduling.
func TestProbe_HTTP_ProcessWideIdleConnClose_Available(t *testing.T) {
	t.Parallel()
	srv := newMCPTestServer(t, nil)
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		PutIdleConn: func(error) {
			http.DefaultTransport.(*http.Transport).CloseIdleConnections()
			runtime.Gosched()
		},
	})

	results := mcpprobe.Probe(ctx, []mcpconfig.ServerConfig{
		{Name: "good", Type: "http", URL: srv.URL},
	})

	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}
	if got := results[0]; got.Status != "available" || got.Error != "" {
		t.Errorf("Status/Error = %q/%q, want available with no error", got.Status, got.Error)
	}
}

// A replaced http.DefaultTransport still carries the probe's requests: the
// hub's sandbox tests install a deny-all RoundTripper there to catch stray
// network access, and Probe only takes a private pool when the default
// transport has one to clone. Mutates the process-wide default, so not
// parallel.
func TestProbe_HTTP_ReplacedDefaultTransport_Honoured(t *testing.T) {
	recorder := &recordingTransport{}
	orig := http.DefaultTransport
	http.DefaultTransport = recorder
	t.Cleanup(func() { http.DefaultTransport = orig })

	results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{
		{Name: "denied", Type: "http", URL: "http://mcpprobe.invalid"},
	})

	if len(results) != 1 || results[0].Status != "unreachable" {
		t.Fatalf("results = %+v, want a single unreachable row", results)
	}
	if recorder.requests.Load() == 0 {
		t.Error("the replaced DefaultTransport saw no requests: Probe bypassed it")
	}
}

// recordingTransport refuses every request and counts them.
type recordingTransport struct{ requests atomic.Int32 }

func (r *recordingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.requests.Add(1)
	return nil, errors.New("network blocked by test")
}

// This is the exact bug the orphaned mcpstatus package had: it treated ANY
// HTTP response — even a 200 with a garbage body — as "available" because it
// never performed a real MCP handshake, just a HEAD-then-GET. A server that
// answers every request with HTTP 200 but a body that isn't a real MCP
// initialize response must fail Probe's real initialize handshake and read
// "unreachable" — a status-code-only check would wrongly call this
// "available".
func TestProbe_HTTP_NonMCPBody_Unreachable(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"message":"welcome to the widget REST API"}`))
	}))
	t.Cleanup(srv.Close)

	results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{
		{Name: "widget-api", Type: "http", URL: srv.URL},
	})

	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}
	got := results[0]
	if got.Status != "unreachable" {
		t.Errorf("Status = %q, want unreachable for a 200-but-non-MCP body", got.Status)
	}
	if got.Error == "" {
		t.Error(`Error = "", want a populated handshake failure`)
	}
}

// A connection that is actively refused (nobody listening) reads
// "unreachable" for both the http and sse transports.
//
// The port is picked on 127.0.0.2 because the kernel can hand a port freed on
// 127.0.0.1 to a parallel test's MCP server before the probe dials it, which
// made the probe read "available" on CI (#6397). A socket bound to 127.0.0.1
// does not answer connections addressed to 127.0.0.2, so no such server can
// answer this one. A dial to the closed 127.0.0.2 port is refused immediately
// rather than dropped, so the probe still reports the connection failure the
// test asserts. A host that cannot bind the alias skips rather than fails.
func TestProbe_ConnectionRefused_Unreachable(t *testing.T) {
	t.Parallel()
	l, err := net.Listen("tcp4", "127.0.0.2:0")
	if errors.Is(err, syscall.EADDRNOTAVAIL) {
		t.Skipf("host cannot bind loopback alias: %v", err)
	}
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("closing listener: %v", err)
	}
	refusedURL := "http://" + addr

	results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{
		{Name: "refused-http", Type: "http", URL: refusedURL},
		{Name: "refused-sse", Type: "sse", URL: refusedURL},
	})

	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2", len(results))
	}
	for _, got := range results {
		if got.Status != "unreachable" {
			t.Errorf("%s: Status = %q, want unreachable", got.Name, got.Status)
		}
		if got.Error == "" {
			t.Errorf("%s: Error = \"\", want a populated connection failure", got.Name)
		}
	}
}

// cfg.Headers must reach the server, mirroring transportForConfig's own
// header-injection behavior for http/sse (the shared
// agent/internal/mcphttp.ClientWithHeaders).
func TestProbe_HTTP_HeadersAttached(t *testing.T) {
	t.Parallel()
	var gotAuth string
	srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			next.ServeHTTP(w, r)
		})
	})

	results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{
		{Name: "authed", Type: "http", URL: srv.URL, Headers: map[string]string{"Authorization": "Bearer probe-token"}},
	})

	if len(results) != 1 || results[0].Status != "available" {
		t.Fatalf("results = %+v, want a single available row", results)
	}
	if gotAuth != "Bearer probe-token" {
		t.Errorf("server saw Authorization = %q, want the configured header injected", gotAuth)
	}
}

// A stdio command that resolves on PATH reads "available" (command-present),
// whether Type is spelled out ("stdio") or left at its zero value ("").
func TestProbe_Stdio_CommandOnPath_Available(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("true"); err != nil {
		t.Skipf("`true` not found on PATH: %v", err)
	}

	results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{
		{Name: "explicit-stdio", Type: "stdio", Command: "true"},
		{Name: "default-type", Type: "", Command: "true"},
	})

	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2", len(results))
	}
	for _, got := range results {
		if got.Transport != "stdio" {
			t.Errorf("%s: Transport = %q, want stdio", got.Name, got.Transport)
		}
		if got.Status != "available" {
			t.Errorf("%s: Status = %q, want available (Error=%q)", got.Name, got.Status, got.Error)
		}
		if got.Error != "" {
			t.Errorf("%s: Error = %q, want empty on success", got.Name, got.Error)
		}
	}
}

// A stdio command absent from PATH reads "missing", distinct from
// "unreachable" (reserved for http/sse handshake failures).
func TestProbe_Stdio_CommandMissing_Missing(t *testing.T) {
	t.Parallel()
	results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{
		{Name: "ghost", Type: "stdio", Command: "evener-mcpprobe-definitely-missing-cmd"},
	})

	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}
	got := results[0]
	if got.Status != "missing" {
		t.Errorf("Status = %q, want missing", got.Status)
	}
	if got.Error == "" {
		t.Error(`Error = "", want a populated LookPath failure`)
	}
}

// TestProbe_UnresolvableConfig_ErrorPopulated stands in for the plan's
// "a config whose ${VAR} is unset -> per-row Error populated" case.
//
// Probe's actual signature takes already-parsed []mcpconfig.ServerConfig:
// ${VAR} expansion happens upstream, in mcpconfig.serverJSONToConfig, before
// a ServerConfig exists at all. A config whose expansion fails never becomes
// a ServerConfig — it's dropped with a warning at the Discover/ParseServerMap
// layer — so there is no way for Probe itself to observe an unset-${VAR}
// error given its real signature; that class of error is entirely upstream
// of Probe.
//
// What genuinely can reach Probe, and genuinely can't be made sense of, is a
// ServerConfig with an empty required field for its own transport type. Both
// cases below exercise that: Probe populates a per-row Error (and a
// non-"available" Status) for the bad row without the whole call failing or
// the other rows being affected — the same spirit as the ${VAR} case, via a
// path that actually exists in Probe.
func TestProbe_UnresolvableConfig_ErrorPopulated(t *testing.T) {
	t.Parallel()
	results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{
		{Name: "no-command", Type: "stdio", Command: ""},
		{Name: "no-url", Type: "http", URL: ""},
	})

	if len(results) != 2 {
		t.Fatalf("len(results) = %d, want 2", len(results))
	}
	for _, got := range results {
		if got.Status == "available" {
			t.Errorf("%s: Status = available, want a failure status for an unresolvable config", got.Name)
		}
		if got.Error == "" {
			t.Errorf("%s: Error = \"\", want a populated error for an unresolvable config", got.Name)
		}
	}
}

// N http probes must enter the server concurrently: the handler holds each
// probe's first request behind an N-way barrier, so serial execution deadlocks
// until timeout and fails while parallel execution releases immediately.
func TestProbe_Parallel_BoundedByWallClock(t *testing.T) {
	t.Parallel()
	const n = 5
	var mu sync.Mutex
	seen := make(map[string]struct{}, n)
	allArrived := make(chan struct{})
	var allOnce sync.Once

	srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := r.Header.Get("X-Probe-Id")
			mu.Lock()
			_, already := seen[id]
			if !already {
				seen[id] = struct{}{}
				if len(seen) == n {
					allOnce.Do(func() { close(allArrived) })
				}
			}
			mu.Unlock()
			if !already {
				select {
				case <-allArrived:
				case <-r.Context().Done():
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	})

	configs := make([]mcpconfig.ServerConfig, n)
	for i := range configs {
		configs[i] = mcpconfig.ServerConfig{
			Name:    fmt.Sprintf("concurrent%d", i),
			Type:    "http",
			URL:     srv.URL,
			Headers: map[string]string{"X-Probe-Id": strconv.Itoa(i)},
		}
	}

	results := mcpprobe.Probe(context.Background(), configs)

	if len(results) != n {
		t.Fatalf("len(results) = %d, want %d", len(results), n)
	}
	for _, got := range results {
		if got.Status != "available" {
			t.Errorf("%s: Status = %q, want available (Error=%q)", got.Name, got.Status, got.Error)
		}
	}
}

func awaitProbeSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	timer := time.NewTimer(testwait.Budget(t))
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", what)
	}
}

// newSSEMCPTestServer starts a real MCP SDK server speaking legacy SSE over a
// loopback HTTP test server, behind wrap when supplied.
func newSSEMCPTestServer(t *testing.T, wrap func(http.Handler) http.Handler) *httptest.Server {
	t.Helper()
	server := mcpsdk.NewServer(&mcpsdk.Implementation{Name: "probe-test-server", Version: "v1"}, nil)
	var h http.Handler = mcpsdk.NewSSEHandler(func(*http.Request) *mcpsdk.Server {
		return server
	}, nil)
	if wrap != nil {
		h = wrap(h)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// newProbeMCPServer starts a real MCP SDK server for the named transport.
func newProbeMCPServer(t *testing.T, kind string, wrap func(http.Handler) http.Handler) *httptest.Server {
	t.Helper()
	switch kind {
	case "http":
		return newMCPTestServer(t, wrap)
	case "sse":
		return newSSEMCPTestServer(t, wrap)
	default:
		t.Fatalf("unknown test MCP transport %q", kind)
		return nil
	}
}

// probeOAuthRequest is one request seen by the local TLS OAuth test server.
type probeOAuthRequest struct {
	Method        string
	Path          string
	Authorization string
}

// probeOAuthServer is a local TLS OAuth metadata server whose routes are
// registered per test; every request is recorded.
type probeOAuthServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	routes   map[string]http.HandlerFunc
	requests []probeOAuthRequest
}

func newProbeOAuthServer(t *testing.T) *probeOAuthServer {
	t.Helper()
	s := &probeOAuthServer{routes: make(map[string]http.HandlerFunc)}
	s.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		s.mu.Lock()
		s.requests = append(s.requests, probeOAuthRequest{
			Method:        request.Method,
			Path:          request.URL.Path,
			Authorization: request.Header.Get("Authorization"),
		})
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

func (s *probeOAuthServer) url() string {
	return s.srv.URL
}

func (s *probeOAuthServer) client() *http.Client {
	return s.srv.Client()
}

func (s *probeOAuthServer) handle(path string, handler http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.routes[path] = handler
}

func (s *probeOAuthServer) snapshot() []probeOAuthRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]probeOAuthRequest(nil), s.requests...)
}

func (s *probeOAuthServer) serveMetadata(t *testing.T, endpoint string) {
	t.Helper()
	s.handle("/prm", func(w http.ResponseWriter, request *http.Request) {
		writeProbeJSON(t, w, map[string]any{
			"resource":              endpoint,
			"authorization_servers": []string{s.srv.URL},
			"scopes_supported":      []string{"files:read", "files:write"},
		})
	})
	s.handle("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, request *http.Request) {
		writeProbeJSON(t, w, map[string]any{
			"issuer":                           s.srv.URL,
			"authorization_endpoint":           s.srv.URL + "/authorize",
			"token_endpoint":                   s.srv.URL + "/token",
			"registration_endpoint":            s.srv.URL + "/register",
			"code_challenge_methods_supported": []string{"S256"},
		})
	})
}

func writeProbeJSON(t *testing.T, w http.ResponseWriter, value any) {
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

func newProbeOAuthAuth(t *testing.T, client *http.Client) (*mcpauth.Store, *mcpauth.Authenticator) {
	t.Helper()
	store, err := mcpauth.OpenStore(filepath.Join(t.TempDir(), "mcp-oauth"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	auth := mcpauth.NewAuthenticator(store, client)
	t.Cleanup(func() {
		_ = auth.WaitPendingRefreshes(context.Background())
	})
	return store, auth
}

func saveProbeOAuthToken(t *testing.T, store *mcpauth.Store, issuer, endpoint, accessToken, refreshToken string) {
	t.Helper()
	saveProbeOAuthTokenWithState(t, store, issuer, endpoint, accessToken, refreshToken, mcpauth.TokenStateOK)
}

func saveProbeOAuthTokenWithState(t *testing.T, store *mcpauth.Store, issuer, endpoint, accessToken, refreshToken string, state mcpauth.TokenState) {
	t.Helper()
	record := mcpauth.TokenRecord{
		Version:                 1,
		Issuer:                  issuer,
		Endpoint:                endpoint,
		Resource:                endpoint,
		TokenEndpoint:           issuer + "/token",
		TokenEndpointAuthMethod: "none",
		RevocationAuthMethod:    "none",
		ClientID:                "probe-client",
		ClientSource:            mcpauth.ClientSourceConfig,
		RedirectURI:             mcpauth.DefaultRedirectURI,
		RequestedScopes:         []string{"files:read"},
		GrantedScopes:           []string{"files:read"},
		SignInGeneration:        1,
		AccessToken:             accessToken,
		RefreshToken:            refreshToken,
		TokenType:               "Bearer",
		State:                   state,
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

func probeChallengeAuthorization(metadataURL, scopes string) string {
	return fmt.Sprintf("Bearer resource_metadata=%q, scope=%q", metadataURL, scopes)
}

func probeSingleServer(t *testing.T, ctx context.Context, cfg mcpconfig.ServerConfig, opts ...mcpprobe.ProbeOptions) mcpprobe.Result {
	t.Helper()
	results := mcpprobe.Probe(ctx, []mcpconfig.ServerConfig{cfg}, opts...)
	if len(results) != 1 {
		t.Fatalf("len(results) = %d, want 1", len(results))
	}
	return results[0]
}

func probeChallengeWrapper(status int, challenge string) func(http.Handler) http.Handler {
	return func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", challenge)
			w.WriteHeader(status)
		})
	}
}

func probeAuthRequiredWrapper(metadataURL, scopes string) func(http.Handler) http.Handler {
	return func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if request.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			body, _ := io.ReadAll(request.Body)
			if strings.Contains(string(body), `"notifications/cancelled"`) {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(metadataURL, scopes))
			w.WriteHeader(http.StatusUnauthorized)
		})
	}
}

type oauthProbeHarness struct {
	oauth    *probeOAuthServer
	srv      *httptest.Server
	endpoint string
	store    *mcpauth.Store
	auth     *mcpauth.Authenticator
	cfg      mcpconfig.ServerConfig
	opts     mcpprobe.ProbeOptions
}

func newOAuthProbeHarness(t *testing.T, name, kind string, oauth *probeOAuthServer, srv *httptest.Server, client *http.Client, serveMetadata bool) oauthProbeHarness {
	t.Helper()
	endpoint := mustCanonicalEndpoint(t, srv.URL)
	if serveMetadata {
		oauth.serveMetadata(t, endpoint)
	}
	store, auth := newProbeOAuthAuth(t, client)
	return oauthProbeHarness{
		oauth:    oauth,
		srv:      srv,
		endpoint: endpoint,
		store:    store,
		auth:     auth,
		cfg: mcpconfig.ServerConfig{
			Name:  name,
			Type:  kind,
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: "probe-client"},
		},
		opts: mcpprobe.ProbeOptions{Auth: auth, HTTPClient: client, Timeout: 5 * time.Second},
	}
}

func newChallengeOAuthHarness(t *testing.T, name, kind string, status int, challenge func(*probeOAuthServer) string, serveMetadata bool) oauthProbeHarness {
	t.Helper()
	oauth := newProbeOAuthServer(t)
	srv := newProbeMCPServer(t, kind, probeChallengeWrapper(status, challenge(oauth)))
	return newOAuthProbeHarness(t, name, kind, oauth, srv, oauth.client(), serveMetadata)
}

func (h oauthProbeHarness) probe(t *testing.T, ctx context.Context) mcpprobe.Result {
	t.Helper()
	return probeSingleServer(t, ctx, h.cfg, h.opts)
}

func requireProbeAvailable(t *testing.T, got mcpprobe.Result) {
	t.Helper()
	if got.Status != "available" || got.Error != "" {
		t.Fatalf("result = %+v, want available with no error", got)
	}
}

func requireProbeNeedsAuth(t *testing.T, got mcpprobe.Result, kind mcpauth.AuthErrorKind) {
	t.Helper()
	if got.Status != "needs_auth" || got.AuthErrorKind != kind {
		t.Fatalf("Status = %q AuthErrorKind = %q, want needs_auth/%q (Error=%q)", got.Status, got.AuthErrorKind, kind, got.Error)
	}
	if got.Error == "" {
		t.Fatal("Error is empty, want a sanitized auth error")
	}
}

func requireProbeUnreachable(t *testing.T, got mcpprobe.Result) {
	t.Helper()
	if got.Status != "unreachable" {
		t.Fatalf("Status = %q, want unreachable (Error=%q)", got.Status, got.Error)
	}
	if got.Error == "" {
		t.Fatal("Error is empty, want a populated failure")
	}
}

func requireNoProbeLeak(t *testing.T, message string, forbidden ...string) {
	t.Helper()
	for _, text := range forbidden {
		if strings.Contains(message, text) {
			t.Errorf("Error = %q leaks %q", message, text)
		}
	}
}

func requireNoProbeOAuthRequest(t *testing.T, oauth *probeOAuthServer, paths ...string) {
	t.Helper()
	for _, request := range oauth.snapshot() {
		if slices.Contains(paths, request.Path) {
			t.Errorf("probe made unexpected OAuth request %s %s", request.Method, request.Path)
		}
	}
}

func loadProbeChallenge(t *testing.T, store *mcpauth.Store, endpoint string) *mcpauth.ChallengeRecord {
	t.Helper()
	challenge, found, err := store.LoadChallenge(endpoint)
	if err != nil || !found {
		t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want persisted challenge metadata", challenge, found, err)
	}
	return challenge
}

func openProbeStorePair(t *testing.T, storeRoot string) (*mcpauth.Store, *mcpauth.Store) {
	t.Helper()
	store, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	holderStore, err := mcpauth.OpenStore(storeRoot)
	if err != nil {
		t.Fatalf("OpenStore holder: %v", err)
	}
	return store, holderStore
}

func runProbeCleanupCase(t *testing.T, useOAuth bool, token string) {
	t.Helper()
	var oauth *probeOAuthServer
	if useOAuth {
		oauth = newProbeOAuthServer(t)
	}
	var getCount, deleteCount atomic.Int32
	deleteStarted := make(chan struct{})
	deleteCanceled := make(chan struct{})
	release := make(chan struct{})
	var deleteStartOnce, deleteCancelOnce sync.Once
	t.Cleanup(func() { close(release) })
	srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			switch request.Method {
			case http.MethodGet:
				getCount.Add(1)
				select {
				case <-request.Context().Done():
					return
				case <-release:
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
			case http.MethodDelete:
				deleteCount.Add(1)
				deleteStartOnce.Do(func() { close(deleteStarted) })
				select {
				case <-request.Context().Done():
					deleteCancelOnce.Do(func() { close(deleteCanceled) })
				case <-release:
				}
				return
			}
			if request.Header.Get("Authorization") != "Bearer "+token {
				if oauth != nil {
					w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read files:write"))
				}
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, request)
		})
	})
	var (
		auth       *mcpauth.Authenticator
		httpClient *http.Client
		cfg        mcpconfig.ServerConfig
	)
	if useOAuth {
		endpoint := mustCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(t, endpoint)
		httpClient = oauth.client()
		var store *mcpauth.Store
		store, auth = newProbeOAuthAuth(t, httpClient)
		saveProbeOAuthToken(t, store, oauth.url(), endpoint, token, "probe-refresh-token")
		cfg = mcpconfig.ServerConfig{Name: "cleanup", Type: "http", URL: srv.URL, OAuth: &mcpauth.Config{ClientID: "probe-client"}}
	} else {
		_, auth = newProbeOAuthAuth(t, nil)
		cfg = mcpconfig.ServerConfig{Name: "static-cleanup", Type: "http", URL: srv.URL, Headers: map[string]string{"Authorization": "Bearer " + token}}
	}
	got := probeSingleServer(t, context.Background(), cfg, mcpprobe.ProbeOptions{
		Auth:       auth,
		HTTPClient: httpClient,
		Timeout:    300 * time.Millisecond,
	})
	requireProbeAvailable(t, got)
	if count := getCount.Load(); count != 0 {
		t.Errorf("streamable probe issued %d standalone GET requests, want 0", count)
	}
	awaitProbeSignal(t, deleteStarted, "delayed DELETE request started")
	awaitProbeSignal(t, deleteCanceled, "delayed DELETE canceled at probe timeout")
	if count := deleteCount.Load(); count == 0 {
		t.Error("session Close did not issue a DELETE request")
	}
}

// TestProbe_OAuthStatuses covers the probe's OAuth-aware path against real MCP
// SDK HTTP/SSE servers and a local TLS OAuth metadata server.
func TestProbe_OAuthStatuses(t *testing.T) {
	t.Parallel()

	t.Run("stored token is available", func(t *testing.T) {
		t.Parallel()
		for _, kind := range []string{"http", "sse"} {
			t.Run(kind, func(t *testing.T) {
				t.Parallel()
				const accessToken = "probe-stored-access-token"
				oauth := newProbeOAuthServer(t)
				var mu sync.Mutex
				var authHeaders []string
				srv := newProbeMCPServer(t, kind, func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
						mu.Lock()
						authHeaders = append(authHeaders, request.Header.Get("Authorization"))
						mu.Unlock()
						if request.Header.Get("Authorization") != "Bearer "+accessToken {
							w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read files:write"))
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
				oauth.serveMetadata(t, endpoint)
				store, auth := newProbeOAuthAuth(t, oauth.client())
				saveProbeOAuthToken(t, store, oauth.url(), endpoint, accessToken, "probe-refresh-token")

				cfg := mcpconfig.ServerConfig{
					Name:  "stored",
					Type:  kind,
					URL:   srv.URL,
					OAuth: &mcpauth.Config{ClientID: "probe-client"},
				}
				results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
					Auth:       auth,
					HTTPClient: oauth.client(),
					Timeout:    5 * time.Second,
				})
				if len(results) != 1 {
					t.Fatalf("len(results) = %d, want 1", len(results))
				}
				got := results[0]
				if got.Status != "available" || got.Error != "" {
					t.Fatalf("result = %+v, want available with no error", got)
				}
				mu.Lock()
				var sawBearer bool
				for _, header := range authHeaders {
					if header == "Bearer "+accessToken {
						sawBearer = true
					}
				}
				mu.Unlock()
				if !sawBearer {
					t.Fatal("MCP server never received the stored bearer token")
				}
				challenge, found, err := store.LoadChallenge(endpoint)
				if err != nil || !found {
					t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want persisted challenge metadata", challenge, found, err)
				}
				if challenge.ResourceMetadataURL != oauth.url()+"/prm" {
					t.Errorf("challenge ResourceMetadataURL = %q, want %q", challenge.ResourceMetadataURL, oauth.url()+"/prm")
				}
				if !slices.Equal(challenge.Scopes, []string{"files:read", "files:write"}) {
					t.Errorf("challenge Scopes = %v, want [files:read files:write]", challenge.Scopes)
				}
				for _, request := range oauth.snapshot() {
					switch request.Path {
					case "/authorize", "/register", "/token":
						t.Errorf("probe made unexpected OAuth request %s %s", request.Method, request.Path)
					}
				}
			})
		}
	})

	t.Run("missing token reports needs_auth and records challenge", func(t *testing.T) {
		t.Parallel()
		for _, kind := range []string{"http", "sse"} {
			t.Run(kind, func(t *testing.T) {
				t.Parallel()
				oauth := newProbeOAuthServer(t)
				srv := newProbeMCPServer(t, kind, func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
						w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer resource_metadata=%q, scope=%q, error=%q, error_description=%q", oauth.url()+"/prm", "files:read files:write", "invalid_token", "secret-raw-description-marker"))
						w.WriteHeader(http.StatusUnauthorized)
					})
				})
				endpoint, err := mcpauth.CanonicalEndpoint(srv.URL)
				if err != nil {
					t.Fatalf("CanonicalEndpoint: %v", err)
				}
				oauth.serveMetadata(t, endpoint)
				store, auth := newProbeOAuthAuth(t, oauth.client())
				cfg := mcpconfig.ServerConfig{
					Name:  "no-token",
					Type:  kind,
					URL:   srv.URL,
					OAuth: &mcpauth.Config{ClientID: "probe-client"},
				}

				results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
					Auth:       auth,
					HTTPClient: oauth.client(),
					Timeout:    5 * time.Second,
				})
				if len(results) != 1 {
					t.Fatalf("len(results) = %d, want 1", len(results))
				}
				got := results[0]
				if got.Status != "needs_auth" || got.AuthErrorKind != mcpauth.ErrKindNeedsAuth {
					t.Fatalf("Status = %q AuthErrorKind = %q, want needs_auth/%q (Error=%q)", got.Status, got.AuthErrorKind, mcpauth.ErrKindNeedsAuth, got.Error)
				}
				if got.Error == "" {
					t.Fatal("Error is empty, want a sanitized auth error")
				}
				if strings.Contains(got.Error, "secret-raw-description-marker") {
					t.Errorf("Error = %q leaks raw challenge description", got.Error)
				}

				challenge, found, err := store.LoadChallenge(endpoint)
				if err != nil {
					t.Fatalf("LoadChallenge: %v", err)
				}
				if !found {
					t.Fatal("no challenge record was written")
				}
				if challenge.Endpoint != endpoint {
					t.Errorf("challenge Endpoint = %q, want %q", challenge.Endpoint, endpoint)
				}
				if challenge.ResourceMetadataURL != oauth.url()+"/prm" {
					t.Errorf("challenge ResourceMetadataURL = %q, want %q", challenge.ResourceMetadataURL, oauth.url()+"/prm")
				}
				if !slices.Equal(challenge.Scopes, []string{"files:read", "files:write"}) {
					t.Errorf("challenge Scopes = %v, want the challenged scope set", challenge.Scopes)
				}
				if len(challenge.RequiredScopes) != 0 {
					t.Errorf("challenge RequiredScopes = %v, want empty for a plain 401", challenge.RequiredScopes)
				}
				if want := mcpauth.EndpointFingerprint(endpoint, cfg.OAuth); challenge.ConfigFingerprint != want {
					t.Errorf("challenge ConfigFingerprint = %q, want %q", challenge.ConfigFingerprint, want)
				}
				if challenge.ObservedAt.IsZero() {
					t.Error("challenge ObservedAt is zero")
				}
				for _, request := range oauth.snapshot() {
					switch request.Path {
					case "/authorize", "/register", "/token":
						t.Errorf("probe made unexpected OAuth request %s %s", request.Method, request.Path)
					}
				}
			})
		}

		t.Run("forbidden insufficient scope", func(t *testing.T) {
			t.Parallel()
			oauth := newProbeOAuthServer(t)
			srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
					w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer error=%q, scope=%q, resource_metadata=%q, error_description=%q", "insufficient_scope", "admin files:admin", oauth.url()+"/prm", "secret-raw-description-marker"))
					w.WriteHeader(http.StatusForbidden)
				})
			})
			endpoint, err := mcpauth.CanonicalEndpoint(srv.URL)
			if err != nil {
				t.Fatalf("CanonicalEndpoint: %v", err)
			}
			store, auth := newProbeOAuthAuth(t, oauth.client())
			cfg := mcpconfig.ServerConfig{
				Name:  "forbidden",
				Type:  "http",
				URL:   srv.URL,
				OAuth: &mcpauth.Config{ClientID: "probe-client"},
			}
			results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
				Auth:       auth,
				HTTPClient: oauth.client(),
				Timeout:    5 * time.Second,
			})
			if len(results) != 1 {
				t.Fatalf("len(results) = %d, want 1", len(results))
			}
			got := results[0]
			if got.Status != "needs_auth" || got.AuthErrorKind != mcpauth.ErrKindInsufficientScope {
				t.Fatalf("Status = %q AuthErrorKind = %q, want needs_auth/%q (Error=%q)", got.Status, got.AuthErrorKind, mcpauth.ErrKindInsufficientScope, got.Error)
			}
			if got.Error == "" {
				t.Fatal("Error is empty, want a sanitized auth error")
			}
			if strings.Contains(got.Error, "secret-raw-description-marker") {
				t.Errorf("Error = %q leaks raw challenge description", got.Error)
			}
			challenge, found, err := store.LoadChallenge(endpoint)
			if err != nil {
				t.Fatalf("LoadChallenge: %v", err)
			}
			if !found {
				t.Fatal("no challenge record was written for the 403 challenge")
			}
			if challenge.ResourceMetadataURL != oauth.url()+"/prm" {
				t.Errorf("challenge ResourceMetadataURL = %q, want %q", challenge.ResourceMetadataURL, oauth.url()+"/prm")
			}
			if !slices.Equal(challenge.RequiredScopes, []string{"admin", "files:admin"}) {
				t.Errorf("challenge RequiredScopes = %v, want the insufficient-scope set", challenge.RequiredScopes)
			}
			if len(oauth.snapshot()) != 0 {
				t.Errorf("OAuth server saw %v, want no requests for a cold insufficient-scope refusal", oauth.snapshot())
			}
		})

		t.Run("plain 403 is unreachable without discovery or needs_auth", func(t *testing.T) {
			t.Parallel()
			oauth := newProbeOAuthServer(t)
			var prmRequests atomic.Int32
			var endpoint string
			srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
					if request.URL.Path == "/.well-known/oauth-protected-resource" {
						prmRequests.Add(1)
						writeProbeJSON(t, w, map[string]any{
							"resource":              endpoint,
							"authorization_servers": []string{oauth.url()},
						})
						return
					}
					w.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(w, "forbidden")
				})
			})
			endpoint = mustCanonicalEndpoint(t, srv.URL)
			oauth.serveMetadata(t, endpoint)
			store, auth := newProbeOAuthAuth(t, oauth.client())
			cfg := mcpconfig.ServerConfig{
				Name:  "plain-403",
				Type:  "http",
				URL:   srv.URL,
				OAuth: &mcpauth.Config{ClientID: "probe-client"},
			}
			results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
				Auth:       auth,
				HTTPClient: oauth.client(),
				Timeout:    5 * time.Second,
			})
			if len(results) != 1 {
				t.Fatalf("len(results) = %d, want 1", len(results))
			}
			got := results[0]
			if got.Status != "unreachable" {
				t.Fatalf("Status = %q, want unreachable for plain 403 (Error=%q)", got.Status, got.Error)
			}
			if gotPRM := prmRequests.Load(); gotPRM != 0 {
				t.Errorf("well-known PRM received %d requests, want 0 for plain 403", gotPRM)
			}
			if len(oauth.snapshot()) != 0 {
				t.Errorf("OAuth server saw %v, want no discovery requests for plain 403", oauth.snapshot())
			}
			if _, found, err := store.LoadChallenge(endpoint); err != nil || found {
				t.Fatalf("LoadChallenge = found:%v err:%v, want no challenge record for plain 403", found, err)
			}
		})
	})

	t.Run("transient network failure is unreachable", func(t *testing.T) {
		t.Parallel()
		listener, err := net.Listen("tcp4", "127.0.0.2:0")
		if errors.Is(err, syscall.EADDRNOTAVAIL) {
			t.Skipf("host cannot bind loopback alias: %v", err)
		}
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		metadataHost := listener.Addr().String()
		if err := listener.Close(); err != nil {
			t.Fatalf("closing listener: %v", err)
		}
		metadataURL := "https://" + metadataHost + "/prm"

		srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer resource_metadata=%q", metadataURL))
				w.WriteHeader(http.StatusUnauthorized)
			})
		})
		store, auth := newProbeOAuthAuth(t, nil)
		cfg := mcpconfig.ServerConfig{Name: "transient", Type: "http", URL: srv.URL, OAuth: &mcpauth.Config{ClientID: "probe-client"}}
		results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
			Auth:    auth,
			Timeout: 5 * time.Second,
		})
		if len(results) != 1 {
			t.Fatalf("len(results) = %d, want 1", len(results))
		}
		got := results[0]
		if got.Status != "unreachable" {
			t.Fatalf("Status = %q, want unreachable (Error=%q)", got.Status, got.Error)
		}
		if got.Error == "" {
			t.Fatal("Error is empty, want a populated transient failure")
		}
		if _, found, err := store.LoadChallenge(mustCanonicalEndpoint(t, srv.URL)); err != nil || found {
			t.Fatalf("LoadChallenge = found:%v err:%v, want no challenge record for an unresolved discovery failure", found, err)
		}
	})

	t.Run("probe timeout during discovery is unreachable", func(t *testing.T) {
		t.Parallel()
		oauth := newProbeOAuthServer(t)
		started := make(chan struct{})
		canceled := make(chan struct{})
		release := make(chan struct{})
		var startOnce, cancelOnce sync.Once
		t.Cleanup(func() { close(release) })
		oauth.handle("/prm", func(w http.ResponseWriter, request *http.Request) {
			startOnce.Do(func() { close(started) })
			select {
			case <-request.Context().Done():
				cancelOnce.Do(func() { close(canceled) })
			case <-release:
			}
		})
		srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer resource_metadata=%q", oauth.url()+"/prm"))
				w.WriteHeader(http.StatusUnauthorized)
			})
		})
		_, auth := newProbeOAuthAuth(t, oauth.client())
		cfg := mcpconfig.ServerConfig{Name: "discovery-timeout", Type: "http", URL: srv.URL, OAuth: &mcpauth.Config{ClientID: "probe-client"}}
		timeout := 250 * time.Millisecond
		results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
			Auth:       auth,
			HTTPClient: oauth.client(),
			Timeout:    timeout,
		})
		if len(results) != 1 {
			t.Fatalf("len(results) = %d, want 1", len(results))
		}
		got := results[0]
		if got.Status != "unreachable" {
			t.Fatalf("Status = %q, want unreachable (Error=%q)", got.Status, got.Error)
		}
		if got.Error == "" {
			t.Fatal("Error is empty, want a populated timeout failure")
		}
		awaitProbeSignal(t, started, "discovery metadata request started")
		awaitProbeSignal(t, canceled, "discovery metadata request canceled")
		for _, request := range oauth.snapshot() {
			switch request.Path {
			case "/authorize", "/register", "/token":
				t.Errorf("probe made unexpected OAuth request %s %s", request.Method, request.Path)
			}
		}
	})

	t.Run("dispatched refresh timeout before probe timeout settles reauth_required and reports needs_auth", func(t *testing.T) {
		t.Parallel()
		const (
			accessToken  = "probe-stale-access-token"
			refreshToken = "probe-secret-refresh-token"
		)
		oauth := newProbeOAuthServer(t)
		srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.Method == http.MethodDelete {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				body, _ := io.ReadAll(request.Body)
				if strings.Contains(string(body), `"notifications/cancelled"`) {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read files:write"))
				w.WriteHeader(http.StatusUnauthorized)
			})
		})
		endpoint := mustCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(t, endpoint)
		tokenStarted := make(chan struct{})
		tokenCanceled := make(chan struct{})
		release := make(chan struct{})
		var startOnce, cancelOnce sync.Once
		t.Cleanup(func() { close(release) })
		oauth.handle("/token", func(w http.ResponseWriter, request *http.Request) {
			startOnce.Do(func() { close(tokenStarted) })
			_, _ = io.Copy(io.Discard, request.Body)
			select {
			case <-request.Context().Done():
				cancelOnce.Do(func() { close(tokenCanceled) })
			case <-release:
			}
		})
		store, auth := newProbeOAuthAuth(t, oauth.client())
		saveProbeOAuthToken(t, store, oauth.url(), endpoint, accessToken, refreshToken)
		refreshTimeout := 150 * time.Millisecond
		auth.Manager = mcpauth.NewTokenManager(store, mcpauth.ManagerOptions{
			HTTPClient:     oauth.client(),
			RefreshTimeout: refreshTimeout,
		})
		cfg := mcpconfig.ServerConfig{Name: "refresh-timeout", Type: "http", URL: srv.URL, OAuth: &mcpauth.Config{ClientID: "probe-client"}}
		timeout := 500 * time.Millisecond
		results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
			Auth:       auth,
			HTTPClient: oauth.client(),
			Timeout:    timeout,
		})
		if len(results) != 1 {
			t.Fatalf("len(results) = %d, want 1", len(results))
		}
		got := results[0]
		if got.Status != "needs_auth" || got.AuthErrorKind != mcpauth.ErrKindReauthRequired {
			t.Fatalf("Status = %q AuthErrorKind = %q, want needs_auth/%q (Error=%q)", got.Status, got.AuthErrorKind, mcpauth.ErrKindReauthRequired, got.Error)
		}
		stored, found, loadErr := store.LoadToken(oauth.url(), endpoint)
		if loadErr != nil || !found || stored.State != mcpauth.TokenStateReauthRequired {
			t.Fatalf("stored token = (%+v, found=%v, err=%v), want reauth_required", stored, found, loadErr)
		}
		ch, chFound, chErr := store.LoadChallenge(endpoint)
		if chErr != nil || !chFound || ch.ResourceMetadataURL != oauth.url()+"/prm" {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want recorded challenge", ch, chFound, chErr)
		}
		if got.Error == "" {
			t.Fatal("Error is empty, want a populated timeout failure")
		}
		for _, secret := range []string{accessToken, refreshToken} {
			if strings.Contains(got.Error, secret) {
				t.Errorf("Error = %q leaks a credential", got.Error)
			}
		}
		awaitProbeSignal(t, tokenStarted, "refresh token request started")
		awaitProbeSignal(t, tokenCanceled, "refresh token request canceled")
		for _, request := range oauth.snapshot() {
			switch request.Path {
			case "/authorize", "/register":
				t.Errorf("probe made unexpected interactive OAuth request %s %s", request.Method, request.Path)
			}
		}
	})

	t.Run("probe timeout before refresh timeout is unreachable", func(t *testing.T) {
		t.Parallel()
		const (
			accessToken  = "probe-stale-access-token"
			refreshToken = "probe-secret-refresh-token"
		)
		oauth := newProbeOAuthServer(t)
		srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.Method == http.MethodDelete {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				body, _ := io.ReadAll(request.Body)
				if strings.Contains(string(body), `"notifications/cancelled"`) {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read files:write"))
				w.WriteHeader(http.StatusUnauthorized)
			})
		})
		endpoint := mustCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(t, endpoint)
		tokenStarted := make(chan struct{})
		var tokenCanceled atomic.Bool
		release := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		releaseToken := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseToken)
		oauth.handle("/token", func(w http.ResponseWriter, request *http.Request) {
			startOnce.Do(func() { close(tokenStarted) })
			_, _ = io.Copy(io.Discard, request.Body)
			select {
			case <-release:
			case <-request.Context().Done():
				tokenCanceled.Store(true)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		})
		store, auth := newProbeOAuthAuth(t, oauth.client())
		saveProbeOAuthToken(t, store, oauth.url(), endpoint, accessToken, refreshToken)
		auth.Manager = mcpauth.NewTokenManager(store, mcpauth.ManagerOptions{
			HTTPClient:     oauth.client(),
			RefreshTimeout: 5 * time.Second,
		})
		cfg := mcpconfig.ServerConfig{Name: "connect-timeout", Type: "http", URL: srv.URL, OAuth: &mcpauth.Config{ClientID: "probe-client"}}
		probeCtx, cancelProbe := context.WithCancel(context.Background())
		defer cancelProbe()
		resultsCh := make(chan []mcpprobe.Result, 1)
		go func() {
			resultsCh <- mcpprobe.Probe(probeCtx, []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
				Auth:       auth,
				HTTPClient: oauth.client(),
				Timeout:    5 * time.Second,
			})
		}()
		awaitProbeSignal(t, tokenStarted, "dispatched /token request started")
		cancelProbe()
		results := <-resultsCh
		if len(results) != 1 {
			t.Fatalf("len(results) = %d, want 1", len(results))
		}
		got := results[0]
		if got.Status != "unreachable" {
			t.Fatalf("Status = %q, want unreachable (Error=%q)", got.Status, got.Error)
		}
		if got.Error == "" {
			t.Fatal("Error is empty, want a populated timeout failure")
		}
		for _, secret := range []string{accessToken, refreshToken} {
			if strings.Contains(got.Error, secret) {
				t.Errorf("Error = %q leaks a credential", got.Error)
			}
		}
		if tokenCanceled.Load() {
			t.Fatal("probe cancellation canceled dispatched /token request before refresh timeout")
		}
		releaseToken()
		if err := auth.WaitPendingRefreshes(context.Background()); err != nil {
			t.Fatalf("WaitPendingRefreshes: %v", err)
		}
		testwait.Until(t, "abandoned refresh marks credential reauth required", func() bool {
			record, found, err := store.LoadToken(oauth.url(), endpoint)
			return err == nil && found && record.State == mcpauth.TokenStateReauthRequired
		})
		testwait.Until(t, "abandoned connect records challenge", func() bool {
			_, found, err := store.LoadChallenge(endpoint)
			return err == nil && found
		})
	})

	for _, cleanupCase := range []struct {
		name     string
		useOAuth bool
		token    string
	}{
		{name: "streamable cleanup disables standalone GET and bounds delayed DELETE", useOAuth: true, token: "probe-cleanup-access-token"},
		{name: "static-header cleanup disables standalone GET and bounds delayed DELETE", useOAuth: false, token: "static-cleanup-token"},
	} {
		t.Run(cleanupCase.name, func(t *testing.T) {
			t.Parallel()
			var oauth *probeOAuthServer
			if cleanupCase.useOAuth {
				oauth = newProbeOAuthServer(t)
			}
			var getCount, deleteCount atomic.Int32
			deleteStarted := make(chan struct{})
			deleteCanceled := make(chan struct{})
			release := make(chan struct{})
			var deleteStartOnce, deleteCancelOnce sync.Once
			t.Cleanup(func() { close(release) })
			srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
					switch request.Method {
					case http.MethodGet:
						getCount.Add(1)
						select {
						case <-request.Context().Done():
							return
						case <-release:
							w.WriteHeader(http.StatusMethodNotAllowed)
							return
						}
					case http.MethodDelete:
						deleteCount.Add(1)
						deleteStartOnce.Do(func() { close(deleteStarted) })
						select {
						case <-request.Context().Done():
							deleteCancelOnce.Do(func() { close(deleteCanceled) })
						case <-release:
						}
						return
					}
					if request.Header.Get("Authorization") != "Bearer "+cleanupCase.token {
						if oauth != nil {
							w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read files:write"))
						}
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					next.ServeHTTP(w, request)
				})
			})
			var (
				auth       *mcpauth.Authenticator
				httpClient *http.Client
				cfg        mcpconfig.ServerConfig
			)
			if cleanupCase.useOAuth {
				endpoint := mustCanonicalEndpoint(t, srv.URL)
				oauth.serveMetadata(t, endpoint)
				httpClient = oauth.client()
				var store *mcpauth.Store
				store, auth = newProbeOAuthAuth(t, httpClient)
				saveProbeOAuthToken(t, store, oauth.url(), endpoint, cleanupCase.token, "probe-refresh-token")
				cfg = mcpconfig.ServerConfig{Name: "cleanup", Type: "http", URL: srv.URL, OAuth: &mcpauth.Config{ClientID: "probe-client"}}
			} else {
				_, auth = newProbeOAuthAuth(t, nil)
				cfg = mcpconfig.ServerConfig{Name: "static-cleanup", Type: "http", URL: srv.URL, Headers: map[string]string{"Authorization": "Bearer " + cleanupCase.token}}
			}
			results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
				Auth:       auth,
				HTTPClient: httpClient,
				Timeout:    300 * time.Millisecond,
			})
			if len(results) != 1 {
				t.Fatalf("len(results) = %d, want 1", len(results))
			}
			if got := results[0]; got.Status != "available" || got.Error != "" {
				t.Fatalf("result = %+v, want available with no error", got)
			}
			if count := getCount.Load(); count != 0 {
				t.Errorf("streamable probe issued %d standalone GET requests, want 0", count)
			}
			awaitProbeSignal(t, deleteStarted, "delayed DELETE request started")
			awaitProbeSignal(t, deleteCanceled, "delayed DELETE canceled at probe timeout")
			if count := deleteCount.Load(); count == 0 {
				t.Error("session Close did not issue a DELETE request")
			}
		})
	}

	t.Run("eligible server requires authenticator when options are supplied", func(t *testing.T) {
		t.Parallel()
		srv := newMCPTestServer(t, nil)
		cfg := mcpconfig.ServerConfig{Name: "eligible", Type: "http", URL: srv.URL}
		if transport, err := mcphttp.BuildServerTransport(cfg, mcphttp.TransportOptions{}); transport != nil {
			t.Errorf("BuildServerTransport returned transport %T, want configuration error", transport)
		} else if authErr, ok := errors.AsType[*mcpauth.AuthError](err); !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
			t.Errorf("BuildServerTransport error = %v, want *mcpauth.AuthError configuration", err)
		}
		results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{
			cfg,
		}, mcpprobe.ProbeOptions{Timeout: time.Second})
		if len(results) != 1 {
			t.Fatalf("len(results) = %d, want 1", len(results))
		}
		got := results[0]
		if got.Status != "unreachable" {
			t.Fatalf("Status = %q, want unreachable for a configuration error (Error=%q)", got.Status, got.Error)
		}
		if got.Error == "" {
			t.Fatal("Error is empty, want the typed configuration error text")
		}
	})

	t.Run("static-header server works with options", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var seenAuthorization string
		srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				mu.Lock()
				if seenAuthorization == "" {
					seenAuthorization = request.Header.Get("Authorization")
				}
				mu.Unlock()
				next.ServeHTTP(w, request)
			})
		})
		_, auth := newProbeOAuthAuth(t, nil)
		results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{{
			Name:    "static",
			Type:    "http",
			URL:     srv.URL,
			Headers: map[string]string{"Authorization": "Bearer static-probe-token"},
		}}, mcpprobe.ProbeOptions{Auth: auth, Timeout: 5 * time.Second})
		if len(results) != 1 || results[0].Status != "available" || results[0].Error != "" {
			t.Fatalf("results = %+v, want one available row", results)
		}
		mu.Lock()
		got := seenAuthorization
		mu.Unlock()
		if got != "Bearer static-probe-token" {
			t.Errorf("server saw Authorization = %q, want configured static header", got)
		}
	})

	t.Run("auth HTTP client CA is used when probe HTTP client is nil", func(t *testing.T) {
		t.Parallel()
		const accessToken = "probe-tls-access-token"
		oauth := newProbeOAuthServer(t)
		var mu sync.Mutex
		var sawBearer bool
		srv := newProbeMCPTLSServer(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.Header.Get("Authorization") == "Bearer "+accessToken {
					mu.Lock()
					sawBearer = true
					mu.Unlock()
					next.ServeHTTP(w, request)
					return
				}
				w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read files:write"))
				w.WriteHeader(http.StatusUnauthorized)
			})
		})
		endpoint := mustCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(t, endpoint)
		authClient := newProbeTLSClient(t, oauth.srv, srv)
		authClient.Timeout = 5 * time.Second
		store, auth := newProbeOAuthAuth(t, authClient)
		saveProbeOAuthToken(t, store, oauth.url(), endpoint, accessToken, "probe-refresh-token")
		cfg := mcpconfig.ServerConfig{
			Name:  "tls-auth-client",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: "probe-client"},
		}
		results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
			Auth:    auth,
			Timeout: 5 * time.Second,
		})
		if len(results) != 1 {
			t.Fatalf("len(results) = %d, want 1", len(results))
		}
		got := results[0]
		if got.Status != "available" || got.Error != "" {
			t.Fatalf("result = %+v, want available with no error", got)
		}
		mu.Lock()
		seen := sawBearer
		mu.Unlock()
		if !seen {
			t.Fatal("TLS MCP server never received the stored bearer token")
		}
	})

	t.Run("reauth required refresh refusal is needs_auth", func(t *testing.T) {
		t.Parallel()
		const (
			accessToken  = "probe-stale-access-token"
			refreshToken = "probe-secret-refresh-token"
		)
		oauth := newProbeOAuthServer(t)
		srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read files:write"))
				w.WriteHeader(http.StatusUnauthorized)
			})
		})
		endpoint := mustCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(t, endpoint)
		oauth.handle("/token", func(w http.ResponseWriter, request *http.Request) {
			_, _ = io.Copy(io.Discard, request.Body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		})
		store, auth := newProbeOAuthAuth(t, oauth.client())
		saveProbeOAuthToken(t, store, oauth.url(), endpoint, accessToken, refreshToken)
		cfg := mcpconfig.ServerConfig{
			Name:  "reauth-refusal",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: "probe-client"},
		}
		results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
			Auth:       auth,
			HTTPClient: oauth.client(),
			Timeout:    5 * time.Second,
		})
		if len(results) != 1 {
			t.Fatalf("len(results) = %d, want 1", len(results))
		}
		got := results[0]
		if got.Status != "needs_auth" || got.AuthErrorKind != mcpauth.ErrKindReauthRequired {
			t.Fatalf("Status = %q AuthErrorKind = %q, want needs_auth/%q (Error=%q)", got.Status, got.AuthErrorKind, mcpauth.ErrKindReauthRequired, got.Error)
		}
		if got.Error == "" {
			t.Fatal("Error is empty, want a sanitized auth error")
		}
		for _, secret := range []string{accessToken, refreshToken} {
			if strings.Contains(got.Error, secret) {
				t.Errorf("Error = %q leaks a credential", got.Error)
			}
		}
	})

	t.Run("discovery configuration failure is unreachable", func(t *testing.T) {
		t.Parallel()
		oauth := newProbeOAuthServer(t)
		oauth.handle("/prm", func(w http.ResponseWriter, request *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"resource":`))
		})
		srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer resource_metadata=%q", oauth.url()+"/prm"))
				w.WriteHeader(http.StatusUnauthorized)
			})
		})
		_, auth := newProbeOAuthAuth(t, oauth.client())
		cfg := mcpconfig.ServerConfig{
			Name:  "bad-metadata",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: "probe-client"},
		}
		results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
			Auth:       auth,
			HTTPClient: oauth.client(),
			Timeout:    5 * time.Second,
		})
		if len(results) != 1 {
			t.Fatalf("len(results) = %d, want 1", len(results))
		}
		got := results[0]
		if got.Status != "unreachable" {
			t.Fatalf("Status = %q, want unreachable for malformed metadata (Error=%q)", got.Status, got.Error)
		}
		if got.Error == "" {
			t.Fatal("Error is empty, want a populated configuration failure")
		}
	})

	t.Run("canceled context is unreachable", func(t *testing.T) {
		t.Parallel()
		srv := newMCPTestServer(t, nil)
		_, auth := newProbeOAuthAuth(t, nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		cfg := mcpconfig.ServerConfig{
			Name:  "canceled",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: "probe-client"},
		}
		results := mcpprobe.Probe(ctx, []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
			Auth:    auth,
			Timeout: time.Second,
		})
		if len(results) != 1 {
			t.Fatalf("len(results) = %d, want 1", len(results))
		}
		got := results[0]
		if got.Status != "unreachable" {
			t.Fatalf("Status = %q, want unreachable for a canceled probe (Error=%q)", got.Status, got.Error)
		}
		if got.Error == "" {
			t.Fatal("Error is empty, want a populated cancellation failure")
		}
	})
}

type authErrorRoundTripper struct {
	err error
}

func (t authErrorRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, t.err
}

func TestProbe_AuthErrorKinds(t *testing.T) {
	t.Parallel()
	const rawMarker = "raw-secret-cause-marker"
	wrapped := func(kind mcpauth.AuthErrorKind, cause error) error {
		return fmt.Errorf("transport wrapper %s: %w", rawMarker, &mcpauth.AuthError{
			Kind:    kind,
			Message: "sanitized diagnostic",
			Err:     cause,
		})
	}
	cases := []struct {
		name       string
		err        error
		wantStatus string
		wantKind   mcpauth.AuthErrorKind
	}{
		{name: "needs_auth", err: wrapped(mcpauth.ErrKindNeedsAuth, errors.New(rawMarker)), wantStatus: "needs_auth", wantKind: mcpauth.ErrKindNeedsAuth},
		{name: "reauth_required", err: wrapped(mcpauth.ErrKindReauthRequired, errors.New(rawMarker)), wantStatus: "needs_auth", wantKind: mcpauth.ErrKindReauthRequired},
		{name: "insufficient_scope", err: wrapped(mcpauth.ErrKindInsufficientScope, errors.New(rawMarker)), wantStatus: "needs_auth", wantKind: mcpauth.ErrKindInsufficientScope},
		{name: "client_required", err: wrapped(mcpauth.ErrKindClientRequired, errors.New(rawMarker)), wantStatus: "needs_auth", wantKind: mcpauth.ErrKindClientRequired},
		{name: "transient", err: wrapped(mcpauth.ErrKindTransient, errors.New(rawMarker)), wantStatus: "unreachable", wantKind: mcpauth.ErrKindTransient},
		{name: "configuration", err: wrapped(mcpauth.ErrKindConfiguration, errors.New(rawMarker)), wantStatus: "unreachable", wantKind: mcpauth.ErrKindConfiguration},
		{name: "endpoint_moved", err: wrapped(mcpauth.ErrKindEndpointMoved, errors.New(rawMarker)), wantStatus: "unreachable", wantKind: mcpauth.ErrKindEndpointMoved},
		{name: "flow_expired", err: wrapped(mcpauth.ErrKindFlowExpired, errors.New(rawMarker)), wantStatus: "unreachable", wantKind: mcpauth.ErrKindFlowExpired},
		{name: "needs_auth with canceled context", err: wrapped(mcpauth.ErrKindNeedsAuth, context.Canceled), wantStatus: "needs_auth", wantKind: mcpauth.ErrKindNeedsAuth},
		{name: "reauth_required with deadline exceeded", err: wrapped(mcpauth.ErrKindReauthRequired, context.DeadlineExceeded), wantStatus: "needs_auth", wantKind: mcpauth.ErrKindReauthRequired},
		{name: "transient with canceled context", err: wrapped(mcpauth.ErrKindTransient, context.Canceled), wantStatus: "unreachable", wantKind: mcpauth.ErrKindTransient},
		{name: "transient with deadline exceeded", err: wrapped(mcpauth.ErrKindTransient, context.DeadlineExceeded), wantStatus: "unreachable", wantKind: mcpauth.ErrKindTransient},
		{
			name: "joined needs_auth and configuration prefers configuration",
			err: errors.Join(
				&mcpauth.AuthError{Kind: mcpauth.ErrKindNeedsAuth, Issuer: "https://as.example.test", Message: "needs auth"},
				&mcpauth.AuthError{Kind: mcpauth.ErrKindConfiguration, Message: "unsafe store", Err: errors.New(rawMarker)},
			),
			wantStatus: "unreachable",
			wantKind:   mcpauth.ErrKindConfiguration,
		},
		{
			name: "joined insufficient_scope and configuration prefers configuration",
			err: errors.Join(
				&mcpauth.AuthError{Kind: mcpauth.ErrKindInsufficientScope, Issuer: "https://as.example.test", Scopes: []string{"files:write"}, Message: "need scope"},
				&mcpauth.AuthError{Kind: mcpauth.ErrKindConfiguration, Message: "unsafe store", Err: errors.New(rawMarker)},
			),
			wantStatus: "unreachable",
			wantKind:   mcpauth.ErrKindConfiguration,
		},
		{
			name: "joined needs_auth and transient preserves needs_auth",
			err: errors.Join(
				&mcpauth.AuthError{Kind: mcpauth.ErrKindNeedsAuth, Issuer: "https://as.example.test", Message: "needs auth"},
				&mcpauth.AuthError{Kind: mcpauth.ErrKindTransient, Message: "lock timeout", Err: context.DeadlineExceeded},
			),
			wantStatus: "needs_auth",
			wantKind:   mcpauth.ErrKindNeedsAuth,
		},
		{
			name: "joined insufficient_scope and transient preserves insufficient_scope",
			err: errors.Join(
				&mcpauth.AuthError{Kind: mcpauth.ErrKindInsufficientScope, Issuer: "https://as.example.test", Scopes: []string{"files:write"}, Message: "need scope"},
				&mcpauth.AuthError{Kind: mcpauth.ErrKindTransient, Message: "lock timeout", Err: context.DeadlineExceeded},
			),
			wantStatus: "needs_auth",
			wantKind:   mcpauth.ErrKindInsufficientScope,
		},
		{
			name: "reauth_required wrapping configuration cause stays needs_auth",
			err: &mcpauth.AuthError{
				Kind:    mcpauth.ErrKindReauthRequired,
				Issuer:  "https://as.example.test",
				Message: "refresh failed",
				Err:     &mcpauth.AuthError{Kind: mcpauth.ErrKindConfiguration, Message: "nested cause", Err: errors.New(rawMarker)},
			},
			wantStatus: "needs_auth",
			wantKind:   mcpauth.ErrKindReauthRequired,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, auth := newProbeOAuthAuth(t, nil)
			cfg := mcpconfig.ServerConfig{
				Name:  "classification",
				Type:  "http",
				URL:   "https://mcp.example.test/mcp",
				OAuth: &mcpauth.Config{ClientID: "probe-client"},
			}
			client := &http.Client{Transport: authErrorRoundTripper{err: tc.err}}
			results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
				Auth:       auth,
				HTTPClient: client,
				Timeout:    time.Second,
			})
			if len(results) != 1 {
				t.Fatalf("len(results) = %d, want 1", len(results))
			}
			got := results[0]
			if got.Status != tc.wantStatus {
				t.Fatalf("Status = %q, want %q (Error=%q)", got.Status, tc.wantStatus, got.Error)
			}
			if got.AuthErrorKind != tc.wantKind {
				t.Fatalf("AuthErrorKind = %q, want %q (Error=%q)", got.AuthErrorKind, tc.wantKind, got.Error)
			}
			if got.Error == "" {
				t.Fatal("Error is empty, want sanitized auth error text")
			}
			if strings.Contains(got.Error, rawMarker) {
				t.Errorf("Error = %q leaks raw wrapped error text", got.Error)
			}
		})
	}
}

func mustCanonicalEndpoint(t *testing.T, raw string) string {
	t.Helper()
	endpoint, err := mcpauth.CanonicalEndpoint(raw)
	if err != nil {
		t.Fatalf("CanonicalEndpoint(%q): %v", raw, err)
	}
	return endpoint
}

func TestProbe_OAuthRefreshPending(t *testing.T) {
	t.Parallel()

	t.Run("crashed refresh_pending transitions to reauth_required and reports needs_auth", func(t *testing.T) {
		t.Parallel()
		oauth := newProbeOAuthServer(t)
		srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			})
		})
		endpoint := mustCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(t, endpoint)
		store, auth := newProbeOAuthAuth(t, oauth.client())
		saveProbeOAuthTokenWithState(t, store, oauth.url(), endpoint, "stale-token", "stale-refresh", mcpauth.TokenStateRefreshPending)

		cfg := mcpconfig.ServerConfig{Name: "crashed-pending", Type: "http", URL: srv.URL, OAuth: &mcpauth.Config{ClientID: "probe-client"}}
		results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
			Auth:       auth,
			HTTPClient: oauth.client(),
			Timeout:    2 * time.Second,
		})
		if len(results) != 1 || results[0].Status != "needs_auth" {
			t.Fatalf("results = %+v, want one needs_auth result", results)
		}
		stored, found, err := store.LoadToken(oauth.url(), endpoint)
		if err != nil || !found || stored.State != mcpauth.TokenStateReauthRequired {
			t.Fatalf("stored token = (%+v, found=%v, err=%v), want reauth_required", stored, found, err)
		}
	})

	t.Run("active refresh_pending waits for lock and succeeds with rotated token", func(t *testing.T) {
		t.Parallel()
		const rotatedToken = "probe-rotated-access-token"
		oauth := newProbeOAuthServer(t)
		challengeSeen := make(chan struct{})
		var challengeOnce sync.Once
		srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if request.Header.Get("Authorization") != "Bearer "+rotatedToken {
					challengeOnce.Do(func() { close(challengeSeen) })
					w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read"))
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, request)
			})
		})
		endpoint := mustCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(t, endpoint)
		storeRoot := filepath.Join(t.TempDir(), "mcp-oauth")
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		holderStore, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore holder: %v", err)
		}
		saveProbeOAuthTokenWithState(t, holderStore, oauth.url(), endpoint, "old-token", "old-refresh", mcpauth.TokenStateRefreshPending)
		holderLock, err := holderStore.AcquireTokenLock(context.Background(), oauth.url(), endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		defer holderLock.Unlock()
		pending, found, err := holderLock.Load()
		if err != nil || !found {
			t.Fatalf("Load = (%+v, %v, %v)", pending, found, err)
		}

		auth := mcpauth.NewAuthenticator(store, oauth.client())
		cfg := mcpconfig.ServerConfig{Name: "active-pending", Type: "http", URL: srv.URL, OAuth: &mcpauth.Config{ClientID: "probe-client"}}
		resultsCh := make(chan []mcpprobe.Result, 1)
		go func() {
			resultsCh <- mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
				Auth:       auth,
				HTTPClient: oauth.client(),
				Timeout:    3 * time.Second,
			})
		}()
		<-challengeSeen
		pending.AccessToken = rotatedToken
		pending.State = mcpauth.TokenStateOK
		if err := holderLock.Save(pending); err != nil {
			t.Fatalf("Save rotated token: %v", err)
		}
		holderLock.Unlock()

		results := <-resultsCh
		if len(results) != 1 || results[0].Status != "available" || results[0].Error != "" {
			t.Fatalf("results = %+v, want one available result", results)
		}
	})

	t.Run("active refresh_pending lock held past probe timeout reports unreachable without clobbering state", func(t *testing.T) {
		t.Parallel()
		oauth := newProbeOAuthServer(t)
		var probeReturned atomic.Bool
		var postReturnRequests atomic.Int32
		var totalRequests atomic.Int32
		storeRoot := filepath.Join(t.TempDir(), "mcp-oauth")
		t.Cleanup(func() {
			if got := postReturnRequests.Load(); got != 0 {
				t.Errorf("server received %d requests after Probe returned, want 0 (total=%d)", got, totalRequests.Load())
			}
			if got := totalRequests.Load(); got != 1 {
				t.Errorf("server received %d total requests, want 1 (only initial initialize)", got)
			}
			if _, statErr := os.Stat(storeRoot); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("storeRoot %s recreated after RemoveAll (err=%v)", storeRoot, statErr)
			}
		})
		srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				totalRequests.Add(1)
				if probeReturned.Load() {
					postReturnRequests.Add(1)
				}
				w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			})
		})
		endpoint := mustCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(t, endpoint)
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		holderStore, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore holder: %v", err)
		}
		saveProbeOAuthTokenWithState(t, holderStore, oauth.url(), endpoint, "old-token", "old-refresh", mcpauth.TokenStateRefreshPending)
		holderLock, err := holderStore.AcquireTokenLock(context.Background(), oauth.url(), endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		defer holderLock.Unlock()

		auth := mcpauth.NewAuthenticator(store, oauth.client())
		cfg := mcpconfig.ServerConfig{Name: "held-pending", Type: "http", URL: srv.URL, OAuth: &mcpauth.Config{ClientID: "probe-client"}}
		results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
			Auth:       auth,
			HTTPClient: oauth.client(),
			Timeout:    150 * time.Millisecond,
		})
		probeReturned.Store(true)
		if len(results) != 1 || results[0].Status != "unreachable" {
			t.Fatalf("results = %+v, want unreachable when refresh lock is held past timeout", results)
		}
		// Release the lock immediately after Probe returns (mirroring defer
		// holderLock.Unlock before TempDir cleanup) and verify no abandoned
		// connect/cleanup goroutine hits the server or writes to the store.
		holderLock.Unlock()
		stored, found, err := holderStore.LoadToken(oauth.url(), endpoint)
		if err != nil || !found || stored.State != mcpauth.TokenStateRefreshPending {
			t.Fatalf("stored token = (%+v, found=%v, err=%v), want still refresh_pending", stored, found, err)
		}
		if _, challengeFound, chErr := holderStore.LoadChallenge(endpoint); chErr != nil || challengeFound {
			t.Fatalf("LoadChallenge = (found=%v, err=%v), want no challenge record after timed-out lock wait", challengeFound, chErr)
		}
		if got := postReturnRequests.Load(); got != 0 {
			t.Fatalf("server received %d requests after Probe returned, want 0", got)
		}
		if err := os.RemoveAll(storeRoot); err != nil {
			t.Fatalf("RemoveAll(storeRoot) immediately after Probe returned: %v", err)
		}
	})

	t.Run("probe timeout during dispatched refresh returns unreachable without canceling rotation", func(t *testing.T) {
		t.Parallel()
		const (
			accessToken    = "probe-exchange-stale-access"
			refreshToken   = "probe-exchange-stale-refresh"
			rotatedAccess  = "probe-exchange-rotated-access"
			rotatedRefresh = "probe-exchange-rotated-refresh"
		)
		storeRoot := filepath.Join(t.TempDir(), "mcp-oauth")
		var probeReturned atomic.Bool
		var postReturnMCPRequests atomic.Int32
		var tokenReqCanceled atomic.Bool
		tokenStarted := make(chan struct{})
		release := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		releaseToken := func() { releaseOnce.Do(func() { close(release) }) }

		// Registered before servers so it runs AFTER oauth.srv.Close() and
		// srv.Close(), proving no abandoned refresh goroutine recreated files
		// in storeRoot after Probe returned and RemoveAll ran.
		t.Cleanup(func() {
			if got := postReturnMCPRequests.Load(); got != 0 {
				t.Errorf("MCP server received %d requests after Probe returned, want 0", got)
			}
			if _, statErr := os.Stat(storeRoot); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("storeRoot %s recreated after RemoveAll (err=%v)", storeRoot, statErr)
			}
		})

		oauth := newProbeOAuthServer(t)
		t.Cleanup(releaseToken)
		srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				if probeReturned.Load() {
					postReturnMCPRequests.Add(1)
				}
				w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			})
		})
		endpoint := mustCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(t, endpoint)
		oauth.handle("/token", func(w http.ResponseWriter, request *http.Request) {
			startOnce.Do(func() { close(tokenStarted) })
			_, _ = io.Copy(io.Discard, request.Body)
			select {
			case <-request.Context().Done():
				tokenReqCanceled.Store(true)
				return
			case <-release:
			}
			w.Header().Set("Content-Type", "application/json")
			writeProbeJSON(t, w, map[string]any{
				"access_token":  rotatedAccess,
				"refresh_token": rotatedRefresh,
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
		})

		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		saveProbeOAuthToken(t, store, oauth.url(), endpoint, accessToken, refreshToken)
		auth := mcpauth.NewAuthenticator(store, oauth.client())
		t.Cleanup(func() {
			releaseToken()
			_ = auth.WaitPendingRefreshes(context.Background())
		})
		auth.Manager = mcpauth.NewTokenManager(store, mcpauth.ManagerOptions{
			HTTPClient:     oauth.client(),
			RefreshTimeout: 5 * time.Second,
		})
		cfg := mcpconfig.ServerConfig{
			Name:  "token-exchange-timeout",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: "probe-client"},
		}

		probeCtx, cancelProbe := context.WithCancel(context.Background())
		defer cancelProbe()
		resultsCh := make(chan []mcpprobe.Result, 1)
		go func() {
			resultsCh <- mcpprobe.Probe(probeCtx, []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
				Auth:       auth,
				HTTPClient: oauth.client(),
				Timeout:    5 * time.Second,
			})
		}()
		awaitProbeSignal(t, tokenStarted, "dispatched /token request started")
		cancelProbe()
		results := <-resultsCh
		probeReturned.Store(true)

		if len(results) != 1 || results[0].Status != "unreachable" {
			t.Fatalf("results = %+v, want unreachable on /token timeout", results)
		}
		// Probe timeout must not cancel the dispatched refresh or prematurely mark
		// the credential reauth_required while /token is still settling.
		if tokenReqCanceled.Load() {
			t.Fatal("probe timeout canceled the dispatched /token refresh request")
		}
		stored, found, loadErr := store.LoadToken(oauth.url(), endpoint)
		if loadErr != nil || !found || stored.State != mcpauth.TokenStateRefreshPending {
			t.Fatalf("stored token immediately after Probe = (%+v, found=%v, err=%v), want still refresh_pending while rotation settles", stored, found, loadErr)
		}

		// Release /token so the detached rotation finishes cleanly and saves the
		// rotated tokens as ok, then wait for all pending refreshes before RemoveAll.
		releaseToken()
		if err := auth.WaitPendingRefreshes(context.Background()); err != nil {
			t.Fatalf("WaitPendingRefreshes: %v", err)
		}
		testwait.Until(t, "dispatched refresh persists rotated token", func() bool {
			rec, ok, err := store.LoadToken(oauth.url(), endpoint)
			return err == nil && ok && rec.State == mcpauth.TokenStateOK && rec.AccessToken == rotatedAccess && rec.RefreshToken == rotatedRefresh
		})
		lock, acquired, lockErr := store.TryTokenLock(oauth.url(), endpoint)
		if lockErr != nil || !acquired {
			t.Fatalf("TryTokenLock after settled rotation = (acquired=%v, err=%v), want lock released", acquired, lockErr)
		}
		lock.Unlock()

		if err := os.RemoveAll(storeRoot); err != nil {
			t.Fatalf("RemoveAll(storeRoot) after settled rotation: %v", err)
		}
		// Verify WaitPendingRefreshes already settled everything: nothing
		// touches storeRoot after RemoveAll (checked by outer t.Cleanup).
	})
}

func TestProbe_UntypedErrorSanitizesURLSecrets(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.NotFoundHandler())
	target := srv.URL + "/mcp?api_key=probe-secret-marker"
	srv.Close()

	results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{{
		Name: "untyped-error",
		Type: "http",
		URL:  target,
	}}, mcpprobe.ProbeOptions{HTTPClient: &http.Client{Timeout: 2 * time.Second}, Timeout: 2 * time.Second})
	if len(results) != 1 || results[0].Status != "unreachable" {
		t.Fatalf("results = %+v, want one unreachable result", results)
	}
	if results[0].Error == "" {
		t.Fatalf("probe error is empty; want a diagnostic without URL credentials")
	}
	if strings.Contains(results[0].Error, "probe-secret-marker") {
		t.Fatalf("probe error leaked URL query credential: %q", results[0].Error)
	}
}

func TestProbe_ReportsTypedAuthErrorKind(t *testing.T) {
	t.Parallel()
	oauth := newProbeOAuthServer(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read"))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	endpoint := mustCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(t, endpoint)
	httpClient := newProbeTLSClient(t, oauth.srv, srv)
	store, auth := newProbeOAuthAuth(t, httpClient)
	saveProbeOAuthTokenWithState(t, store, oauth.url(), endpoint, "reauth-access", "reauth-refresh", mcpauth.TokenStateReauthRequired)
	cfg := mcpconfig.ServerConfig{
		Name:  "typed-kind",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: "probe-client"},
	}
	results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
		Auth:       auth,
		HTTPClient: httpClient,
		Timeout:    2 * time.Second,
	})
	if len(results) != 1 || results[0].Status != "needs_auth" || results[0].AuthErrorKind != mcpauth.ErrKindReauthRequired {
		t.Fatalf("results = %+v, want Status=needs_auth AuthErrorKind=%q", results, mcpauth.ErrKindReauthRequired)
	}
}

func TestProbe_OAuthStatusesScenarios(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		kinds []string
		run   func(*testing.T, string)
	}{
		{
			name:  "stored token is available",
			kinds: []string{"http", "sse"},
			run: func(t *testing.T, kind string) {
				const accessToken = "probe-stored-access-token"
				oauth := newProbeOAuthServer(t)
				var mu sync.Mutex
				var authHeaders []string
				srv := newProbeMCPServer(t, kind, func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
						mu.Lock()
						authHeaders = append(authHeaders, request.Header.Get("Authorization"))
						mu.Unlock()
						if request.Header.Get("Authorization") != "Bearer "+accessToken {
							w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read files:write"))
							w.WriteHeader(http.StatusUnauthorized)
							return
						}
						next.ServeHTTP(w, request)
					})
				})
				h := newOAuthProbeHarness(t, "stored", kind, oauth, srv, oauth.client(), true)
				saveProbeOAuthToken(t, h.store, oauth.url(), h.endpoint, accessToken, "probe-refresh-token")
				requireProbeAvailable(t, h.probe(t, context.Background()))
				mu.Lock()
				sawBearer := slices.Contains(authHeaders, "Bearer "+accessToken)
				mu.Unlock()
				if !sawBearer {
					t.Fatal("MCP server never received the stored bearer token")
				}
				challenge := loadProbeChallenge(t, h.store, h.endpoint)
				if challenge.ResourceMetadataURL != oauth.url()+"/prm" {
					t.Errorf("challenge ResourceMetadataURL = %q, want %q", challenge.ResourceMetadataURL, oauth.url()+"/prm")
				}
				if !slices.Equal(challenge.Scopes, []string{"files:read", "files:write"}) {
					t.Errorf("challenge Scopes = %v, want [files:read files:write]", challenge.Scopes)
				}
				requireNoProbeOAuthRequest(t, oauth, "/authorize", "/register", "/token")
			},
		},
		{
			name:  "missing token reports needs_auth and records challenge",
			kinds: []string{"http", "sse"},
			run: func(t *testing.T, kind string) {
				h := newChallengeOAuthHarness(t, "no-token", kind, http.StatusUnauthorized, func(oauth *probeOAuthServer) string {
					return fmt.Sprintf("Bearer resource_metadata=%q, scope=%q, error=%q, error_description=%q", oauth.url()+"/prm", "files:read files:write", "invalid_token", "secret-raw-description-marker")
				}, true)
				got := h.probe(t, context.Background())
				requireProbeNeedsAuth(t, got, mcpauth.ErrKindNeedsAuth)
				requireNoProbeLeak(t, got.Error, "secret-raw-description-marker")
				challenge := loadProbeChallenge(t, h.store, h.endpoint)
				if challenge.Endpoint != h.endpoint {
					t.Errorf("challenge Endpoint = %q, want %q", challenge.Endpoint, h.endpoint)
				}
				if challenge.ResourceMetadataURL != h.oauth.url()+"/prm" {
					t.Errorf("challenge ResourceMetadataURL = %q, want %q", challenge.ResourceMetadataURL, h.oauth.url()+"/prm")
				}
				if !slices.Equal(challenge.Scopes, []string{"files:read", "files:write"}) {
					t.Errorf("challenge Scopes = %v, want the challenged scope set", challenge.Scopes)
				}
				if len(challenge.RequiredScopes) != 0 {
					t.Errorf("challenge RequiredScopes = %v, want empty for a plain 401", challenge.RequiredScopes)
				}
				if want := mcpauth.EndpointFingerprint(h.endpoint, h.cfg.OAuth); challenge.ConfigFingerprint != want {
					t.Errorf("challenge ConfigFingerprint = %q, want %q", challenge.ConfigFingerprint, want)
				}
				if challenge.ObservedAt.IsZero() {
					t.Error("challenge ObservedAt is zero")
				}
				requireNoProbeOAuthRequest(t, h.oauth, "/authorize", "/register", "/token")
			},
		},
		{
			name: "forbidden insufficient scope",
			run: func(t *testing.T, _ string) {
				h := newChallengeOAuthHarness(t, "forbidden", "http", http.StatusForbidden, func(oauth *probeOAuthServer) string {
					return fmt.Sprintf("Bearer error=%q, scope=%q, resource_metadata=%q, error_description=%q", "insufficient_scope", "admin files:admin", oauth.url()+"/prm", "secret-raw-description-marker")
				}, false)
				got := h.probe(t, context.Background())
				requireProbeNeedsAuth(t, got, mcpauth.ErrKindInsufficientScope)
				requireNoProbeLeak(t, got.Error, "secret-raw-description-marker")
				challenge := loadProbeChallenge(t, h.store, h.endpoint)
				if challenge.ResourceMetadataURL != h.oauth.url()+"/prm" {
					t.Errorf("challenge ResourceMetadataURL = %q, want %q", challenge.ResourceMetadataURL, h.oauth.url()+"/prm")
				}
				if !slices.Equal(challenge.RequiredScopes, []string{"admin", "files:admin"}) {
					t.Errorf("challenge RequiredScopes = %v, want the insufficient-scope set", challenge.RequiredScopes)
				}
				if len(h.oauth.snapshot()) != 0 {
					t.Errorf("OAuth server saw %v, want no requests for a cold insufficient-scope refusal", h.oauth.snapshot())
				}
			},
		},
		{
			name: "plain 403 is unreachable without discovery or needs_auth",
			run: func(t *testing.T, _ string) {
				oauth := newProbeOAuthServer(t)
				var prmRequests atomic.Int32
				var endpoint string
				srv := newMCPTestServer(t, func(http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
						if request.URL.Path == "/.well-known/oauth-protected-resource" {
							prmRequests.Add(1)
							writeProbeJSON(t, w, map[string]any{
								"resource":              endpoint,
								"authorization_servers": []string{oauth.url()},
							})
							return
						}
						w.WriteHeader(http.StatusForbidden)
						_, _ = io.WriteString(w, "forbidden")
					})
				})
				h := newOAuthProbeHarness(t, "plain-403", "http", oauth, srv, oauth.client(), false)
				endpoint = h.endpoint
				oauth.serveMetadata(t, endpoint)
				got := h.probe(t, context.Background())
				if got.Status != "unreachable" {
					t.Fatalf("Status = %q, want unreachable for plain 403 (Error=%q)", got.Status, got.Error)
				}
				if gotPRM := prmRequests.Load(); gotPRM != 0 {
					t.Errorf("well-known PRM received %d requests, want 0 for plain 403", gotPRM)
				}
				if len(oauth.snapshot()) != 0 {
					t.Errorf("OAuth server saw %v, want no discovery requests for plain 403", oauth.snapshot())
				}
				if _, found, err := h.store.LoadChallenge(h.endpoint); err != nil || found {
					t.Fatalf("LoadChallenge = found:%v err:%v, want no challenge record for plain 403", found, err)
				}
			},
		},
		{
			name: "transient network failure is unreachable",
			run: func(t *testing.T, _ string) {
				listener, err := net.Listen("tcp4", "127.0.0.2:0")
				if errors.Is(err, syscall.EADDRNOTAVAIL) {
					t.Skipf("host cannot bind loopback alias: %v", err)
				}
				if err != nil {
					t.Fatalf("net.Listen: %v", err)
				}
				metadataHost := listener.Addr().String()
				if err := listener.Close(); err != nil {
					t.Fatalf("closing listener: %v", err)
				}
				metadataURL := "https://" + metadataHost + "/prm"
				srv := newMCPTestServer(t, probeChallengeWrapper(http.StatusUnauthorized, fmt.Sprintf("Bearer resource_metadata=%q", metadataURL)))
				h := newOAuthProbeHarness(t, "transient", "http", nil, srv, nil, false)
				requireProbeUnreachable(t, h.probe(t, context.Background()))
				if _, found, err := h.store.LoadChallenge(h.endpoint); err != nil || found {
					t.Fatalf("LoadChallenge = found:%v err:%v, want no challenge record for an unresolved discovery failure", found, err)
				}
			},
		},
		{
			name: "probe timeout during discovery is unreachable",
			run: func(t *testing.T, _ string) {
				oauth := newProbeOAuthServer(t)
				started := make(chan struct{})
				canceled := make(chan struct{})
				release := make(chan struct{})
				var startOnce, cancelOnce sync.Once
				t.Cleanup(func() { close(release) })
				oauth.handle("/prm", func(w http.ResponseWriter, request *http.Request) {
					startOnce.Do(func() { close(started) })
					select {
					case <-request.Context().Done():
						cancelOnce.Do(func() { close(canceled) })
					case <-release:
					}
				})
				srv := newMCPTestServer(t, probeChallengeWrapper(http.StatusUnauthorized, fmt.Sprintf("Bearer resource_metadata=%q", oauth.url()+"/prm")))
				h := newOAuthProbeHarness(t, "discovery-timeout", "http", oauth, srv, oauth.client(), false)
				h.opts.Timeout = 250 * time.Millisecond
				requireProbeUnreachable(t, h.probe(t, context.Background()))
				awaitProbeSignal(t, started, "discovery metadata request started")
				awaitProbeSignal(t, canceled, "discovery metadata request canceled")
				requireNoProbeOAuthRequest(t, oauth, "/authorize", "/register", "/token")
			},
		},
		{
			name: "dispatched refresh timeout before probe timeout settles reauth_required and reports needs_auth",
			run: func(t *testing.T, _ string) {
				const (
					accessToken  = "probe-stale-access-token"
					refreshToken = "probe-secret-refresh-token"
				)
				oauth := newProbeOAuthServer(t)
				srv := newMCPTestServer(t, probeAuthRequiredWrapper(oauth.url()+"/prm", "files:read files:write"))
				h := newOAuthProbeHarness(t, "refresh-timeout", "http", oauth, srv, oauth.client(), true)
				tokenStarted := make(chan struct{})
				tokenCanceled := make(chan struct{})
				release := make(chan struct{})
				var startOnce, cancelOnce sync.Once
				t.Cleanup(func() { close(release) })
				oauth.handle("/token", func(w http.ResponseWriter, request *http.Request) {
					startOnce.Do(func() { close(tokenStarted) })
					_, _ = io.Copy(io.Discard, request.Body)
					select {
					case <-request.Context().Done():
						cancelOnce.Do(func() { close(tokenCanceled) })
					case <-release:
					}
				})
				saveProbeOAuthToken(t, h.store, oauth.url(), h.endpoint, accessToken, refreshToken)
				h.auth.Manager = mcpauth.NewTokenManager(h.store, mcpauth.ManagerOptions{
					HTTPClient:     oauth.client(),
					RefreshTimeout: 150 * time.Millisecond,
				})
				h.opts.Timeout = 500 * time.Millisecond
				got := h.probe(t, context.Background())
				requireProbeNeedsAuth(t, got, mcpauth.ErrKindReauthRequired)
				stored, found, loadErr := h.store.LoadToken(oauth.url(), h.endpoint)
				if loadErr != nil || !found || stored.State != mcpauth.TokenStateReauthRequired {
					t.Fatalf("stored token = (%+v, found=%v, err=%v), want reauth_required", stored, found, loadErr)
				}
				ch, chFound, chErr := h.store.LoadChallenge(h.endpoint)
				if chErr != nil || !chFound || ch.ResourceMetadataURL != oauth.url()+"/prm" {
					t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want recorded challenge", ch, chFound, chErr)
				}
				requireNoProbeLeak(t, got.Error, accessToken, refreshToken)
				awaitProbeSignal(t, tokenStarted, "refresh token request started")
				awaitProbeSignal(t, tokenCanceled, "refresh token request canceled")
				requireNoProbeOAuthRequest(t, oauth, "/authorize", "/register")
			},
		},
		{
			name: "probe timeout before refresh timeout is unreachable",
			run: func(t *testing.T, _ string) {
				const (
					accessToken  = "probe-stale-access-token"
					refreshToken = "probe-secret-refresh-token"
				)
				oauth := newProbeOAuthServer(t)
				srv := newMCPTestServer(t, probeAuthRequiredWrapper(oauth.url()+"/prm", "files:read files:write"))
				h := newOAuthProbeHarness(t, "connect-timeout", "http", oauth, srv, oauth.client(), true)
				tokenStarted := make(chan struct{})
				var tokenCanceled atomic.Bool
				release := make(chan struct{})
				var startOnce, releaseOnce sync.Once
				releaseToken := func() { releaseOnce.Do(func() { close(release) }) }
				t.Cleanup(releaseToken)
				oauth.handle("/token", func(w http.ResponseWriter, request *http.Request) {
					startOnce.Do(func() { close(tokenStarted) })
					_, _ = io.Copy(io.Discard, request.Body)
					select {
					case <-release:
					case <-request.Context().Done():
						tokenCanceled.Store(true)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				})
				saveProbeOAuthToken(t, h.store, oauth.url(), h.endpoint, accessToken, refreshToken)
				h.auth.Manager = mcpauth.NewTokenManager(h.store, mcpauth.ManagerOptions{
					HTTPClient:     oauth.client(),
					RefreshTimeout: 5 * time.Second,
				})
				probeCtx, cancelProbe := context.WithCancel(context.Background())
				defer cancelProbe()
				resultsCh := make(chan []mcpprobe.Result, 1)
				go func() {
					resultsCh <- mcpprobe.Probe(probeCtx, []mcpconfig.ServerConfig{h.cfg}, h.opts)
				}()
				awaitProbeSignal(t, tokenStarted, "dispatched /token request started")
				cancelProbe()
				results := <-resultsCh
				if len(results) != 1 {
					t.Fatalf("len(results) = %d, want 1", len(results))
				}
				got := results[0]
				requireProbeUnreachable(t, got)
				requireNoProbeLeak(t, got.Error, accessToken, refreshToken)
				if tokenCanceled.Load() {
					t.Fatal("probe cancellation canceled dispatched /token request before refresh timeout")
				}
				releaseToken()
				if err := h.auth.WaitPendingRefreshes(context.Background()); err != nil {
					t.Fatalf("WaitPendingRefreshes: %v", err)
				}
				testwait.Until(t, "abandoned refresh marks credential reauth required", func() bool {
					record, found, err := h.store.LoadToken(oauth.url(), h.endpoint)
					return err == nil && found && record.State == mcpauth.TokenStateReauthRequired
				})
				testwait.Until(t, "abandoned connect records challenge", func() bool {
					_, found, err := h.store.LoadChallenge(h.endpoint)
					return err == nil && found
				})
			},
		},
		{
			name: "streamable cleanup disables standalone GET and bounds delayed DELETE",
			run: func(t *testing.T, _ string) {
				runProbeCleanupCase(t, true, "probe-cleanup-access-token")
			},
		},
		{
			name: "static-header cleanup disables standalone GET and bounds delayed DELETE",
			run: func(t *testing.T, _ string) {
				runProbeCleanupCase(t, false, "static-cleanup-token")
			},
		},
		{
			name: "eligible server requires authenticator when options are supplied",
			run: func(t *testing.T, _ string) {
				srv := newMCPTestServer(t, nil)
				cfg := mcpconfig.ServerConfig{Name: "eligible", Type: "http", URL: srv.URL}
				if transport, err := mcphttp.BuildServerTransport(cfg, mcphttp.TransportOptions{}); transport != nil {
					t.Errorf("BuildServerTransport returned transport %T, want configuration error", transport)
				} else if authErr, ok := errors.AsType[*mcpauth.AuthError](err); !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
					t.Errorf("BuildServerTransport error = %v, want *mcpauth.AuthError configuration", err)
				}
				got := probeSingleServer(t, context.Background(), cfg, mcpprobe.ProbeOptions{Timeout: time.Second})
				requireProbeUnreachable(t, got)
			},
		},
		{
			name: "auth HTTP client CA is used when probe HTTP client is nil",
			run: func(t *testing.T, _ string) {
				const accessToken = "probe-tls-access-token"
				oauth := newProbeOAuthServer(t)
				var mu sync.Mutex
				var sawBearer bool
				srv := newProbeMCPTLSServer(t, func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
						if request.Header.Get("Authorization") == "Bearer "+accessToken {
							mu.Lock()
							sawBearer = true
							mu.Unlock()
							next.ServeHTTP(w, request)
							return
						}
						w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read files:write"))
						w.WriteHeader(http.StatusUnauthorized)
					})
				})
				authClient := newProbeTLSClient(t, oauth.srv, srv)
				authClient.Timeout = 5 * time.Second
				h := newOAuthProbeHarness(t, "tls-auth-client", "http", oauth, srv, authClient, true)
				saveProbeOAuthToken(t, h.store, oauth.url(), h.endpoint, accessToken, "probe-refresh-token")
				h.opts.HTTPClient = nil
				requireProbeAvailable(t, h.probe(t, context.Background()))
				mu.Lock()
				seen := sawBearer
				mu.Unlock()
				if !seen {
					t.Fatal("TLS MCP server never received the stored bearer token")
				}
			},
		},
		{
			name: "discovery configuration failure is unreachable",
			run: func(t *testing.T, _ string) {
				oauth := newProbeOAuthServer(t)
				oauth.handle("/prm", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"resource":`))
				})
				srv := newMCPTestServer(t, probeChallengeWrapper(http.StatusUnauthorized, fmt.Sprintf("Bearer resource_metadata=%q", oauth.url()+"/prm")))
				h := newOAuthProbeHarness(t, "bad-metadata", "http", oauth, srv, oauth.client(), false)
				requireProbeUnreachable(t, h.probe(t, context.Background()))
			},
		},
		{
			name: "canceled context is unreachable",
			run: func(t *testing.T, _ string) {
				srv := newMCPTestServer(t, nil)
				h := newOAuthProbeHarness(t, "canceled", "http", nil, srv, nil, false)
				h.opts.Timeout = time.Second
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				requireProbeUnreachable(t, h.probe(t, ctx))
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if len(tc.kinds) == 0 {
				tc.run(t, "http")
				return
			}
			for _, kind := range tc.kinds {
				t.Run(kind, func(t *testing.T) {
					t.Parallel()
					tc.run(t, kind)
				})
			}
		})
	}
}

func TestProbe_OAuthRefreshPendingScenarios(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		run  func(*testing.T)
	}{
		{
			name: "crashed refresh_pending transitions to reauth_required and reports needs_auth",
			run: func(t *testing.T) {
				oauth := newProbeOAuthServer(t)
				srv := newMCPTestServer(t, probeChallengeWrapper(http.StatusUnauthorized, probeChallengeAuthorization(oauth.url()+"/prm", "files:read")))
				h := newOAuthProbeHarness(t, "crashed-pending", "http", oauth, srv, oauth.client(), true)
				saveProbeOAuthTokenWithState(t, h.store, oauth.url(), h.endpoint, "stale-token", "stale-refresh", mcpauth.TokenStateRefreshPending)
				h.opts.Timeout = 2 * time.Second
				got := h.probe(t, context.Background())
				if got.Status != "needs_auth" {
					t.Fatalf("result = %+v, want needs_auth", got)
				}
				stored, found, err := h.store.LoadToken(oauth.url(), h.endpoint)
				if err != nil || !found || stored.State != mcpauth.TokenStateReauthRequired {
					t.Fatalf("stored token = (%+v, found=%v, err=%v), want reauth_required", stored, found, err)
				}
			},
		},
		{
			name: "active refresh_pending waits for lock and succeeds with rotated token",
			run: func(t *testing.T) {
				const rotatedToken = "probe-rotated-access-token"
				oauth := newProbeOAuthServer(t)
				challengeSeen := make(chan struct{})
				var challengeOnce sync.Once
				srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
						if request.Header.Get("Authorization") != "Bearer "+rotatedToken {
							challengeOnce.Do(func() { close(challengeSeen) })
							w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read"))
							w.WriteHeader(http.StatusUnauthorized)
							return
						}
						next.ServeHTTP(w, request)
					})
				})
				endpoint := mustCanonicalEndpoint(t, srv.URL)
				oauth.serveMetadata(t, endpoint)
				storeRoot := filepath.Join(t.TempDir(), "mcp-oauth")
				store, holderStore := openProbeStorePair(t, storeRoot)
				saveProbeOAuthTokenWithState(t, holderStore, oauth.url(), endpoint, "old-token", "old-refresh", mcpauth.TokenStateRefreshPending)
				holderLock, err := holderStore.AcquireTokenLock(context.Background(), oauth.url(), endpoint)
				if err != nil {
					t.Fatalf("AcquireTokenLock: %v", err)
				}
				defer holderLock.Unlock()
				pending, found, err := holderLock.Load()
				if err != nil || !found {
					t.Fatalf("Load = (%+v, %v, %v)", pending, found, err)
				}
				auth := mcpauth.NewAuthenticator(store, oauth.client())
				cfg := mcpconfig.ServerConfig{Name: "active-pending", Type: "http", URL: srv.URL, OAuth: &mcpauth.Config{ClientID: "probe-client"}}
				resultsCh := make(chan []mcpprobe.Result, 1)
				go func() {
					resultsCh <- mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
						Auth:       auth,
						HTTPClient: oauth.client(),
						Timeout:    3 * time.Second,
					})
				}()
				<-challengeSeen
				pending.AccessToken = rotatedToken
				pending.State = mcpauth.TokenStateOK
				if err := holderLock.Save(pending); err != nil {
					t.Fatalf("Save rotated token: %v", err)
				}
				holderLock.Unlock()
				results := <-resultsCh
				if len(results) != 1 {
					t.Fatalf("len(results) = %d, want 1", len(results))
				}
				requireProbeAvailable(t, results[0])
			},
		},
		{
			name: "active refresh_pending lock held past probe timeout reports unreachable without clobbering state",
			run: func(t *testing.T) {
				oauth := newProbeOAuthServer(t)
				var probeReturned atomic.Bool
				var postReturnRequests atomic.Int32
				var totalRequests atomic.Int32
				storeRoot := filepath.Join(t.TempDir(), "mcp-oauth")
				t.Cleanup(func() {
					if got := postReturnRequests.Load(); got != 0 {
						t.Errorf("server received %d requests after Probe returned, want 0 (total=%d)", got, totalRequests.Load())
					}
					if got := totalRequests.Load(); got != 1 {
						t.Errorf("server received %d total requests, want 1 (only initial initialize)", got)
					}
					if _, statErr := os.Stat(storeRoot); !errors.Is(statErr, os.ErrNotExist) {
						t.Errorf("storeRoot %s recreated after RemoveAll (err=%v)", storeRoot, statErr)
					}
				})
				srv := newMCPTestServer(t, func(http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
						totalRequests.Add(1)
						if probeReturned.Load() {
							postReturnRequests.Add(1)
						}
						w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read"))
						w.WriteHeader(http.StatusUnauthorized)
					})
				})
				endpoint := mustCanonicalEndpoint(t, srv.URL)
				oauth.serveMetadata(t, endpoint)
				store, holderStore := openProbeStorePair(t, storeRoot)
				saveProbeOAuthTokenWithState(t, holderStore, oauth.url(), endpoint, "old-token", "old-refresh", mcpauth.TokenStateRefreshPending)
				holderLock, err := holderStore.AcquireTokenLock(context.Background(), oauth.url(), endpoint)
				if err != nil {
					t.Fatalf("AcquireTokenLock: %v", err)
				}
				defer holderLock.Unlock()
				auth := mcpauth.NewAuthenticator(store, oauth.client())
				cfg := mcpconfig.ServerConfig{Name: "held-pending", Type: "http", URL: srv.URL, OAuth: &mcpauth.Config{ClientID: "probe-client"}}
				results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
					Auth:       auth,
					HTTPClient: oauth.client(),
					Timeout:    150 * time.Millisecond,
				})
				probeReturned.Store(true)
				if len(results) != 1 || results[0].Status != "unreachable" {
					t.Fatalf("results = %+v, want unreachable when refresh lock is held past timeout", results)
				}
				// Release the lock immediately after Probe returns (mirroring defer
				// holderLock.Unlock before TempDir cleanup) and verify no abandoned
				// connect/cleanup goroutine hits the server or writes to the store.
				holderLock.Unlock()
				stored, found, err := holderStore.LoadToken(oauth.url(), endpoint)
				if err != nil || !found || stored.State != mcpauth.TokenStateRefreshPending {
					t.Fatalf("stored token = (%+v, found=%v, err=%v), want still refresh_pending", stored, found, err)
				}
				if _, challengeFound, chErr := holderStore.LoadChallenge(endpoint); chErr != nil || challengeFound {
					t.Fatalf("LoadChallenge = (found=%v, err=%v), want no challenge record after timed-out lock wait", challengeFound, chErr)
				}
				if got := postReturnRequests.Load(); got != 0 {
					t.Fatalf("server received %d requests after Probe returned, want 0", got)
				}
				if err := os.RemoveAll(storeRoot); err != nil {
					t.Fatalf("RemoveAll(storeRoot) immediately after Probe returned: %v", err)
				}
			},
		},
		{
			name: "probe timeout during dispatched refresh returns unreachable without canceling rotation",
			run: func(t *testing.T) {
				const (
					accessToken    = "probe-exchange-stale-access"
					refreshToken   = "probe-exchange-stale-refresh"
					rotatedAccess  = "probe-exchange-rotated-access"
					rotatedRefresh = "probe-exchange-rotated-refresh"
				)
				storeRoot := filepath.Join(t.TempDir(), "mcp-oauth")
				var probeReturned atomic.Bool
				var postReturnMCPRequests atomic.Int32
				var tokenReqCanceled atomic.Bool
				tokenStarted := make(chan struct{})
				release := make(chan struct{})
				var startOnce, releaseOnce sync.Once
				releaseToken := func() { releaseOnce.Do(func() { close(release) }) }

				// Registered before servers so it runs AFTER oauth.srv.Close() and
				// srv.Close(), proving no abandoned refresh goroutine recreated files
				// in storeRoot after Probe returned and RemoveAll ran.
				t.Cleanup(func() {
					if got := postReturnMCPRequests.Load(); got != 0 {
						t.Errorf("MCP server received %d requests after Probe returned, want 0", got)
					}
					if _, statErr := os.Stat(storeRoot); !errors.Is(statErr, os.ErrNotExist) {
						t.Errorf("storeRoot %s recreated after RemoveAll (err=%v)", storeRoot, statErr)
					}
				})

				oauth := newProbeOAuthServer(t)
				t.Cleanup(releaseToken)
				srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
						if probeReturned.Load() {
							postReturnMCPRequests.Add(1)
						}
						w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read"))
						w.WriteHeader(http.StatusUnauthorized)
					})
				})
				endpoint := mustCanonicalEndpoint(t, srv.URL)
				oauth.serveMetadata(t, endpoint)
				oauth.handle("/token", func(w http.ResponseWriter, request *http.Request) {
					startOnce.Do(func() { close(tokenStarted) })
					_, _ = io.Copy(io.Discard, request.Body)
					select {
					case <-request.Context().Done():
						tokenReqCanceled.Store(true)
						return
					case <-release:
					}
					w.Header().Set("Content-Type", "application/json")
					writeProbeJSON(t, w, map[string]any{
						"access_token":  rotatedAccess,
						"refresh_token": rotatedRefresh,
						"token_type":    "Bearer",
						"expires_in":    3600,
					})
				})

				store, err := mcpauth.OpenStore(storeRoot)
				if err != nil {
					t.Fatalf("OpenStore: %v", err)
				}
				saveProbeOAuthToken(t, store, oauth.url(), endpoint, accessToken, refreshToken)
				auth := mcpauth.NewAuthenticator(store, oauth.client())
				t.Cleanup(func() {
					releaseToken()
					_ = auth.WaitPendingRefreshes(context.Background())
				})
				auth.Manager = mcpauth.NewTokenManager(store, mcpauth.ManagerOptions{
					HTTPClient:     oauth.client(),
					RefreshTimeout: 5 * time.Second,
				})
				cfg := mcpconfig.ServerConfig{
					Name:  "token-exchange-timeout",
					Type:  "http",
					URL:   srv.URL,
					OAuth: &mcpauth.Config{ClientID: "probe-client"},
				}

				probeCtx, cancelProbe := context.WithCancel(context.Background())
				defer cancelProbe()
				resultsCh := make(chan []mcpprobe.Result, 1)
				go func() {
					resultsCh <- mcpprobe.Probe(probeCtx, []mcpconfig.ServerConfig{cfg}, mcpprobe.ProbeOptions{
						Auth:       auth,
						HTTPClient: oauth.client(),
						Timeout:    5 * time.Second,
					})
				}()
				awaitProbeSignal(t, tokenStarted, "dispatched /token request started")
				cancelProbe()
				results := <-resultsCh
				probeReturned.Store(true)

				if len(results) != 1 || results[0].Status != "unreachable" {
					t.Fatalf("results = %+v, want unreachable on /token timeout", results)
				}
				// Probe timeout must not cancel the dispatched refresh or prematurely mark
				// the credential reauth_required while /token is still settling.
				if tokenReqCanceled.Load() {
					t.Fatal("probe timeout canceled the dispatched /token refresh request")
				}
				stored, found, loadErr := store.LoadToken(oauth.url(), endpoint)
				if loadErr != nil || !found || stored.State != mcpauth.TokenStateRefreshPending {
					t.Fatalf("stored token immediately after Probe = (%+v, found=%v, err=%v), want still refresh_pending while rotation settles", stored, found, loadErr)
				}

				// Release /token so the detached rotation finishes cleanly and saves the
				// rotated tokens as ok, then wait for all pending refreshes before RemoveAll.
				releaseToken()
				if err := auth.WaitPendingRefreshes(context.Background()); err != nil {
					t.Fatalf("WaitPendingRefreshes: %v", err)
				}
				testwait.Until(t, "dispatched refresh persists rotated token", func() bool {
					rec, ok, err := store.LoadToken(oauth.url(), endpoint)
					return err == nil && ok && rec.State == mcpauth.TokenStateOK && rec.AccessToken == rotatedAccess && rec.RefreshToken == rotatedRefresh
				})
				lock, acquired, lockErr := store.TryTokenLock(oauth.url(), endpoint)
				if lockErr != nil || !acquired {
					t.Fatalf("TryTokenLock after settled rotation = (acquired=%v, err=%v), want lock released", acquired, lockErr)
				}
				lock.Unlock()

				if err := os.RemoveAll(storeRoot); err != nil {
					t.Fatalf("RemoveAll(storeRoot) after settled rotation: %v", err)
				}
				// Verify WaitPendingRefreshes already settled everything: nothing
				// touches storeRoot after RemoveAll (checked by outer t.Cleanup).
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.run(t)
		})
	}
}

func TestProbe_HTTP_HeadersAttachedScenarios(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		serverName     string
		header         string
		wantEmptyError bool
		probeOpts      func(*testing.T) []mcpprobe.ProbeOptions
	}{
		{
			name:       "anonymous probe attaches configured headers",
			serverName: "authed",
			header:     "Bearer probe-token",
		},
		{
			name:           "options probe attaches static headers",
			serverName:     "static",
			header:         "Bearer static-probe-token",
			wantEmptyError: true,
			probeOpts: func(t *testing.T) []mcpprobe.ProbeOptions {
				_, auth := newProbeOAuthAuth(t, nil)
				return []mcpprobe.ProbeOptions{{Auth: auth, Timeout: 5 * time.Second}}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var gotAuth string
			srv := newMCPTestServer(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					if gotAuth == "" {
						gotAuth = r.Header.Get("Authorization")
					}
					mu.Unlock()
					next.ServeHTTP(w, r)
				})
			})
			var opts []mcpprobe.ProbeOptions
			if tc.probeOpts != nil {
				opts = tc.probeOpts(t)
			}
			results := mcpprobe.Probe(context.Background(), []mcpconfig.ServerConfig{{
				Name:    tc.serverName,
				Type:    "http",
				URL:     srv.URL,
				Headers: map[string]string{"Authorization": tc.header},
			}}, opts...)
			if len(results) != 1 || results[0].Status != "available" || (tc.wantEmptyError && results[0].Error != "") {
				t.Fatalf("results = %+v, want one available row", results)
			}
			if gotAuth != tc.header {
				t.Errorf("server saw Authorization = %q, want the configured header injected", gotAuth)
			}
		})
	}
}

func TestProbe_ReportsTypedAuthErrorKindScenarios(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		run  func(*testing.T)
	}{
		{
			name: "stored reauth_required token reports reauth_required",
			run: func(t *testing.T) {
				oauth := newProbeOAuthServer(t)
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("WWW-Authenticate", probeChallengeAuthorization(oauth.url()+"/prm", "files:read"))
					w.WriteHeader(http.StatusUnauthorized)
				}))
				t.Cleanup(srv.Close)
				endpoint := mustCanonicalEndpoint(t, srv.URL)
				oauth.serveMetadata(t, endpoint)
				httpClient := newProbeTLSClient(t, oauth.srv, srv)
				store, auth := newProbeOAuthAuth(t, httpClient)
				saveProbeOAuthTokenWithState(t, store, oauth.url(), endpoint, "reauth-access", "reauth-refresh", mcpauth.TokenStateReauthRequired)
				cfg := mcpconfig.ServerConfig{
					Name:  "typed-kind",
					Type:  "http",
					URL:   srv.URL,
					OAuth: &mcpauth.Config{ClientID: "probe-client"},
				}
				got := probeSingleServer(t, context.Background(), cfg, mcpprobe.ProbeOptions{
					Auth:       auth,
					HTTPClient: httpClient,
					Timeout:    2 * time.Second,
				})
				if got.Status != "needs_auth" || got.AuthErrorKind != mcpauth.ErrKindReauthRequired {
					t.Fatalf("result = %+v, want Status=needs_auth AuthErrorKind=%q", got, mcpauth.ErrKindReauthRequired)
				}
			},
		},
		{
			name: "reauth required refresh refusal is needs_auth",
			run: func(t *testing.T) {
				const (
					accessToken  = "probe-stale-access-token"
					refreshToken = "probe-secret-refresh-token"
				)
				oauth := newProbeOAuthServer(t)
				srv := newMCPTestServer(t, probeChallengeWrapper(http.StatusUnauthorized, probeChallengeAuthorization(oauth.url()+"/prm", "files:read files:write")))
				h := newOAuthProbeHarness(t, "reauth-refusal", "http", oauth, srv, oauth.client(), true)
				oauth.handle("/token", func(w http.ResponseWriter, request *http.Request) {
					_, _ = io.Copy(io.Discard, request.Body)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
				})
				saveProbeOAuthToken(t, h.store, oauth.url(), h.endpoint, accessToken, refreshToken)
				got := h.probe(t, context.Background())
				requireProbeNeedsAuth(t, got, mcpauth.ErrKindReauthRequired)
				requireNoProbeLeak(t, got.Error, accessToken, refreshToken)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.run(t)
		})
	}
}

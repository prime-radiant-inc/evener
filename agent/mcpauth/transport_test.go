package mcpauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/internal/testwait"
)

const (
	transportTestClientID      = "config-client"
	transportTestAccessToken   = "stored-access-token"
	transportTestRefreshToken  = "stored-refresh-token"
	transportTestRefreshed     = "refreshed-access-token"
	transportTestRotated       = "rotated-refresh-token"
	transportRedirectEndpoint  = "https://example.com/mcp"
	transportRedirectIssuer    = "https://example.com"
	transportRedirectAccessTok = "redirect-access-token"
)

var transportTestNow = time.Date(2026, 12, 17, 9, 30, 0, 0, time.UTC)

// deferredDeadlineContext lets a test arm its deadline after the request has
// passed anonymous setup, so transport timing cannot consume the lock-wait budget.
type deferredDeadlineContext struct {
	context.Context
	done chan struct{}

	mu       sync.Mutex
	deadline time.Time
	armed    bool
	err      error
}

func newDeferredDeadlineContext() *deferredDeadlineContext {
	return &deferredDeadlineContext{Context: context.Background(), done: make(chan struct{})}
}

func (c *deferredDeadlineContext) Deadline() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.deadline, c.armed
}

func (c *deferredDeadlineContext) Done() <-chan struct{} { return c.done }

func (c *deferredDeadlineContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *deferredDeadlineContext) armDeadline(after time.Duration) {
	c.mu.Lock()
	if c.armed {
		c.mu.Unlock()
		return
	}
	c.armed = true
	c.deadline = time.Now().Add(after)
	c.mu.Unlock()
	time.AfterFunc(after, func() {
		c.mu.Lock()
		if c.err == nil {
			c.err = context.DeadlineExceeded
		}
		c.mu.Unlock()
		close(c.done)
	})
}

func transportTestConfig() Config {
	return Config{ClientID: transportTestClientID}
}

func seedTransportTokenWithResource(t *testing.T, store *Store, issuer, endpoint, resource, accessToken, refreshToken string) TokenRecord {
	t.Helper()
	record := TokenRecord{
		Version:                 recordVersion,
		Issuer:                  issuer,
		Endpoint:                endpoint,
		Resource:                resource,
		TokenEndpoint:           issuer + "/token",
		TokenEndpointAuthMethod: authMethodNone,
		RevocationAuthMethod:    authMethodNone,
		ClientID:                transportTestClientID,
		ClientSource:            ClientSourceConfig,
		RedirectURI:             DefaultRedirectURI,
		RequestedScopes:         []string{"files:read", "files:write"},
		GrantedScopes:           []string{"files:read", "files:write"},
		SignInID:                "signin-transport-test",
		SignInGeneration:        1,
		AccessToken:             accessToken,
		RefreshToken:            refreshToken,
		TokenType:               "Bearer",
		State:                   TokenStateOK,
	}
	saveStoreTestToken(t, store, record)
	return record
}

func seedTransportToken(t *testing.T, store *Store, issuer, endpoint, accessToken, refreshToken string) TokenRecord {
	t.Helper()
	return seedTransportTokenWithResource(t, store, issuer, endpoint, endpoint, accessToken, refreshToken)
}

func newTransportOAuthServer(t *testing.T) (*oauthTestServer, *oauthScript) {
	t.Helper()
	script := newOAuthScript()
	server := startTLSOAuthTestServer(t, script)
	return server, script
}

// newHeldScriptedOAuthServer starts a scripted OAuth test server that holds
// one selected request until Release is called. Cleanup releases the request
// before the TLS server closes.
func newHeldScriptedOAuthServer(t *testing.T, script *oauthScript, holdPath string, holdAt int) (*oauthTestServer, *oauthRequestHold) {
	t.Helper()
	held := newOAuthRequestHold(holdPath, holdAt)
	server := startTLSOAuthTestServer(t, script, held)
	t.Cleanup(held.Release)
	return server, held
}

func transportScriptMetadata(script *oauthScript, server *oauthTestServer, endpoint, issuer string) {
	script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read", "files:write"}, issuer))
	script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadata(issuer))
}

func transportChallengeHeader(metadataURL, errorCode, scope string) string {
	params := []string{fmt.Sprintf("resource_metadata=%q", metadataURL)}
	if errorCode != "" {
		params = append(params, fmt.Sprintf("error=%q", errorCode))
	}
	if scope != "" {
		params = append(params, fmt.Sprintf("scope=%q", scope))
	}
	return "Bearer " + strings.Join(params, ", ")
}

func transportChallengeResponse(metadataURL, errorCode, scope string) oauthScriptResponse {
	return oauthScriptResponse{
		Status:  http.StatusUnauthorized,
		Headers: map[string]string{"WWW-Authenticate": transportChallengeHeader(metadataURL, errorCode, scope)},
	}
}

func transportForbiddenResponse(metadataURL, errorCode, scope string) oauthScriptResponse {
	return oauthScriptResponse{
		Status:  http.StatusForbidden,
		Headers: map[string]string{"WWW-Authenticate": transportChallengeHeader(metadataURL, errorCode, scope)},
	}
}

func transportOKResponse() oauthScriptResponse {
	return oauthScriptResponse{JSON: map[string]any{"ok": true}}
}

type transportTestEnv struct {
	store    *Store
	server   *oauthTestServer
	script   *oauthScript
	endpoint string
	cfg      Config
}

func newTransportTestEnv(t *testing.T) transportTestEnv {
	t.Helper()
	store := newTestStore(t)
	server, script := newTransportOAuthServer(t)
	endpoint := server.URL + "/mcp"
	cfg := transportTestConfig()
	transportScriptMetadata(script, server, endpoint, server.URL)
	return transportTestEnv{store: store, server: server, script: script, endpoint: endpoint, cfg: cfg}
}

func transportNewClient(t *testing.T, store *Store, httpClient *http.Client, endpoint string, cfg Config) *http.Client {
	t.Helper()
	auth := NewAuthenticator(store, httpClient)
	client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	return client
}

func transportNewClientWithNow(t *testing.T, store *Store, httpClient *http.Client, endpoint string, cfg Config, now time.Time) *http.Client {
	t.Helper()
	auth := NewAuthenticator(store, httpClient)
	auth.Now = func() time.Time { return now }
	client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	return client
}

func transportWarmUp(t *testing.T, client *http.Client, endpoint string) {
	t.Helper()
	warm, err := client.Get(endpoint)
	if err != nil {
		t.Fatalf("warm-up GET: %v", err)
	}
	if warm.StatusCode != http.StatusOK {
		t.Fatalf("warm-up status = %d, want %d", warm.StatusCode, http.StatusOK)
	}
	transportReadAllAndClose(t, warm)
}

func transportMustLoadChallenge(t *testing.T, store *Store, endpoint string) *ChallengeRecord {
	t.Helper()
	challenge, found, err := store.LoadChallenge(endpoint)
	if err != nil || !found {
		t.Fatalf("LoadChallenge(%q) = (%+v, found=%v, err=%v)", endpoint, challenge, found, err)
	}
	return challenge
}

func transportMustLoadToken(t *testing.T, store *Store, issuer, endpoint string) TokenRecord {
	t.Helper()
	record, found, err := store.LoadToken(issuer, endpoint)
	if err != nil || !found {
		t.Fatalf("LoadToken(%q, %q) = (%+v, found=%v, err=%v)", issuer, endpoint, record, found, err)
	}
	return record
}

func transportReadAllAndClose(t *testing.T, response *http.Response) string {
	t.Helper()
	if response == nil {
		t.Fatal("response is nil")
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return string(body)
}

func TestAuthenticator_ColdConnectAttachesStoredToken(t *testing.T) {
	t.Parallel()

	t.Run("401 challenge discovers metadata and retries with stored bearer", func(t *testing.T) {
		t.Parallel()
		env := newTransportTestEnv(t)
		env.script.handle("/mcp",
			transportChallengeResponse(env.server.URL+"/prm", "", "files:read files:write"),
			transportOKResponse(),
		)
		seedTransportToken(t, env.store, env.server.URL, env.endpoint, transportTestAccessToken, transportTestRefreshToken)

		client := transportNewClient(t, env.store, env.server.Client, env.endpoint, env.cfg)
		response, err := client.Get(env.endpoint)
		if err != nil {
			t.Fatalf("GET %s: %v", env.endpoint, err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d (body %q)", response.StatusCode, http.StatusOK, transportReadAllAndClose(t, response))
		}
		transportReadAllAndClose(t, response)

		requests := env.server.Requests()
		wantPaths := []string{"/mcp", "/prm", "/.well-known/oauth-authorization-server", "/mcp"}
		if paths := env.server.RequestPaths(); !slices.Equal(paths, wantPaths) {
			t.Fatalf("request paths = %v, want %v", paths, wantPaths)
		}
		mcpRequests := env.server.RequestsAt("/mcp")
		if got := mcpRequests[0].Header.Get("Authorization"); got != "" {
			t.Fatalf("first request Authorization = %q, want empty", got)
		}
		if got := mcpRequests[1].Header.Get("Authorization"); got != "Bearer "+transportTestAccessToken {
			t.Fatalf("retried request Authorization = %q, want %q", got, "Bearer "+transportTestAccessToken)
		}
		for _, request := range requests[1:3] {
			if got := request.Header.Get("Authorization"); got != "" {
				t.Fatalf("metadata request %s Authorization = %q, want empty", request.Path, got)
			}
		}
		if tokenRequests := env.server.RequestsAt("/token"); len(tokenRequests) != 0 {
			t.Fatalf("unexpected token requests: %d", len(tokenRequests))
		}
		challenge := transportMustLoadChallenge(t, env.store, env.endpoint)
		if challenge.ResourceMetadataURL != env.server.URL+"/prm" {
			t.Fatalf("challenge metadata URL = %q, want %q", challenge.ResourceMetadataURL, env.server.URL+"/prm")
		}
		if !slices.Equal(challenge.Scopes, []string{"files:read", "files:write"}) {
			t.Fatalf("challenge scopes = %v, want [files:read files:write]", challenge.Scopes)
		}
	})

	t.Run("cold token attachment refreshes older challenge metadata when retry succeeds", func(t *testing.T) {
		t.Parallel()
		env := newTransportTestEnv(t)
		env.script.handle("/mcp",
			transportChallengeResponse(env.server.URL+"/prm", "", "files:read files:write"),
			transportOKResponse(),
		)
		seedTransportToken(t, env.store, env.server.URL, env.endpoint, transportTestAccessToken, transportTestRefreshToken)
		old := flowTestChallenge(env.endpoint, EndpointFingerprint(env.endpoint, &env.cfg), env.server.URL+"/stale-prm", []string{"old:scope"}, []string{"daemon:admin"}, transportTestNow.Add(-2*time.Minute))
		saveFlowTestChallenge(t, env.store, old)

		auth := NewAuthenticator(env.store, env.server.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, env.endpoint, env.cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		transportWarmUp(t, client, env.endpoint)

		challenge := transportMustLoadChallenge(t, env.store, env.endpoint)
		if challenge.ResourceMetadataURL != env.server.URL+"/prm" {
			t.Fatalf("challenge metadata URL = %q, want refreshed %q", challenge.ResourceMetadataURL, env.server.URL+"/prm")
		}
		if !slices.Equal(challenge.Scopes, []string{"old:scope", "files:read", "files:write"}) {
			t.Fatalf("challenge scopes = %v, want merged scopes", challenge.Scopes)
		}
		if !slices.Equal(challenge.RequiredScopes, []string{"daemon:admin"}) {
			t.Fatalf("challenge required scopes = %v, want preserved [daemon:admin]", challenge.RequiredScopes)
		}
		if !challenge.ObservedAt.Equal(transportTestNow) {
			t.Fatalf("challenge observed at = %v, want refreshed %v", challenge.ObservedAt, transportTestNow)
		}

		// A second cold attach moments later with identical metadata keeps the
		// credential fingerprint stable instead of churning ObservedAt.
		fpBefore, err := env.store.CredentialFingerprint(env.endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint before: %v", err)
		}
		repeatColdAttach := func(at time.Time) {
			t.Helper()
			env.script.handle("/mcp",
				transportChallengeResponse(env.server.URL+"/prm", "", "files:read files:write"),
				transportOKResponse(),
			)
			env.server.mu.Lock()
			env.server.served["/mcp"] = 0
			env.server.mu.Unlock()
			env.server.ResetRequests()
			auth.Now = func() time.Time { return at }
			nextClient, err := auth.NewHTTPClient(nil, env.endpoint, env.cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			transportWarmUp(t, nextClient, env.endpoint)
			if got := len(env.server.RequestsAt("/mcp")); got != 2 {
				t.Fatalf("cold attach /mcp requests = %d, want 2", got)
			}
		}
		repeatColdAttach(transportTestNow.Add(time.Second))
		fpAfter, err := env.store.CredentialFingerprint(env.endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint after: %v", err)
		}
		if fpAfter != fpBefore {
			t.Fatalf("fresh identical cold attach churned CredentialFingerprint (%s -> %s)", fpBefore, fpAfter)
		}

		// Once the identical challenge ages past half the flow TTL, cold attach
		// refreshes ObservedAt so the live record does not expire prematurely.
		agingNow := transportTestNow.Add(defaultFlowTTL/2 + time.Second)
		repeatColdAttach(agingNow)
		refreshed := transportMustLoadChallenge(t, env.store, env.endpoint)
		if !refreshed.ObservedAt.Equal(agingNow) {
			t.Fatalf("aging challenge ObservedAt = %v, want refreshed %v", refreshed.ObservedAt, agingNow)
		}
	})

	t.Run("anonymous endpoint success skips metadata preflight", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		script.handle("/mcp", transportOKResponse())
		seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		response, err := client.Get(endpoint)
		if err != nil {
			t.Fatalf("GET %s: %v", endpoint, err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
		}
		transportReadAllAndClose(t, response)

		requests := server.Requests()
		if len(requests) != 1 || requests[0].Path != "/mcp" {
			t.Fatalf("requests = %v, want only /mcp", server.RequestPaths())
		}
		if got := requests[0].Header.Get("Authorization"); got != "" {
			t.Fatalf("anonymous request Authorization = %q, want empty", got)
		}
		if _, found, err := store.LoadChallenge(endpoint); err != nil {
			t.Fatalf("LoadChallenge: %v", err)
		} else if found {
			t.Fatal("unexpected challenge record after anonymous success")
		}
	})

	t.Run("no usable token records challenge and returns needs auth", func(t *testing.T) {
		t.Parallel()
		env := newTransportTestEnv(t)
		env.script.handle("/mcp", transportChallengeResponse(env.server.URL+"/prm", "", "files:read files:write"))

		client := transportNewClientWithNow(t, env.store, env.server.Client, env.endpoint, env.cfg, transportTestNow)
		response, err := client.Get(env.endpoint)
		if response != nil {
			_ = response.Body.Close()
		}
		authErr := requireAuthErrorKind(t, err, ErrKindNeedsAuth)
		if authErr.Issuer != env.server.URL {
			t.Fatalf("error issuer = %q, want %q", authErr.Issuer, env.server.URL)
		}
		if authErr.Resource != env.endpoint {
			t.Fatalf("error resource = %q, want %q", authErr.Resource, env.endpoint)
		}
		if !slices.Equal(authErr.Scopes, []string{"files:read", "files:write"}) {
			t.Fatalf("error scopes = %v, want challenge scopes", authErr.Scopes)
		}

		mcpRequests := env.server.RequestsAt("/mcp")
		if len(mcpRequests) != 1 || mcpRequests[0].Header.Get("Authorization") != "" {
			t.Fatalf("/mcp requests = %+v, want 1 anonymous request", mcpRequests)
		}
		if len(env.server.RequestsAt("/prm")) != 1 || len(env.server.RequestsAt("/.well-known/oauth-authorization-server")) != 1 {
			t.Fatalf("discovery requests = %v, want 1 PRM and 1 AS metadata", env.server.RequestPaths())
		}

		challenge := transportMustLoadChallenge(t, env.store, env.endpoint)
		if challenge.Endpoint != env.endpoint {
			t.Fatalf("challenge endpoint = %q, want %q", challenge.Endpoint, env.endpoint)
		}
		if want := EndpointFingerprint(env.endpoint, &env.cfg); challenge.ConfigFingerprint != want {
			t.Fatalf("challenge fingerprint = %q, want %q", challenge.ConfigFingerprint, want)
		}
		if challenge.ResourceMetadataURL != env.server.URL+"/prm" {
			t.Fatalf("challenge metadata URL = %q, want %q", challenge.ResourceMetadataURL, env.server.URL+"/prm")
		}
		if !slices.Equal(challenge.Scopes, []string{"files:read", "files:write"}) {
			t.Fatalf("challenge scopes = %v, want challenge scopes", challenge.Scopes)
		}
		if !challenge.ObservedAt.Equal(transportTestNow) {
			t.Fatalf("challenge observed at = %v, want %v", challenge.ObservedAt, transportTestNow)
		}
	})

	t.Run("stored record with mismatched resource is not attached", func(t *testing.T) {
		t.Parallel()
		env := newTransportTestEnv(t)
		env.script.handle("/mcp", transportChallengeResponse(env.server.URL+"/prm", "", "files:read"))
		seedTransportTokenWithResource(t, env.store, env.server.URL, env.endpoint, env.endpoint+"-other-resource", transportTestAccessToken, transportTestRefreshToken)

		client := transportNewClient(t, env.store, env.server.Client, env.endpoint, env.cfg)
		response, err := client.Get(env.endpoint)
		if response != nil {
			_ = response.Body.Close()
		}
		requireAuthErrorKind(t, err, ErrKindNeedsAuth)
		mcpRequests := env.server.RequestsAt("/mcp")
		if len(mcpRequests) != 1 || mcpRequests[0].Header.Get("Authorization") != "" {
			t.Fatalf("/mcp requests = %+v, want 1 anonymous request", mcpRequests)
		}
	})

	t.Run("unknown-length body is buffered and replayed on retry", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
		)
		seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		payload := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
		request, err := http.NewRequest(http.MethodPost, endpoint, io.NopCloser(strings.NewReader(payload)))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if request.GetBody != nil {
			t.Fatal("test request unexpectedly has GetBody")
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("POST: %v", err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
		}
		transportReadAllAndClose(t, response)

		mcpRequests := server.RequestsAt("/mcp")
		if len(mcpRequests) != 2 {
			t.Fatalf("/mcp request count = %d, want 2", len(mcpRequests))
		}
		if got := mcpRequests[0].Header.Get("Authorization"); got != "" {
			t.Fatalf("first request Authorization = %q, want empty", got)
		}
		if got := mcpRequests[1].Header.Get("Authorization"); got != "Bearer "+transportTestAccessToken {
			t.Fatalf("retried request Authorization = %q, want stored bearer", got)
		}
		for i, request := range mcpRequests {
			if got := string(request.Body); got != payload {
				t.Fatalf("/mcp request %d body = %q, want %q", i, got, payload)
			}
		}
	})

	t.Run("oversized unknown-length body is not retried", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
		)
		seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)

		payload := bytes.Repeat([]byte("x"), maxReplayRequestBodyBytes+1)
		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		request, err := http.NewRequest(http.MethodPost, endpoint, io.NopCloser(bytes.NewReader(payload)))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		response, err := client.Do(request)
		if response != nil {
			_ = response.Body.Close()
		}
		requireAuthErrorKind(t, err)
		mcpRequests := server.RequestsAt("/mcp")
		if len(mcpRequests) != 1 {
			t.Fatalf("/mcp request count = %d, want 1 (no retry)", len(mcpRequests))
		}
		if got := len(mcpRequests[0].Body); got != len(payload) {
			t.Fatalf("received body length = %d, want %d", got, len(payload))
		}
	})

	t.Run("replayable GetBody is preserved on outgoing requests", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
		)
		seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)

		payload := `{"jsonrpc":"2.0","id":2,"method":"ping"}`
		baseTransport := server.Client.Transport
		var observedAttempts int
		wrappedBase := *server.Client
		wrappedBase.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/mcp" {
				observedAttempts++
				if req.GetBody == nil {
					return nil, fmt.Errorf("attempt %d: outgoing request lost GetBody", observedAttempts)
				}
				cloneBody, err := req.GetBody()
				if err != nil {
					return nil, fmt.Errorf("attempt %d: GetBody: %w", observedAttempts, err)
				}
				got, err := io.ReadAll(cloneBody)
				_ = cloneBody.Close()
				if err != nil {
					return nil, fmt.Errorf("attempt %d: read GetBody: %w", observedAttempts, err)
				}
				if string(got) != payload {
					return nil, fmt.Errorf("attempt %d: GetBody payload = %q, want %q", observedAttempts, string(got), payload)
				}
			}
			return baseTransport.RoundTrip(req)
		})

		auth := NewAuthenticator(store, server.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(&wrappedBase, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		request, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(payload))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		response, err := client.Do(request)
		if err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("POST = (%v, %v), want 200 OK", response, err)
		}
		transportReadAllAndClose(t, response)
		if observedAttempts != 2 {
			t.Fatalf("observed /mcp attempts = %d, want 2", observedAttempts)
		}
	})
}

func TestAuthenticator_ColdConnectUnknownLengthRequestBody(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		payload       func() []byte
		wantReplay    bool
		wantFirstAuth string
		wantRetryAuth string
	}{
		{
			name:          "unknown-length body is buffered and replayed on retry",
			payload:       func() []byte { return []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`) },
			wantReplay:    true,
			wantFirstAuth: "",
			wantRetryAuth: "Bearer stored-access-token",
		},
		{
			name:    "oversized unknown-length body is not retried",
			payload: func() []byte { return bytes.Repeat([]byte("x"), maxReplayRequestBodyBytes+1) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTransportTestEnv(t)
			store, server, script, endpoint, cfg := env.store, env.server, env.script, env.endpoint, env.cfg
			script.handle("/mcp",
				transportChallengeResponse(server.URL+"/prm", "", "files:read"),
				transportOKResponse(),
			)
			seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)

			client := transportNewClient(t, store, server.Client, endpoint, cfg)
			payload := tc.payload()
			request, err := http.NewRequest(http.MethodPost, endpoint, io.NopCloser(bytes.NewReader(payload)))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			if tc.wantReplay && request.GetBody != nil {
				t.Fatal("test request unexpectedly has GetBody")
			}
			response, err := client.Do(request)
			if tc.wantReplay {
				if err != nil {
					t.Fatalf("POST: %v", err)
				}
				if response.StatusCode != http.StatusOK {
					t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
				}
				transportReadAllAndClose(t, response)

				mcpRequests := server.RequestsAt("/mcp")
				if len(mcpRequests) != 2 {
					t.Fatalf("/mcp request count = %d, want 2", len(mcpRequests))
				}
				if got := mcpRequests[0].Header.Get("Authorization"); got != tc.wantFirstAuth {
					t.Fatalf("first request Authorization = %q, want %q", got, tc.wantFirstAuth)
				}
				if got := mcpRequests[1].Header.Get("Authorization"); got != tc.wantRetryAuth {
					t.Fatalf("retried request Authorization = %q, want %q", got, tc.wantRetryAuth)
				}
				for i, request := range mcpRequests {
					if got := string(request.Body); got != string(payload) {
						t.Fatalf("/mcp request %d body = %q, want %q", i, got, string(payload))
					}
				}
				return
			}
			if response != nil {
				_ = response.Body.Close()
			}
			requireAuthErrorKind(t, err)
			mcpRequests := server.RequestsAt("/mcp")
			if len(mcpRequests) != 1 {
				t.Fatalf("/mcp request count = %d, want 1 (no retry)", len(mcpRequests))
			}
			if got := len(mcpRequests[0].Body); got != len(payload) {
				t.Fatalf("received body length = %d, want %d", got, len(payload))
			}
		})
	}
}

type closeTrackingRoundTripper struct {
	closed int
}

func (c *closeTrackingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func (c *closeTrackingRoundTripper) CloseIdleConnections() {
	c.closed++
}

func TestAuthenticator_CloseIdleConnectionsForwarded(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	auth := NewAuthenticator(store, nil)

	tracker := &closeTrackingRoundTripper{}
	client, err := auth.NewHTTPClient(&http.Client{Transport: tracker}, transportRedirectEndpoint, transportTestConfig(), ClientOptions{})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	client.CloseIdleConnections()
	if tracker.closed != 1 {
		t.Fatalf("CloseIdleConnections count = %d, want 1", tracker.closed)
	}
	plain, err := auth.NewHTTPClient(&http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, nil })}, transportRedirectEndpoint, transportTestConfig(), ClientOptions{})
	if err != nil {
		t.Fatalf("NewHTTPClient(plain): %v", err)
	}
	plain.CloseIdleConnections()
}

func TestAuthenticator_ColdConnectRefreshesSecond401(t *testing.T) {
	t.Parallel()

	methods := []struct {
		method  string
		payload string
	}{
		{method: http.MethodPost, payload: `{"jsonrpc":"2.0","id":1,"method":"ping"}`},
		{method: http.MethodGet},
		{method: http.MethodDelete},
	}
	for _, tc := range methods {
		t.Run("second 401 refreshes once and retries/"+tc.method, func(t *testing.T) {
			t.Parallel()
			env := newTransportTestEnv(t)
			env.script.handle("/mcp",
				transportChallengeResponse(env.server.URL+"/prm", "", "files:read"),
				transportChallengeResponse(env.server.URL+"/prm", "", "files:read"),
				transportOKResponse(),
			)
			env.script.handleJSON("/token", flowTestTokenSuccess(transportTestRefreshed, transportTestRotated, "files:read files:write"))
			seedTransportToken(t, env.store, env.server.URL, env.endpoint, transportTestAccessToken, transportTestRefreshToken)

			client := transportNewClient(t, env.store, env.server.Client, env.endpoint, env.cfg)
			var body io.Reader
			if tc.payload != "" {
				body = strings.NewReader(tc.payload)
			}
			request, err := http.NewRequest(tc.method, env.endpoint, body)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			response, err := client.Do(request)
			if err != nil {
				t.Fatalf("%s %s: %v", tc.method, env.endpoint, err)
			}
			if response.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want %d (body %q)", response.StatusCode, http.StatusOK, transportReadAllAndClose(t, response))
			}
			transportReadAllAndClose(t, response)

			wantPaths := []string{"/mcp", "/prm", "/.well-known/oauth-authorization-server", "/mcp", "/token", "/mcp"}
			if paths := env.server.RequestPaths(); !slices.Equal(paths, wantPaths) {
				t.Fatalf("request paths = %v, want %v", paths, wantPaths)
			}
			mcpRequests := env.server.RequestsAt("/mcp")
			wantAuth := []string{"", "Bearer " + transportTestAccessToken, "Bearer " + transportTestRefreshed}
			for i, want := range wantAuth {
				if got := mcpRequests[i].Header.Get("Authorization"); got != want {
					t.Fatalf("/mcp request %d Authorization = %q, want %q", i, got, want)
				}
				if mcpRequests[i].Method != tc.method {
					t.Fatalf("/mcp request %d method = %q, want %q", i, mcpRequests[i].Method, tc.method)
				}
				if tc.payload != "" {
					if got := string(mcpRequests[i].Body); got != tc.payload {
						t.Fatalf("/mcp request %d body = %q, want %q", i, got, tc.payload)
					}
				}
			}
			if len(env.server.RequestsAt("/token")) != 1 {
				t.Fatalf("/token request count = %d, want 1", len(env.server.RequestsAt("/token")))
			}
			record := transportMustLoadToken(t, env.store, env.server.URL, env.endpoint)
			if record.AccessToken != transportTestRefreshed {
				t.Fatalf("stored access token = %q, want %q", record.AccessToken, transportTestRefreshed)
			}
		})
	}

	t.Run("refresh failure returns typed auth error without further retry", func(t *testing.T) {
		t.Parallel()
		env := newTransportTestEnv(t)
		env.script.handle("/mcp",
			transportChallengeResponse(env.server.URL+"/prm", "", "files:read"),
			transportChallengeResponse(env.server.URL+"/prm", "", "files:read"),
		)
		env.script.handle("/token", oauthScriptResponse{
			Status: http.StatusBadRequest,
			JSON:   map[string]any{"error": "invalid_grant"},
		})
		seedTransportToken(t, env.store, env.server.URL, env.endpoint, transportTestAccessToken, transportTestRefreshToken)

		client := transportNewClient(t, env.store, env.server.Client, env.endpoint, env.cfg)
		request, err := http.NewRequest(http.MethodPost, env.endpoint, strings.NewReader(`{"id":1}`))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		response, err := client.Do(request)
		if response != nil {
			_ = response.Body.Close()
		}
		requireAuthErrorKind(t, err, ErrKindReauthRequired, ErrKindNeedsAuth)
		if got := len(env.server.RequestsAt("/mcp")); got != 2 {
			t.Fatalf("/mcp request count = %d, want 2", got)
		}
		if got := len(env.server.RequestsAt("/token")); got != 1 {
			t.Fatalf("/token request count = %d, want 1", got)
		}
		challenge := transportMustLoadChallenge(t, env.store, env.endpoint)
		if want := EndpointFingerprint(env.endpoint, &env.cfg); challenge.ConfigFingerprint != want {
			t.Fatalf("challenge fingerprint = %q, want %q", challenge.ConfigFingerprint, want)
		}
	})
}

func TestAuthenticator_InsufficientScopeNoRetry(t *testing.T) {
	t.Parallel()

	t.Run("presented token forbidden records pending scopes without retry", func(t *testing.T) {
		t.Parallel()
		env := newTransportTestEnv(t)
		store, server, script, endpoint, cfg := env.store, env.server, env.script, env.endpoint, env.cfg
		issuer := server.URL
		script.handle("/mcp",
			transportChallengeResponse(issuer+"/prm", "", "files:read"),
			transportOKResponse(),
			transportForbiddenResponse(issuer+"/prm", "insufficient_scope", "files:write"),
			transportForbiddenResponse(issuer+"/prm", "", "files:admin"),
			transportOKResponse(),
		)
		seedTransportToken(t, store, issuer, endpoint, transportTestAccessToken, transportTestRefreshToken)

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		transportWarmUp(t, client, endpoint)

		first, err := client.Get(endpoint)
		if first != nil {
			_ = first.Body.Close()
		}
		firstErr := requireAuthErrorKind(t, err, ErrKindInsufficientScope)
		if !slices.Equal(firstErr.Scopes, []string{"files:write"}) {
			t.Fatalf("error scopes = %v, want [files:write]", firstErr.Scopes)
		}
		if firstErr.Issuer != issuer {
			t.Fatalf("error issuer = %q, want %q", firstErr.Issuer, issuer)
		}
		if got := len(server.RequestsAt("/mcp")); got != 3 {
			t.Fatalf("/mcp request count after first 403 = %d, want 3 (no retry)", got)
		}
		record := transportMustLoadToken(t, store, issuer, endpoint)
		if !slices.Equal(record.PendingRequiredScopes, []string{"files:write"}) {
			t.Fatalf("pending scopes = %v, want [files:write]", record.PendingRequiredScopes)
		}
		if record.AccessToken != transportTestAccessToken {
			t.Fatalf("access token = %q, want unchanged %q", record.AccessToken, transportTestAccessToken)
		}
		challenge := transportMustLoadChallenge(t, store, endpoint)
		if !slices.Equal(challenge.Scopes, []string{"files:read"}) {
			t.Fatalf("challenge scopes = %v, want preserved [files:read]", challenge.Scopes)
		}
		if !slices.Equal(challenge.RequiredScopes, []string{"files:write"}) {
			t.Fatalf("challenge required scopes = %v, want [files:write]", challenge.RequiredScopes)
		}

		second, err := client.Get(endpoint)
		if second != nil {
			_ = second.Body.Close()
		}
		secondErr := requireAuthErrorKind(t, err, ErrKindInsufficientScope)
		if !slices.Equal(secondErr.Scopes, []string{"files:admin"}) {
			t.Fatalf("error scopes = %v, want [files:admin]", secondErr.Scopes)
		}
		if got := len(server.RequestsAt("/mcp")); got != 4 {
			t.Fatalf("/mcp request count after second 403 = %d, want 4 (no retry)", got)
		}
		record = transportMustLoadToken(t, store, issuer, endpoint)
		if !slices.Equal(record.PendingRequiredScopes, []string{"files:write", "files:admin"}) {
			t.Fatalf("pending scopes = %v, want merged scopes", record.PendingRequiredScopes)
		}
		challenge = transportMustLoadChallenge(t, store, endpoint)
		if !slices.Equal(challenge.RequiredScopes, []string{"files:write", "files:admin"}) {
			t.Fatalf("challenge required scopes after second 403 = %v, want union [files:write files:admin]", challenge.RequiredScopes)
		}

		granted, err := client.Get(endpoint)
		if err != nil {
			t.Fatalf("granted GET: %v", err)
		}
		if granted.StatusCode != http.StatusOK {
			t.Fatalf("granted status = %d, want %d", granted.StatusCode, http.StatusOK)
		}
		transportReadAllAndClose(t, granted)
		if got := len(server.RequestsAt("/mcp")); got != 5 {
			t.Fatalf("/mcp request count after granted call = %d, want 5", got)
		}
		mcpRequests := server.RequestsAt("/mcp")
		if got := mcpRequests[4].Header.Get("Authorization"); got != "Bearer "+transportTestAccessToken {
			t.Fatalf("granted call Authorization = %q, want stored token", got)
		}
		if got := len(server.RequestsAt("/token")); got != 0 {
			t.Fatalf("/token request count = %d, want 0", got)
		}
	})

	t.Run("cold forbidden without stored token records challenge", func(t *testing.T) {
		t.Parallel()
		env := newTransportTestEnv(t)
		store, server, script, endpoint, cfg := env.store, env.server, env.script, env.endpoint, env.cfg
		script.handle("/mcp", transportForbiddenResponse(server.URL+"/prm", "insufficient_scope", "files:write"))

		client := transportNewClientWithNow(t, store, server.Client, endpoint, cfg, transportTestNow)
		response, err := client.Get(endpoint)
		if response != nil {
			_ = response.Body.Close()
		}
		authErr := requireAuthErrorKind(t, err, ErrKindInsufficientScope)
		if !slices.Equal(authErr.Scopes, []string{"files:write"}) {
			t.Fatalf("error scopes = %v, want [files:write]", authErr.Scopes)
		}
		if got := len(server.RequestsAt("/mcp")); got != 1 {
			t.Fatalf("/mcp request count = %d, want 1 (no retry)", got)
		}
		challenge := transportMustLoadChallenge(t, store, endpoint)
		if !slices.Equal(challenge.RequiredScopes, []string{"files:write"}) {
			t.Fatalf("challenge required scopes = %v, want [files:write]", challenge.RequiredScopes)
		}
		if len(challenge.Scopes) != 0 {
			t.Fatalf("challenge scopes = %v, want empty for insufficient_scope", challenge.Scopes)
		}
		if challenge.ResourceMetadataURL != server.URL+"/prm" {
			t.Fatalf("challenge metadata URL = %q, want %q", challenge.ResourceMetadataURL, server.URL+"/prm")
		}
		if want := EndpointFingerprint(endpoint, &cfg); challenge.ConfigFingerprint != want {
			t.Fatalf("challenge fingerprint = %q, want %q", challenge.ConfigFingerprint, want)
		}
		if !challenge.ObservedAt.Equal(transportTestNow) {
			t.Fatalf("challenge observed at = %v, want %v", challenge.ObservedAt, transportTestNow)
		}
	})

	t.Run("cold anonymous forbidden with stored token records challenge without modifying unpresented token or retrying", func(t *testing.T) {
		t.Parallel()
		env := newTransportTestEnv(t)
		store, server, script, endpoint, cfg := env.store, env.server, env.script, env.endpoint, env.cfg
		issuer := server.URL
		script.handle("/mcp",
			transportForbiddenResponse(server.URL+"/prm", "", "files:admin"),
			transportOKResponse(),
		)
		seeded := seedTransportToken(t, store, issuer, endpoint, transportTestAccessToken, transportTestRefreshToken)
		seeded.RequestedScopes = []string{"files:read", "files:admin"}
		saveStoreTestToken(t, store, seeded)

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		response, err := client.Get(endpoint)
		if response != nil {
			_ = response.Body.Close()
		}
		authErr := requireAuthErrorKind(t, err, ErrKindInsufficientScope)
		if !slices.Equal(authErr.Scopes, []string{"files:admin"}) {
			t.Fatalf("error scopes = %v, want [files:admin]", authErr.Scopes)
		}
		mcpRequests := server.RequestsAt("/mcp")
		if len(mcpRequests) != 1 {
			t.Fatalf("/mcp request count = %d, want 1 (no retry)", len(mcpRequests))
		}
		if got := mcpRequests[0].Header.Get("Authorization"); got != "" {
			t.Fatalf("cold request Authorization = %q, want empty", got)
		}
		record := transportMustLoadToken(t, store, issuer, endpoint)
		if len(record.PendingRequiredScopes) != 0 {
			t.Fatalf("unpresented token pending scopes = %v, want empty", record.PendingRequiredScopes)
		}
		if len(record.DeniedScopeSets) != 0 {
			t.Fatalf("unpresented token denied scope sets = %v, want empty", record.DeniedScopeSets)
		}
		if record.AccessToken != transportTestAccessToken {
			t.Fatalf("access token = %q, want unchanged %q", record.AccessToken, transportTestAccessToken)
		}
		// Follow-up request must not attach the unpresented token without a 401.
		nextResp, nextErr := client.Get(endpoint)
		if nextErr != nil {
			t.Fatalf("follow-up GET: %v", nextErr)
		}
		transportReadAllAndClose(t, nextResp)
		mcpRequests = server.RequestsAt("/mcp")
		if len(mcpRequests) != 2 || mcpRequests[1].Header.Get("Authorization") != "" {
			t.Fatalf("follow-up /mcp Authorization = %q, want empty (unpresented token must not be bound by cold 403)", mcpRequests[len(mcpRequests)-1].Header.Get("Authorization"))
		}
		challenge := transportMustLoadChallenge(t, store, endpoint)
		if len(challenge.Scopes) != 0 {
			t.Fatalf("challenge scopes = %v, want empty for insufficient_scope", challenge.Scopes)
		}
		if !slices.Equal(challenge.RequiredScopes, []string{"files:admin"}) {
			t.Fatalf("challenge required scopes = %v, want [files:admin]", challenge.RequiredScopes)
		}
	})

	t.Run("insufficient_scope preserves live challenge resource metadata", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		issuer := server.URL
		cfg := transportTestConfig()
		script.handleJSON("/.well-known/oauth-protected-resource/mcp", flowTestProtectedResource(endpoint, []string{"files:read", "files:write"}, issuer))
		script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadata(issuer))
		script.handle("/mcp",
			oauthScriptResponse{
				Status:  http.StatusUnauthorized,
				Headers: map[string]string{"WWW-Authenticate": "Bearer"},
			},
			transportOKResponse(),
			oauthScriptResponse{
				Status:  http.StatusForbidden,
				Headers: map[string]string{"WWW-Authenticate": `Bearer error="insufficient_scope", scope="files:write"`},
			},
		)
		seedTransportToken(t, store, issuer, endpoint, transportTestAccessToken, transportTestRefreshToken)
		existing := flowTestChallenge(endpoint, EndpointFingerprint(endpoint, &cfg), server.URL+"/custom-prm", []string{"files:read"}, nil, transportTestNow.Add(-time.Minute))
		saveFlowTestChallenge(t, store, existing)

		client := transportNewClientWithNow(t, store, server.Client, endpoint, cfg, transportTestNow)
		transportWarmUp(t, client, endpoint)

		response, err := client.Get(endpoint)
		if response != nil {
			_ = response.Body.Close()
		}
		requireAuthErrorKind(t, err, ErrKindInsufficientScope)
		challenge := transportMustLoadChallenge(t, store, endpoint)
		if challenge.ResourceMetadataURL != server.URL+"/custom-prm" {
			t.Fatalf("challenge metadata URL = %q, want preserved %q", challenge.ResourceMetadataURL, server.URL+"/custom-prm")
		}
		if !slices.Equal(challenge.Scopes, []string{"files:read"}) {
			t.Fatalf("challenge scopes = %v, want preserved [files:read]", challenge.Scopes)
		}
		if !slices.Equal(challenge.RequiredScopes, []string{"files:write"}) {
			t.Fatalf("challenge required scopes = %v, want [files:write]", challenge.RequiredScopes)
		}
		if want := EndpointFingerprint(endpoint, &cfg); challenge.ConfigFingerprint != want {
			t.Fatalf("challenge fingerprint = %q, want %q", challenge.ConfigFingerprint, want)
		}
		if !challenge.ObservedAt.Equal(transportTestNow) {
			t.Fatalf("challenge observed at = %v, want %v", challenge.ObservedAt, transportTestNow)
		}
	})
}

func TestAuthenticator_GETAndDELETERetryErrorTypes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		mcpResponses func(serverURL string) []oauthScriptResponse
		wantKinds    []AuthErrorKind
		verify       func(t *testing.T, env transportTestEnv, client *http.Client, authErr *AuthError)
	}{
		{
			name: "second 401 is typed not plain status text",
			mcpResponses: func(serverURL string) []oauthScriptResponse {
				return []oauthScriptResponse{
					transportChallengeResponse(serverURL+"/prm", "", "files:read"),
					transportChallengeResponse(serverURL+"/prm", "", "files:read"),
					transportChallengeResponse(serverURL+"/prm", "", "files:read"),
				}
			},
			wantKinds: []AuthErrorKind{ErrKindReauthRequired, ErrKindNeedsAuth},
			verify: func(t *testing.T, env transportTestEnv, client *http.Client, _ *AuthError) {
				if got := len(env.server.RequestsAt("/mcp")); got != 3 {
					t.Fatalf("/mcp request count = %d, want 3 (bounded)", got)
				}
				if got := len(env.server.RequestsAt("/token")); got != 1 {
					t.Fatalf("/token request count = %d, want 1", got)
				}
				record := transportMustLoadToken(t, env.store, env.server.URL, env.endpoint)
				if record.State != TokenStateReauthRequired {
					t.Fatalf("stored token state = %q, want %q", record.State, TokenStateReauthRequired)
				}

				followUp, err := client.Get(env.endpoint)
				if followUp != nil {
					_ = followUp.Body.Close()
				}
				requireAuthErrorKind(t, err, ErrKindReauthRequired)
				if got := len(env.server.RequestsAt("/token")); got != 1 {
					t.Fatalf("/token request count after follow-up = %d, want 1", got)
				}
				if got := len(env.server.RequestsAt("/mcp")); got != 3 {
					t.Fatalf("/mcp request count after cleared-client follow-up = %d, want 3 (fenced without hitting wire)", got)
				}

				// A fresh client seeing the persisted reauth_required record sends one
				// cold request and fails without retrying or refreshing.
				freshClient := transportNewClient(t, env.store, env.server.Client, env.endpoint, env.cfg)
				freshResp, err := freshClient.Get(env.endpoint)
				if freshResp != nil {
					_ = freshResp.Body.Close()
				}
				requireAuthErrorKind(t, err, ErrKindReauthRequired)
				if got := len(env.server.RequestsAt("/token")); got != 1 {
					t.Fatalf("/token request count after fresh client = %d, want 1", got)
				}
				if got := len(env.server.RequestsAt("/mcp")); got != 4 {
					t.Fatalf("/mcp request count after fresh client = %d, want 4 (no retry)", got)
				}
			},
		},
		{
			name: "second 403 is typed insufficient scope without retry",
			mcpResponses: func(serverURL string) []oauthScriptResponse {
				return []oauthScriptResponse{
					transportChallengeResponse(serverURL+"/prm", "", "files:read"),
					transportChallengeResponse(serverURL+"/prm", "", "files:read"),
					transportForbiddenResponse(serverURL+"/prm", "insufficient_scope", "files:admin"),
				}
			},
			wantKinds: []AuthErrorKind{ErrKindInsufficientScope},
			verify: func(t *testing.T, env transportTestEnv, _ *http.Client, authErr *AuthError) {
				if !slices.Equal(authErr.Scopes, []string{"files:admin"}) {
					t.Fatalf("error scopes = %v, want [files:admin]", authErr.Scopes)
				}
				if got := len(env.server.RequestsAt("/mcp")); got != 3 {
					t.Fatalf("/mcp request count = %d, want 3 (bounded)", got)
				}
				if got := len(env.server.RequestsAt("/token")); got != 1 {
					t.Fatalf("/token request count = %d, want 1", got)
				}
				record := transportMustLoadToken(t, env.store, env.server.URL, env.endpoint)
				if !slices.Equal(record.PendingRequiredScopes, []string{"files:admin"}) {
					t.Fatalf("pending scopes = %v, want [files:admin]", record.PendingRequiredScopes)
				}
				challenge := transportMustLoadChallenge(t, env.store, env.endpoint)
				if !slices.Equal(challenge.Scopes, []string{"files:read"}) {
					t.Fatalf("challenge scopes = %v, want preserved [files:read]", challenge.Scopes)
				}
				if !slices.Equal(challenge.RequiredScopes, []string{"files:admin"}) {
					t.Fatalf("challenge required scopes = %v, want [files:admin]", challenge.RequiredScopes)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTransportTestEnv(t)
			env.script.handle("/mcp", tc.mcpResponses(env.server.URL)...)
			env.script.handleJSON("/token", flowTestTokenSuccess(transportTestRefreshed, transportTestRotated, ""))
			seedTransportToken(t, env.store, env.server.URL, env.endpoint, transportTestAccessToken, transportTestRefreshToken)

			client := transportNewClient(t, env.store, env.server.Client, env.endpoint, env.cfg)
			response, err := client.Get(env.endpoint)
			if response != nil {
				_ = response.Body.Close()
			}
			authErr := requireAuthErrorKind(t, err, tc.wantKinds...)
			tc.verify(t, env, client, authErr)
		})
	}
}

func TestAuthenticator_GETAndDELETEFailedResponseBodyLifecycle(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		mcpResponses func(serverURL string) []oauthScriptResponse
		verify       func(t *testing.T, env transportTestEnv, tracking *transportTrackingTransport, response *http.Response, err error)
	}{
		{
			name: "failed responses are closed before retries and on terminal error",
			mcpResponses: func(serverURL string) []oauthScriptResponse {
				return []oauthScriptResponse{
					transportChallengeResponse(serverURL+"/prm", "", "files:read"),
					transportChallengeResponse(serverURL+"/prm", "", "files:read"),
					transportChallengeResponse(serverURL+"/prm", "", "files:read"),
				}
			},
			verify: func(t *testing.T, env transportTestEnv, tracking *transportTrackingTransport, response *http.Response, err error) {
				if response != nil {
					_ = response.Body.Close()
				}
				requireAuthErrorKind(t, err)

				entries := tracking.snapshot()
				mcpEntries := make([]transportTrackedEntry, 0, 3)
				for _, entry := range entries {
					if entry.path == "/mcp" {
						mcpEntries = append(mcpEntries, entry)
					}
				}
				if len(mcpEntries) != 3 {
					t.Fatalf("/mcp tracked responses = %d, want 3", len(mcpEntries))
				}
				for i, entry := range mcpEntries {
					if !entry.body.closed() {
						t.Fatalf("/mcp response %d body was not closed", i)
					}
				}
				for _, entry := range entries {
					if !entry.body.closed() {
						t.Fatalf("response body for %s was not closed", entry.path)
					}
				}
			},
		},
		{
			name: "successful request closes failed body and leaves final body open",
			mcpResponses: func(serverURL string) []oauthScriptResponse {
				return []oauthScriptResponse{
					transportChallengeResponse(serverURL+"/prm", "", "files:read"),
					transportOKResponse(),
				}
			},
			verify: func(t *testing.T, _ transportTestEnv, tracking *transportTrackingTransport, response *http.Response, err error) {
				if err != nil {
					t.Fatalf("GET: %v", err)
				}
				mcpEntries := func() []transportTrackedEntry {
					var found []transportTrackedEntry
					for _, entry := range tracking.snapshot() {
						if entry.path == "/mcp" {
							found = append(found, entry)
						}
					}
					return found
				}()
				if len(mcpEntries) != 2 {
					_ = response.Body.Close()
					t.Fatalf("/mcp tracked responses = %d, want 2", len(mcpEntries))
				}
				if !mcpEntries[0].body.closed() {
					_ = response.Body.Close()
					t.Fatal("failed 401 response body was not closed before retry")
				}
				if mcpEntries[1].body.closed() {
					_ = response.Body.Close()
					t.Fatal("final successful response body was closed before the caller")
				}
				transportReadAllAndClose(t, response)
				if !mcpEntries[1].body.closed() {
					t.Fatal("final response body was not closed by the caller")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTransportTestEnv(t)
			env.script.handle("/mcp", tc.mcpResponses(env.server.URL)...)
			env.script.handleJSON("/token", flowTestTokenSuccess(transportTestRefreshed, transportTestRotated, ""))
			seedTransportToken(t, env.store, env.server.URL, env.endpoint, transportTestAccessToken, transportTestRefreshToken)

			tracking := &transportTrackingTransport{base: env.server.Client.Transport}
			httpClient := &http.Client{Transport: tracking}
			auth := NewAuthenticator(env.store, httpClient)
			client, err := auth.NewHTTPClient(httpClient, env.endpoint, env.cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			response, err := client.Get(env.endpoint)
			tc.verify(t, env, tracking, response, err)
		})
	}
}

func TestAuthenticator_GETAndDELETERefreshAndTypedError(t *testing.T) {
	t.Parallel()

	t.Run("second 401 is typed not plain status text", func(t *testing.T) {
		t.Parallel()
		env := newTransportTestEnv(t)
		env.script.handle("/mcp",
			transportChallengeResponse(env.server.URL+"/prm", "", "files:read"),
			transportChallengeResponse(env.server.URL+"/prm", "", "files:read"),
			transportChallengeResponse(env.server.URL+"/prm", "", "files:read"),
		)
		env.script.handleJSON("/token", flowTestTokenSuccess(transportTestRefreshed, transportTestRotated, ""))
		seedTransportToken(t, env.store, env.server.URL, env.endpoint, transportTestAccessToken, transportTestRefreshToken)

		client := transportNewClient(t, env.store, env.server.Client, env.endpoint, env.cfg)
		response, err := client.Get(env.endpoint)
		if response != nil {
			_ = response.Body.Close()
		}
		requireAuthErrorKind(t, err, ErrKindReauthRequired, ErrKindNeedsAuth)
		if got := len(env.server.RequestsAt("/mcp")); got != 3 {
			t.Fatalf("/mcp request count = %d, want 3 (bounded)", got)
		}
		if got := len(env.server.RequestsAt("/token")); got != 1 {
			t.Fatalf("/token request count = %d, want 1", got)
		}
		record := transportMustLoadToken(t, env.store, env.server.URL, env.endpoint)
		if record.State != TokenStateReauthRequired {
			t.Fatalf("stored token state = %q, want %q", record.State, TokenStateReauthRequired)
		}

		followUp, err := client.Get(env.endpoint)
		if followUp != nil {
			_ = followUp.Body.Close()
		}
		requireAuthErrorKind(t, err, ErrKindReauthRequired)
		if got := len(env.server.RequestsAt("/token")); got != 1 {
			t.Fatalf("/token request count after follow-up = %d, want 1", got)
		}
		if got := len(env.server.RequestsAt("/mcp")); got != 3 {
			t.Fatalf("/mcp request count after cleared-client follow-up = %d, want 3 (fenced without hitting wire)", got)
		}

		// A fresh client seeing the persisted reauth_required record sends one
		// cold request and fails without retrying or refreshing.
		freshClient := transportNewClient(t, env.store, env.server.Client, env.endpoint, env.cfg)
		freshResp, err := freshClient.Get(env.endpoint)
		if freshResp != nil {
			_ = freshResp.Body.Close()
		}
		requireAuthErrorKind(t, err, ErrKindReauthRequired)
		if got := len(env.server.RequestsAt("/token")); got != 1 {
			t.Fatalf("/token request count after fresh client = %d, want 1", got)
		}
		if got := len(env.server.RequestsAt("/mcp")); got != 4 {
			t.Fatalf("/mcp request count after fresh client = %d, want 4 (no retry)", got)
		}
	})

	t.Run("second 403 is typed insufficient scope without retry", func(t *testing.T) {
		t.Parallel()
		env := newTransportTestEnv(t)
		env.script.handle("/mcp",
			transportChallengeResponse(env.server.URL+"/prm", "", "files:read"),
			transportChallengeResponse(env.server.URL+"/prm", "", "files:read"),
			transportForbiddenResponse(env.server.URL+"/prm", "insufficient_scope", "files:admin"),
		)
		env.script.handleJSON("/token", flowTestTokenSuccess(transportTestRefreshed, transportTestRotated, ""))
		seedTransportToken(t, env.store, env.server.URL, env.endpoint, transportTestAccessToken, transportTestRefreshToken)

		client := transportNewClient(t, env.store, env.server.Client, env.endpoint, env.cfg)
		response, err := client.Get(env.endpoint)
		if response != nil {
			_ = response.Body.Close()
		}
		authErr := requireAuthErrorKind(t, err, ErrKindInsufficientScope)
		if !slices.Equal(authErr.Scopes, []string{"files:admin"}) {
			t.Fatalf("error scopes = %v, want [files:admin]", authErr.Scopes)
		}
		if got := len(env.server.RequestsAt("/mcp")); got != 3 {
			t.Fatalf("/mcp request count = %d, want 3 (bounded)", got)
		}
		if got := len(env.server.RequestsAt("/token")); got != 1 {
			t.Fatalf("/token request count = %d, want 1", got)
		}
		record := transportMustLoadToken(t, env.store, env.server.URL, env.endpoint)
		if !slices.Equal(record.PendingRequiredScopes, []string{"files:admin"}) {
			t.Fatalf("pending scopes = %v, want [files:admin]", record.PendingRequiredScopes)
		}
		challenge := transportMustLoadChallenge(t, env.store, env.endpoint)
		if !slices.Equal(challenge.Scopes, []string{"files:read"}) {
			t.Fatalf("challenge scopes = %v, want preserved [files:read]", challenge.Scopes)
		}
		if !slices.Equal(challenge.RequiredScopes, []string{"files:admin"}) {
			t.Fatalf("challenge required scopes = %v, want [files:admin]", challenge.RequiredScopes)
		}
	})

	t.Run("failed responses are closed before retries and on terminal error", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
		)
		script.handleJSON("/token", flowTestTokenSuccess(transportTestRefreshed, transportTestRotated, ""))
		seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)

		baseClient := server.Client
		tracking := &transportTrackingTransport{base: baseClient.Transport}
		httpClient := &http.Client{Transport: tracking}
		auth := NewAuthenticator(store, httpClient)
		client, err := auth.NewHTTPClient(httpClient, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		response, err := client.Get(endpoint)
		if response != nil {
			_ = response.Body.Close()
		}
		requireAuthErrorKind(t, err)

		entries := tracking.snapshot()
		mcpEntries := make([]transportTrackedEntry, 0, 3)
		for _, entry := range entries {
			if entry.path == "/mcp" {
				mcpEntries = append(mcpEntries, entry)
			}
		}
		if len(mcpEntries) != 3 {
			t.Fatalf("/mcp tracked responses = %d, want 3", len(mcpEntries))
		}
		for i, entry := range mcpEntries {
			if !entry.body.closed() {
				t.Fatalf("/mcp response %d body was not closed", i)
			}
		}
		for _, entry := range entries {
			if !entry.body.closed() {
				t.Fatalf("response body for %s was not closed", entry.path)
			}
		}
	})

	t.Run("successful request closes failed body and leaves final body open", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
		)
		seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)

		baseClient := server.Client
		tracking := &transportTrackingTransport{base: baseClient.Transport}
		httpClient := &http.Client{Transport: tracking}
		auth := NewAuthenticator(store, httpClient)
		client, err := auth.NewHTTPClient(httpClient, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		response, err := client.Get(endpoint)
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		mcpEntries := func() []transportTrackedEntry {
			var found []transportTrackedEntry
			for _, entry := range tracking.snapshot() {
				if entry.path == "/mcp" {
					found = append(found, entry)
				}
			}
			return found
		}()
		if len(mcpEntries) != 2 {
			_ = response.Body.Close()
			t.Fatalf("/mcp tracked responses = %d, want 2", len(mcpEntries))
		}
		if !mcpEntries[0].body.closed() {
			_ = response.Body.Close()
			t.Fatal("failed 401 response body was not closed before retry")
		}
		if mcpEntries[1].body.closed() {
			_ = response.Body.Close()
			t.Fatal("final successful response body was closed before the caller")
		}
		transportReadAllAndClose(t, response)
		if !mcpEntries[1].body.closed() {
			t.Fatal("final response body was not closed by the caller")
		}
	})
}

func TestAuthenticator_RedirectPolicy(t *testing.T) {
	t.Parallel()

	recorder := &transportRecorder{}
	downgradeRecorder := &transportRecorder{}
	downgradeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downgradeRecorder.add(r)
		writeTransportJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))
	t.Cleanup(downgradeServer.Close)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.add(r)
		switch r.URL.Path {
		case "/mcp":
			if r.Header.Get("Authorization") != "Bearer "+transportRedirectAccessTok {
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(transportRedirectIssuer+"/prm", "", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			writeTransportJSON(w, http.StatusOK, map[string]any{"ok": true})
		case "/prm":
			writeTransportJSON(w, http.StatusOK, map[string]any{
				"resource":              transportRedirectEndpoint,
				"authorization_servers": []string{transportRedirectIssuer},
				"scopes_supported":      []string{"files:read"},
			})
		case "/.well-known/oauth-authorization-server":
			writeTransportJSON(w, http.StatusOK, map[string]any{
				"issuer":                           transportRedirectIssuer,
				"authorization_endpoint":           transportRedirectIssuer + "/authorize",
				"token_endpoint":                   transportRedirectIssuer + "/token",
				"code_challenge_methods_supported": []string{"S256"},
			})
		case "/start-same":
			http.Redirect(w, r, transportRedirectIssuer+"/target-same", http.StatusFound)
		case "/start-sub":
			http.Redirect(w, r, "https://sub.example.com/target-sub", http.StatusFound)
		case "/start-sub-explicit":
			http.Redirect(w, r, "https://sub.example.com/target-sub-explicit", http.StatusFound)
		case "/start-port":
			http.Redirect(w, r, "https://example.com:8443/target-port", http.StatusFound)
		case "/start-sub-two":
			http.Redirect(w, r, "https://sub.example.com/hop-sub", http.StatusFound)
		case "/hop-sub":
			http.Redirect(w, r, "https://sub.example.com/target-sub-two", http.StatusFound)
		case "/start-port-two":
			http.Redirect(w, r, "https://example.com:8443/hop-port", http.StatusFound)
		case "/hop-port":
			http.Redirect(w, r, "https://example.com:8443/target-port-two", http.StatusFound)
		case "/start-bounce":
			http.Redirect(w, r, "https://sub.example.com/bounce", http.StatusFound)
		case "/bounce":
			http.Redirect(w, r, transportRedirectIssuer+"/target-bounce", http.StatusFound)
		case "/start-downgrade":
			http.Redirect(w, r, downgradeServer.URL+"/target-downgrade", http.StatusFound)
		case "/loop":
			http.Redirect(w, r, transportRedirectIssuer+"/loop", http.StatusFound)
		case "/target-same", "/target-sub", "/target-sub-explicit", "/target-port", "/target-sub-two", "/target-port-two", "/target-bounce":
			writeTransportJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	})
	tlsServer := httptest.NewTLSServer(handler)
	t.Cleanup(tlsServer.Close)

	baseTransport := tlsServer.Client().Transport.(*http.Transport).Clone()
	originalDial := baseTransport.DialContext
	baseTransport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == "example.com:8443" {
			addr = tlsServer.Listener.Addr().String()
		}
		return originalDial(ctx, network, addr)
	}
	base := &http.Client{Transport: baseTransport}
	originalBaseTransport := base.Transport

	store := newTestStore(t)
	cfg := transportTestConfig()
	seedTransportToken(t, store, transportRedirectIssuer, transportRedirectEndpoint, transportRedirectAccessTok, "redirect-refresh-token")
	auth := NewAuthenticator(store, base)
	client, err := auth.NewHTTPClient(base, transportRedirectEndpoint, cfg, ClientOptions{})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	if base.Transport != originalBaseTransport {
		t.Fatal("base client Transport was mutated")
	}
	if base.CheckRedirect != nil {
		t.Fatal("base client CheckRedirect was mutated")
	}
	if client == base {
		t.Fatal("NewHTTPClient returned the caller's base client")
	}
	if client.CheckRedirect == nil {
		t.Fatal("returned client has no CheckRedirect policy")
	}

	warm, err := client.Get(transportRedirectEndpoint)
	if err != nil {
		t.Fatalf("warm-up GET: %v", err)
	}
	if warm.StatusCode != http.StatusOK {
		t.Fatalf("warm-up status = %d, want %d", warm.StatusCode, http.StatusOK)
	}
	transportReadAllAndClose(t, warm)

	type redirectExpect struct {
		path string
		host string
		auth string
	}
	redirectCases := []struct {
		name         string
		startPath    string
		explicitAuth string
		expect       []redirectExpect
	}{
		{
			name:      "same-origin redirect keeps authorization",
			startPath: "/start-same",
			expect:    []redirectExpect{{path: "/target-same", auth: "Bearer " + transportRedirectAccessTok}},
		},
		{
			name:      "cross-port redirect strips authorization without re-adding credentials",
			startPath: "/start-port",
			expect: []redirectExpect{
				{path: "/start-port", auth: "Bearer " + transportRedirectAccessTok},
				{path: "/target-port", host: "example.com:8443"},
			},
		},
		{
			name:      "cross-subdomain redirect strips authorization without re-adding credentials",
			startPath: "/start-sub",
			expect: []redirectExpect{
				{path: "/start-sub", auth: "Bearer " + transportRedirectAccessTok},
				{path: "/target-sub", host: "sub.example.com"},
			},
		},
		{
			name:         "cross-origin redirect strips explicit authorization header",
			startPath:    "/start-sub-explicit",
			explicitAuth: "Bearer explicit-token",
			expect: []redirectExpect{
				{path: "/start-sub-explicit", auth: "Bearer explicit-token"},
				{path: "/target-sub-explicit"},
			},
		},
		{
			name:         "two-hop cross-subdomain redirect does not re-copy authorization",
			startPath:    "/start-sub-two",
			explicitAuth: "Bearer explicit-token",
			expect: []redirectExpect{
				{path: "/start-sub-two", auth: "Bearer explicit-token"},
				{path: "/hop-sub", host: "sub.example.com"},
				{path: "/target-sub-two", host: "sub.example.com"},
			},
		},
		{
			name:         "two-hop cross-port redirect does not re-copy authorization",
			startPath:    "/start-port-two",
			explicitAuth: "Bearer explicit-token",
			expect: []redirectExpect{
				{path: "/start-port-two", auth: "Bearer explicit-token"},
				{path: "/hop-port", host: "example.com:8443"},
				{path: "/target-port-two", host: "example.com:8443"},
			},
		},
		{
			name:      "cross-origin bounce-back redirect does not re-attach credentials",
			startPath: "/start-bounce",
			expect: []redirectExpect{
				{path: "/start-bounce", auth: "Bearer " + transportRedirectAccessTok},
				{path: "/bounce", host: "sub.example.com"},
				{path: "/target-bounce", host: "example.com"},
			},
		},
	}
	for _, tc := range redirectCases {
		t.Run(tc.name, func(t *testing.T) {
			recorder.reset()
			request, err := http.NewRequest(http.MethodGet, transportRedirectIssuer+tc.startPath, nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			if tc.explicitAuth != "" {
				request.Header.Set("Authorization", tc.explicitAuth)
			}
			response, err := client.Do(request)
			if err != nil {
				t.Fatalf("GET %s: %v", tc.startPath, err)
			}
			if response.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
			}
			transportReadAllAndClose(t, response)
			for _, exp := range tc.expect {
				got := recorder.requestsFor(exp.path)
				if len(got) != 1 {
					t.Fatalf("%s request count = %d, want 1", exp.path, len(got))
				}
				if exp.host != "" && got[0].host != exp.host {
					t.Fatalf("%s host = %q, want %q", exp.path, got[0].host, exp.host)
				}
				if got[0].authorization != exp.auth {
					t.Fatalf("%s Authorization = %q, want %q", exp.path, got[0].authorization, exp.auth)
				}
			}
		})
	}

	t.Run("HTTPS to HTTP downgrade is refused before emitting request", func(t *testing.T) {
		recorder.reset()
		response, err := client.Get(transportRedirectIssuer + "/start-downgrade")
		if response != nil {
			_ = response.Body.Close()
		}
		if err == nil {
			t.Fatal("expected downgrade redirect to be refused")
		}
		if got := len(downgradeRecorder.snapshot()); got != 0 {
			t.Fatalf("downgrade target received %d requests, want 0", got)
		}
	})

	t.Run("excessive redirects are refused", func(t *testing.T) {
		recorder.reset()
		response, err := client.Get(transportRedirectIssuer + "/loop")
		if response != nil {
			_ = response.Body.Close()
		}
		if err == nil {
			t.Fatal("expected redirect loop to be refused")
		}
		loops := recorder.requestsFor("/loop")
		if len(loops) == 0 {
			t.Fatal("expected at least one /loop request before refusing")
		}
		if len(loops) > 10 {
			t.Fatalf("/loop request count = %d, want <= 10", len(loops))
		}
	})
}

func TestAuthenticator_PerTransportTokenManagerHTTPClient(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	cfg := transportTestConfig()
	serverA, scriptA := newTransportOAuthServer(t)
	serverB, scriptB := newTransportOAuthServer(t)
	endpointA := serverA.URL + "/mcp"
	endpointB := serverB.URL + "/mcp"
	transportScriptMetadata(scriptA, serverA, endpointA, serverA.URL)
	transportScriptMetadata(scriptB, serverB, endpointB, serverB.URL)
	for _, pair := range []struct {
		script   *oauthScript
		server   *oauthTestServer
		endpoint string
		token    string
		refresh  string
	}{
		{scriptA, serverA, endpointA, "refreshed-a", "rotated-a"},
		{scriptB, serverB, endpointB, "refreshed-b", "rotated-b"},
	} {
		pair.script.handle("/mcp",
			transportChallengeResponse(pair.server.URL+"/prm", "", "files:read"),
			transportChallengeResponse(pair.server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
		)
		pair.script.handleJSON("/token", flowTestTokenSuccess(pair.token, pair.refresh, "files:read files:write"))
		seedTransportToken(t, store, pair.server.URL, pair.endpoint, transportTestAccessToken, transportTestRefreshToken)
	}

	markerA := &transportMarkingTransport{base: serverA.Client.Transport}
	markerB := &transportMarkingTransport{base: serverB.Client.Transport}
	baseA := &http.Client{Transport: markerA}
	baseB := &http.Client{Transport: markerB}
	auth := NewAuthenticator(store, nil)
	clientA, err := auth.NewHTTPClient(baseA, endpointA, cfg, ClientOptions{})
	if err != nil {
		t.Fatalf("NewHTTPClient A: %v", err)
	}
	clientB, err := auth.NewHTTPClient(baseB, endpointB, cfg, ClientOptions{})
	if err != nil {
		t.Fatalf("NewHTTPClient B: %v", err)
	}

	for _, call := range []struct {
		name     string
		client   *http.Client
		endpoint string
	}{
		{"A", clientA, endpointA},
		{"B", clientB, endpointB},
	} {
		response, err := call.client.Get(call.endpoint)
		if err != nil {
			t.Fatalf("GET %s: %v", call.name, err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d, want %d", call.name, response.StatusCode, http.StatusOK)
		}
		transportReadAllAndClose(t, response)
	}

	if got := markerA.countPath("/token"); got != 1 {
		t.Fatalf("base A /token request count = %d, want 1", got)
	}
	if got := markerB.countPath("/token"); got != 1 {
		t.Fatalf("base B /token request count = %d, want 1", got)
	}
	recordA, found, err := store.LoadToken(serverA.URL, endpointA)
	if err != nil || !found {
		t.Fatalf("LoadToken A = %+v, %v, %v", recordA, found, err)
	}
	if recordA.AccessToken != "refreshed-a" {
		t.Fatalf("endpoint A access token = %q, want refreshed-a", recordA.AccessToken)
	}
	recordB, found, err := store.LoadToken(serverB.URL, endpointB)
	if err != nil || !found {
		t.Fatalf("LoadToken B = %+v, %v, %v", recordB, found, err)
	}
	if recordB.AccessToken != "refreshed-b" {
		t.Fatalf("endpoint B access token = %q, want refreshed-b", recordB.AccessToken)
	}
}

func TestAuthenticator_ConcurrentStale401RefreshesOnce(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	const (
		oldAccess  = "stale-access-token"
		newAccess  = "fresh-access-token"
		oldRefresh = "stale-refresh-token"
		newRefresh = "fresh-refresh-token"
	)
	script := newOAuthScript()
	server, held := newHeldScriptedOAuthServer(t, script, "/mcp", 3)
	endpoint := server.URL + "/mcp"
	cfg := transportTestConfig()
	transportScriptMetadata(script, server, endpoint, server.URL)
	script.handleJSON("/token", flowTestTokenSuccess(newAccess, newRefresh, "files:read files:write"))
	script.handle("/mcp",
		transportChallengeResponse(server.URL+"/prm", "", "files:read"),
		transportOKResponse(),
		transportChallengeResponse(server.URL+"/prm", "", "files:read"),
		transportChallengeResponse(server.URL+"/prm", "", "files:read"),
		transportOKResponse(),
	)
	seedTransportToken(t, store, server.URL, endpoint, oldAccess, oldRefresh)
	auth := NewAuthenticator(store, server.Client)
	client, err := auth.NewHTTPClient(server.Client, endpoint, cfg, ClientOptions{})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	warm, err := client.Get(endpoint)
	if err != nil {
		t.Fatalf("warm-up GET: %v", err)
	}
	if warm.StatusCode != http.StatusOK {
		t.Fatalf("warm-up status = %d, want %d", warm.StatusCode, http.StatusOK)
	}
	transportReadAllAndClose(t, warm)
	mcpReqs := server.RequestsAt("/mcp")
	if len(mcpReqs) != 2 || mcpReqs[1].Header.Get("Authorization") != "Bearer "+oldAccess {
		t.Fatalf("warm-up /mcp requests = %+v, want anonymous challenge then Bearer %s", mcpReqs, oldAccess)
	}
	mcpBefore := len(mcpReqs)
	tokenBefore := len(server.RequestsAt("/token"))

	type getResult struct {
		status int
		err    error
	}
	sendGet := func() <-chan getResult {
		results := make(chan getResult, 1)
		go func() {
			response, err := client.Get(endpoint)
			if response != nil {
				defer response.Body.Close()
			}
			if err != nil {
				results <- getResult{err: err}
				return
			}
			results <- getResult{status: response.StatusCode}
		}()
		return results
	}

	secondResult := sendGet()
	testwait.Receive(t, "the second stale-token request to reach the server", held.Held())
	firstResult := sendGet()
	first := testwait.Receive(t, "the first concurrent GET to return", firstResult)
	if first.err != nil {
		t.Fatalf("first concurrent GET: %v", first.err)
	}
	if first.status != http.StatusOK {
		t.Fatalf("first concurrent GET status = %d, want %d", first.status, http.StatusOK)
	}

	held.Release()
	second := testwait.Receive(t, "the second concurrent GET to return", secondResult)
	if second.err != nil {
		t.Fatalf("second concurrent GET: %v", second.err)
	}
	if second.status != http.StatusOK {
		t.Fatalf("second concurrent GET status = %d, want %d", second.status, http.StatusOK)
	}

	gotTokenCalls := len(server.RequestsAt("/token")) - tokenBefore
	mcpReqs = server.RequestsAt("/mcp")[mcpBefore:]
	gotOldRequests := 0
	gotNewRequests := 0
	for _, request := range mcpReqs {
		switch request.Header.Get("Authorization") {
		case "Bearer " + oldAccess:
			gotOldRequests++
		case "Bearer " + newAccess:
			gotNewRequests++
		}
	}
	if gotTokenCalls != 1 {
		t.Fatalf("/token request count = %d, want 1", gotTokenCalls)
	}
	if gotOldRequests != 2 {
		t.Fatalf("stale-token /mcp request count = %d, want 2", gotOldRequests)
	}
	if gotNewRequests != 2 {
		t.Fatalf("fresh-token /mcp request count = %d, want 2", gotNewRequests)
	}
}

func writeTransportJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

type transportRecorder struct {
	mu      sync.Mutex
	entries []transportRecordedRequest
}

type transportRecordedRequest struct {
	method        string
	host          string
	path          string
	authorization string
}

func (r *transportRecorder) add(request *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, transportRecordedRequest{
		method:        request.Method,
		host:          request.Host,
		path:          request.URL.Path,
		authorization: request.Header.Get("Authorization"),
	})
}

func (r *transportRecorder) snapshot() []transportRecordedRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.entries)
}

func (r *transportRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = nil
}

func (r *transportRecorder) requestsFor(path string) []transportRecordedRequest {
	entries := r.snapshot()
	matched := make([]transportRecordedRequest, 0, len(entries))
	for _, entry := range entries {
		if entry.path == path {
			matched = append(matched, entry)
		}
	}
	return matched
}

type transportTrackingTransport struct {
	base http.RoundTripper
	mu   sync.Mutex
	list []transportTrackedEntry
}

type transportTrackedEntry struct {
	path string
	body *transportTrackedBody
}

type transportTrackedBody struct {
	inner io.ReadCloser
	mu    sync.Mutex
	count int
}

func (b *transportTrackedBody) Read(p []byte) (int, error) {
	return b.inner.Read(p)
}

func (b *transportTrackedBody) Close() error {
	b.mu.Lock()
	b.count++
	b.mu.Unlock()
	return b.inner.Close()
}

func (b *transportTrackedBody) closed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.count > 0
}

func (t *transportTrackingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(request)
	if err != nil || response == nil {
		return response, err
	}
	if response.Body == nil {
		return response, nil
	}
	body := &transportTrackedBody{inner: response.Body}
	response.Body = body
	t.mu.Lock()
	t.list = append(t.list, transportTrackedEntry{path: request.URL.Path, body: body})
	t.mu.Unlock()
	return response, nil
}

func (t *transportTrackingTransport) snapshot() []transportTrackedEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.list)
}

type transportMarkingTransport struct {
	base  http.RoundTripper
	mu    sync.Mutex
	paths []string
}

func (t *transportMarkingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.paths = append(t.paths, request.URL.Path)
	t.mu.Unlock()
	return t.base.RoundTrip(request)
}

func (t *transportMarkingTransport) countPath(path string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	count := 0
	for _, recorded := range t.paths {
		if recorded == path {
			count++
		}
	}
	return count
}

func TestAuthenticator_ColdConnectRefreshPendingAndReauth(t *testing.T) {
	t.Parallel()

	t.Run("waits on active refresh_pending lock and uses rotated ok token", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		contended := make(chan struct{})
		var contendOnce sync.Once
		store.onLockContention = func() {
			contendOnce.Do(func() { close(contended) })
		}
		holderStore, err := OpenStore(root)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read files:write"),
			transportOKResponse(),
		)

		record := seedTransportToken(t, holderStore, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)
		holderLock, err := holderStore.AcquireTokenLock(context.Background(), record.Issuer, record.Endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		defer holderLock.Unlock()
		pending := record
		pending.State = TokenStateRefreshPending
		if err := holderLock.Save(pending); err != nil {
			t.Fatalf("Save refresh_pending: %v", err)
		}

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		type getResult struct {
			resp *http.Response
			err  error
		}
		done := make(chan getResult, 1)
		go func() {
			resp, getErr := client.Get(endpoint)
			done <- getResult{resp: resp, err: getErr}
		}()

		testwait.Receive(t, "the cold connector to wait on the active refresh_pending lock", contended)
		rotated := record
		rotated.AccessToken = transportTestRefreshed
		rotated.RefreshToken = transportTestRotated
		rotated.State = TokenStateOK
		if err := holderLock.Save(rotated); err != nil {
			t.Fatalf("Save rotated token: %v", err)
		}
		holderLock.Unlock()

		res := testwait.Receive(t, "the cold GET to return after the lock is released", done)
		if res.err != nil {
			t.Fatalf("GET after refresh_pending completed: %v", res.err)
		}
		if res.resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d", res.resp.StatusCode, http.StatusOK)
		}
		transportReadAllAndClose(t, res.resp)
		mcpRequests := server.RequestsAt("/mcp")
		if len(mcpRequests) != 2 {
			t.Fatalf("mcp request count = %d, want 2", len(mcpRequests))
		}
		if got := mcpRequests[1].Header.Get("Authorization"); got != "Bearer "+transportTestRefreshed {
			t.Fatalf("retried Authorization = %q, want %q", got, "Bearer "+transportTestRefreshed)
		}
		if tokenReqs := server.RequestsAt("/token"); len(tokenReqs) != 0 {
			t.Fatalf("unexpected token requests = %d, want 0", len(tokenReqs))
		}
	})

	reauthCases := []struct {
		name         string
		initialState TokenState
	}{
		{name: "crashed refresh_pending transitions to reauth_required", initialState: TokenStateRefreshPending},
		{name: "compatible reauth_required record returns ErrKindReauthRequired", initialState: TokenStateReauthRequired},
	}
	for _, tc := range reauthCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTransportTestEnv(t)
			env.script.handle("/mcp", transportChallengeResponse(env.server.URL+"/prm", "", "files:read"))
			record := seedTransportToken(t, env.store, env.server.URL, env.endpoint, transportTestAccessToken, transportTestRefreshToken)
			record.State = tc.initialState
			saveStoreTestToken(t, env.store, record)

			client := transportNewClient(t, env.store, env.server.Client, env.endpoint, env.cfg)
			resp, err := client.Get(env.endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			authErr := requireAuthErrorKind(t, err, ErrKindReauthRequired)
			if authErr.Issuer != env.server.URL {
				t.Fatalf("error issuer = %q, want %q", authErr.Issuer, env.server.URL)
			}
			stored := transportMustLoadToken(t, env.store, env.server.URL, env.endpoint)
			if stored.State != TokenStateReauthRequired {
				t.Fatalf("on-disk token state = %q, want %q", stored.State, TokenStateReauthRequired)
			}
			if tokenReqs := env.server.RequestsAt("/token"); len(tokenReqs) != 0 {
				t.Fatalf("unexpected token requests = %d, want 0", len(tokenReqs))
			}
		})
	}

	t.Run("active refresh_pending honors finite context deadline", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		holderStore, err := OpenStore(root)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp", transportChallengeResponse(server.URL+"/prm", "", "files:read"))
		record := seedTransportToken(t, holderStore, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)
		holderLock, err := holderStore.AcquireTokenLock(context.Background(), record.Issuer, record.Endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		defer holderLock.Unlock()
		record.State = TokenStateRefreshPending
		if err := holderLock.Save(record); err != nil {
			t.Fatalf("Save refresh_pending: %v", err)
		}

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		ctx := newDeferredDeadlineContext()
		var armOnce sync.Once
		store.onLockContention = func() {
			armOnce.Do(func() { ctx.armDeadline(60 * time.Millisecond) })
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := client.Do(req)
		if resp != nil {
			closeResponse(resp)
		}
		if _, armed := ctx.Deadline(); !armed {
			t.Fatalf("request failed before waiting on refresh_pending lock: %v", err)
		}
		requireAuthErrorKind(t, err, ErrKindTransient)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
		stored, found, loadErr := holderStore.LoadToken(server.URL, endpoint)
		if loadErr != nil || !found || stored.State != TokenStateRefreshPending {
			t.Fatalf("on-disk token = (%+v, found=%v, err=%v), want still refresh_pending", stored, found, loadErr)
		}
	})
}

func TestAuthenticator_Retry401GuardsAndDetachedContext(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name              string
		onRefreshedReject func(t *testing.T, store *Store, original TokenRecord, reqCancel context.CancelFunc)
		check             func(t *testing.T, err error, stored, original TokenRecord)
	}{
		{
			name: "retry 401 does not clobber concurrently written fresh login credential",
			onRefreshedReject: func(t *testing.T, store *Store, original TokenRecord, _ context.CancelFunc) {
				fresh := original
				fresh.AccessToken = "fresh-login-access-token"
				fresh.RefreshToken = "fresh-login-refresh-token"
				fresh.SignInGeneration = original.SignInGeneration + 1
				fresh.State = TokenStateOK
				saveStoreTestToken(t, store, fresh)
			},
			check: func(t *testing.T, _ error, stored, original TokenRecord) {
				if stored.State != TokenStateOK || stored.AccessToken != "fresh-login-access-token" || stored.SignInGeneration != original.SignInGeneration+1 {
					t.Fatalf("fresh login credential was clobbered: %+v", stored)
				}
			},
		},
		{
			name: "retry 401 persists reauth_required even if request context cancels on arrival",
			onRefreshedReject: func(_ *testing.T, _ *Store, _ TokenRecord, reqCancel context.CancelFunc) {
				reqCancel()
			},
			check: func(t *testing.T, err error, stored, _ TokenRecord) {
				if errors.Is(err, context.Canceled) {
					t.Fatalf("MarkReauthRequired failed due to canceled request ctx: %v", err)
				}
				if stored.State != TokenStateReauthRequired {
					t.Fatalf("on-disk state = %q, want %q", stored.State, TokenStateReauthRequired)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTransportTestEnv(t)
			env.script.handleJSON("/token", flowTestTokenSuccess(transportTestRefreshed, transportTestRotated, ""))
			env.script.handle("/mcp",
				transportChallengeResponse(env.server.URL+"/prm", "", "files:read"),
				transportChallengeResponse(env.server.URL+"/prm", "invalid_token", "files:read"),
				transportChallengeResponse(env.server.URL+"/prm", "invalid_token", "files:read"),
			)
			original := seedTransportToken(t, env.store, env.server.URL, env.endpoint, transportTestAccessToken, transportTestRefreshToken)

			reqCtx, reqCancel := context.WithCancel(context.Background())
			defer reqCancel()
			baseTransport := env.server.Client.Transport
			wrappedClient := *env.server.Client
			wrappedClient.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
				resp, err := baseTransport.RoundTrip(request)
				if err == nil && request.URL.Path == "/mcp" && request.Header.Get("Authorization") == "Bearer "+transportTestRefreshed {
					tc.onRefreshedReject(t, env.store, original, reqCancel)
				}
				return resp, err
			})

			auth := NewAuthenticator(env.store, env.server.Client)
			client, err := auth.NewHTTPClient(&wrappedClient, env.endpoint, env.cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, env.endpoint, nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			resp, err := client.Do(req)
			if resp != nil {
				closeResponse(resp)
			}
			requireAuthErrorKind(t, err, ErrKindReauthRequired)
			stored := transportMustLoadToken(t, env.store, env.server.URL, env.endpoint)
			tc.check(t, err, stored, original)
		})
	}
}

func TestAuthenticator_NonStepUpForbiddenPassesThrough(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		headers map[string]string
	}{
		{name: "plain 403 without WWW-Authenticate"},
		{name: "non-bearer challenge", headers: map[string]string{"WWW-Authenticate": `Basic realm="admin"`}},
		{name: "bearer non-step-up error with scope", headers: map[string]string{"WWW-Authenticate": `Bearer error="invalid_token", scope="files:write"`}},
		{name: "bearer insufficient_scope without scope", headers: map[string]string{"WWW-Authenticate": `Bearer error="insufficient_scope"`}},
	}

	for _, tc := range cases {
		t.Run("cold/"+tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTransportTestEnv(t)
			env.script.handle("/mcp", oauthScriptResponse{
				Status:  http.StatusForbidden,
				Headers: tc.headers,
				Body:    "rbac-denied-body",
			})

			client := transportNewClient(t, env.store, env.server.Client, env.endpoint, env.cfg)
			resp, err := client.Get(env.endpoint)
			if err != nil {
				t.Fatalf("cold non-step-up 403 returned error %v, want original response unchanged", err)
			}
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", resp.StatusCode)
			}
			if body := transportReadAllAndClose(t, resp); body != "rbac-denied-body" {
				t.Fatalf("body = %q, want rbac-denied-body", body)
			}
			if paths := env.server.RequestPaths(); !slices.Equal(paths, []string{"/mcp"}) {
				t.Fatalf("request paths = %v, want only [/mcp] with no PRM discovery", paths)
			}
			if _, found, loadErr := env.store.LoadChallenge(env.endpoint); loadErr != nil || found {
				t.Fatalf("LoadChallenge = (found=%v, err=%v), want no challenge recorded", found, loadErr)
			}
		})

		t.Run("presented/"+tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTransportTestEnv(t)
			env.script.handle("/mcp",
				transportChallengeResponse(env.server.URL+"/prm", "", "files:read"),
				transportOKResponse(),
				oauthScriptResponse{
					Status:  http.StatusForbidden,
					Headers: tc.headers,
					Body:    "rbac-denied-body",
				},
				transportOKResponse(),
			)
			seedTransportToken(t, env.store, env.server.URL, env.endpoint, transportTestAccessToken, transportTestRefreshToken)

			client := transportNewClient(t, env.store, env.server.Client, env.endpoint, env.cfg)
			transportWarmUp(t, client, env.endpoint)
			if err := env.store.DeleteChallenge(env.endpoint); err != nil {
				t.Fatalf("DeleteChallenge: %v", err)
			}
			env.server.ResetRequests()

			resp, err := client.Get(env.endpoint)
			if err != nil {
				t.Fatalf("presented non-step-up 403 returned error %v, want original response unchanged", err)
			}
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", resp.StatusCode)
			}
			if body := transportReadAllAndClose(t, resp); body != "rbac-denied-body" {
				t.Fatalf("body = %q, want rbac-denied-body", body)
			}
			if paths := env.server.RequestPaths(); !slices.Equal(paths, []string{"/mcp"}) {
				t.Fatalf("request paths = %v, want only [/mcp]", paths)
			}
			if _, found, loadErr := env.store.LoadChallenge(env.endpoint); loadErr != nil || found {
				t.Fatalf("LoadChallenge = (found=%v, err=%v), want no challenge recorded", found, loadErr)
			}
			// Credential remains intact for subsequent requests.
			transportWarmUp(t, client, env.endpoint)
			mcpReqs := env.server.RequestsAt("/mcp")
			if len(mcpReqs) != 2 || mcpReqs[1].Header.Get("Authorization") != "Bearer "+transportTestAccessToken {
				t.Fatalf("follow-up request Authorization = %q, want retained bearer token", mcpReqs[len(mcpReqs)-1].Header.Get("Authorization"))
			}
		})
	}
}

func TestAuthenticator_RecordChallengePreservesAndMergesScopes(t *testing.T) {
	t.Parallel()

	t.Run("probe without scope preserves daemon-recorded scopes and required scopes", func(t *testing.T) {
		t.Parallel()
		env := newTransportTestEnv(t)
		env.script.handle("/mcp", transportChallengeResponse(env.server.URL+"/prm", "", ""))
		existing := flowTestChallenge(
			env.endpoint,
			EndpointFingerprint(env.endpoint, &env.cfg),
			env.server.URL+"/old-prm",
			[]string{"daemon:read"},
			[]string{"daemon:write"},
			transportTestNow.Add(-time.Minute),
		)
		saveFlowTestChallenge(t, env.store, existing)

		client := transportNewClientWithNow(t, env.store, env.server.Client, env.endpoint, env.cfg, transportTestNow)
		resp, err := client.Get(env.endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		requireAuthErrorKind(t, err)

		challenge := transportMustLoadChallenge(t, env.store, env.endpoint)
		if challenge.ResourceMetadataURL != env.server.URL+"/prm" {
			t.Fatalf("ResourceMetadataURL = %q, want refreshed %q", challenge.ResourceMetadataURL, env.server.URL+"/prm")
		}
		if !slices.Equal(challenge.Scopes, []string{"daemon:read"}) {
			t.Fatalf("Scopes = %v, want preserved [daemon:read]", challenge.Scopes)
		}
		if !slices.Equal(challenge.RequiredScopes, []string{"daemon:write"}) {
			t.Fatalf("RequiredScopes = %v, want preserved [daemon:write]", challenge.RequiredScopes)
		}
	})

	t.Run("multiple 403 challenges union required scopes", func(t *testing.T) {
		t.Parallel()
		env := newTransportTestEnv(t)
		env.script.handle("/mcp",
			transportForbiddenResponse(env.server.URL+"/prm", "insufficient_scope", "files:write"),
			transportForbiddenResponse(env.server.URL+"/prm", "insufficient_scope", "files:admin files:write"),
		)

		client := transportNewClientWithNow(t, env.store, env.server.Client, env.endpoint, env.cfg, transportTestNow)
		for range 2 {
			resp, getErr := client.Get(env.endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			requireAuthErrorKind(t, getErr, ErrKindInsufficientScope)
		}
		challenge := transportMustLoadChallenge(t, env.store, env.endpoint)
		if !slices.Equal(challenge.RequiredScopes, []string{"files:write", "files:admin"}) {
			t.Fatalf("RequiredScopes = %v, want union [files:write files:admin]", challenge.RequiredScopes)
		}
	})
}

func TestAuthenticator_ExpiredNewerCredentialRefreshGuards(t *testing.T) {
	t.Parallel()

	expiredAt := transportTestNow.Add(-time.Minute)
	futureExpiry := transportTestNow.Add(time.Hour)
	now := transportTestNow
	cases := []struct {
		name              string
		authNow           *time.Time
		seedSignIn        string
		tokenAccess       string
		tokenRefresh      string
		mcpResponses      func(server *oauthTestServer) []oauthScriptResponse
		waitMessage       string
		includeWarmupAuth bool
		t2Access          string
		t2Refresh         string
		t2Expiry          time.Time
		expectedAuths     []string
		wantStoredAccess  string
	}{
		{
			name:         "in-flight stale T1 401 with expired T2 on disk refreshes T2 instead of poisoning it",
			seedSignIn:   "signin-inflight-exp-t2",
			tokenAccess:  "fresh-t3-token",
			tokenRefresh: "fresh-r3-refresh",
			mcpResponses: func(server *oauthTestServer) []oauthScriptResponse {
				return []oauthScriptResponse{
					transportChallengeResponse(server.URL+"/prm", "", "files:read"),
					transportOKResponse(),
					transportChallengeResponse(server.URL+"/prm", "invalid_token", "files:read"),
					transportOKResponse(),
					{Status: http.StatusInternalServerError},
				}
			},
			waitMessage:       "the in-flight stale T1 to reach /mcp",
			includeWarmupAuth: true,
			t2Access:          "expired-t2-token",
			t2Refresh:         "valid-r2-refresh",
			t2Expiry:          expiredAt,
			expectedAuths:     []string{"Bearer stale-t1-token", "Bearer stale-t1-token", "Bearer fresh-t3-token"},
		},
		{
			name:         "newer unexpired credential rejected with 401 refreshes before marking reauth_required",
			authNow:      &now,
			tokenAccess:  "refreshed-t3-token",
			tokenRefresh: "refreshed-r3-token",
			mcpResponses: func(server *oauthTestServer) []oauthScriptResponse {
				return []oauthScriptResponse{
					transportChallengeResponse(server.URL+"/prm", "", "files:read"),
					transportOKResponse(),
					transportChallengeResponse(server.URL+"/prm", "invalid_token", "files:read"),
					transportChallengeResponse(server.URL+"/prm", "invalid_token", "files:read"),
					transportOKResponse(),
				}
			},
			t2Access:         "revoked-t2-token",
			t2Refresh:        "valid-r2-refresh",
			t2Expiry:         futureExpiry,
			expectedAuths:    []string{"Bearer stale-t1-token", "Bearer revoked-t2-token", "Bearer refreshed-t3-token"},
			wantStoredAccess: "refreshed-t3-token",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			cfg := transportTestConfig()
			script := newOAuthScript()
			server, held := newHeldScriptedOAuthServer(t, script, "/mcp", 3)
			endpoint := server.URL + "/mcp"
			transportScriptMetadata(script, server, endpoint, server.URL)
			script.handleJSON("/token", flowTestTokenSuccess(tc.tokenAccess, tc.tokenRefresh, "files:read files:write"))
			script.handle("/mcp", tc.mcpResponses(server)...)

			rec := seedTransportToken(t, store, server.URL, endpoint, "stale-t1-token", "old-r1-refresh")
			if tc.seedSignIn != "" {
				rec.SignInID = tc.seedSignIn
				saveStoreTestToken(t, store, rec)
			}

			auth := NewAuthenticator(store, server.Client)
			if tc.authNow != nil {
				auth.Now = func() time.Time { return *tc.authNow }
			}
			client, err := auth.NewHTTPClient(server.Client, endpoint, cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			transportWarmUp(t, client, endpoint)
			mcpBefore := len(server.RequestsAt("/mcp"))
			tokenBefore := len(server.RequestsAt("/token"))

			type getResult struct {
				status int
				err    error
			}
			resCh := make(chan getResult, 1)
			go func() {
				resp, reqErr := client.Get(endpoint)
				status := 0
				if resp != nil {
					status = resp.StatusCode
					closeResponse(resp)
				}
				resCh <- getResult{status: status, err: reqErr}
			}()
			if tc.waitMessage != "" {
				testwait.Receive(t, tc.waitMessage, held.Held())
			} else {
				<-held.Held()
			}

			t2 := rec
			t2.AccessToken = tc.t2Access
			t2.RefreshToken = tc.t2Refresh
			expiry := tc.t2Expiry
			t2.Expiry = &expiry
			saveStoreTestToken(t, store, t2)
			held.Release()

			res := <-resCh
			mcpReqs := server.RequestsAt("/mcp")
			if !tc.includeWarmupAuth {
				mcpReqs = mcpReqs[mcpBefore:]
			}
			var auths []string
			for _, request := range mcpReqs {
				if auth := request.Header.Get("Authorization"); auth != "" {
					auths = append(auths, auth)
				}
			}
			if res.err != nil {
				t.Fatalf("GET with newer T2 on disk: %v", res.err)
			}
			if tc.wantStoredAccess != "" && res.status != http.StatusOK {
				t.Fatalf("status = %d, want 200 after refreshing T2", res.status)
			}
			if !slices.Equal(auths, tc.expectedAuths) {
				t.Fatalf("/mcp Authorizations = %v, want %v", auths, tc.expectedAuths)
			}
			if tc.wantStoredAccess == "" {
				return
			}
			if tokenReqs := len(server.RequestsAt("/token")) - tokenBefore; tokenReqs != 1 {
				t.Fatalf("/token requests = %d, want 1", tokenReqs)
			}
			stored, found, loadErr := store.LoadToken(server.URL, endpoint)
			if loadErr != nil || !found {
				t.Fatalf("LoadToken = (%+v, found=%v, err=%v)", stored, found, loadErr)
			}
			if stored.State != TokenStateOK || stored.AccessToken != tc.wantStoredAccess {
				t.Fatalf("stored token = %+v, want ok with %s", stored, tc.wantStoredAccess)
			}
		})
	}
}

func TestAuthenticator_ExpiredNewerCredentialAndRefreshGuard(t *testing.T) {
	t.Parallel()

	t.Run("in-flight stale T1 401 with expired T2 on disk refreshes T2 instead of poisoning it", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()

		inFlight := make(chan struct{})
		release401 := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release401) }) }
		t.Cleanup(unblock)

		var (
			srvURL, endpoint string
			mu               sync.Mutex
			callNum          int
			seenAuths        []string
		)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/prm":
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read", "files:write"}, srvURL))
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(srvURL, srvURL))
			case "/token":
				_ = json.NewEncoder(w).Encode(flowTestTokenSuccess("fresh-t3-token", "fresh-r3-refresh", "files:read files:write"))
			case "/mcp":
				mu.Lock()
				callNum++
				n := callNum
				if authHeader := r.Header.Get("Authorization"); authHeader != "" {
					seenAuths = append(seenAuths, authHeader)
				}
				mu.Unlock()
				switch n {
				case 1:
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, srvURL+"/prm"))
					w.WriteHeader(http.StatusUnauthorized)
				case 2, 4:
					w.WriteHeader(http.StatusOK)
				case 3:
					heldOnce.Do(func() { close(inFlight) })
					<-release401
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, error="invalid_token", scope="files:read"`, srvURL+"/prm"))
					w.WriteHeader(http.StatusUnauthorized)
				default:
					w.WriteHeader(http.StatusInternalServerError)
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		rec := seedTransportToken(t, store, srvURL, endpoint, "stale-t1-token", "old-r1-refresh")
		rec.SignInID = "signin-inflight-exp-t2"
		saveStoreTestToken(t, store, rec)

		client := transportNewClient(t, store, srv.Client(), endpoint, cfg)
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET = (%v, %v), want 200 OK", warm, err)
		}
		transportReadAllAndClose(t, warm)

		errCh := make(chan error, 1)
		go func() {
			resp, callErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			errCh <- callErr
		}()
		testwait.Receive(t, "the in-flight stale T1 to reach /mcp", inFlight)
		expiredAt := transportTestNow.Add(-time.Minute)
		expiredT2 := rec
		expiredT2.AccessToken = "expired-t2-token"
		expiredT2.RefreshToken = "valid-r2-refresh"
		expiredT2.Expiry = &expiredAt
		saveStoreTestToken(t, store, expiredT2)
		unblock()

		if err := <-errCh; err != nil {
			t.Fatalf("in-flight stale T1 with expired T2 failed: %v", err)
		}
		mu.Lock()
		got := slices.Clone(seenAuths)
		mu.Unlock()
		if !slices.Equal(got, []string{"Bearer stale-t1-token", "Bearer stale-t1-token", "Bearer fresh-t3-token"}) {
			t.Fatalf("seen Authorization headers = %v, want stale T1 then refreshed T3 (never expired T2)", got)
		}
	})

	t.Run("newer unexpired credential rejected with 401 refreshes before marking reauth_required", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)
		cfg := transportTestConfig()
		script.handleJSON("/token", flowTestTokenSuccess("refreshed-t3-token", "refreshed-r3-token", "files:read files:write"))

		requestHeld := make(chan struct{})
		release401 := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release401) }) }
		t.Cleanup(unblock)

		var (
			mu        sync.Mutex
			callNum   int
			seenAuths []string
		)
		mcpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mcp" {
				http.NotFound(w, r)
				return
			}
			mu.Lock()
			callNum++
			n := callNum
			if n >= 3 {
				seenAuths = append(seenAuths, r.Header.Get("Authorization"))
			}
			mu.Unlock()
			switch n {
			case 1:
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			case 2:
				w.WriteHeader(http.StatusOK)
			case 3:
				heldOnce.Do(func() { close(requestHeld) })
				<-release401
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "invalid_token", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			case 4:
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "invalid_token", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		t.Cleanup(mcpSrv.Close)

		endpoint := mcpSrv.URL + "/mcp"
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		combinedClient := newMultiTLSClient(t, oauthServer.Client, mcpSrv)
		seedTransportToken(t, store, oauthServer.URL, endpoint, "stale-t1-token", "old-r1-refresh")

		auth := NewAuthenticator(store, combinedClient)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(combinedClient, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
		}
		transportReadAllAndClose(t, warm)
		oauthServer.ResetRequests()

		type getResult struct {
			status int
			err    error
		}
		resCh := make(chan getResult, 1)
		go func() {
			resp, reqErr := client.Get(endpoint)
			status := 0
			if resp != nil {
				status = resp.StatusCode
				closeResponse(resp)
			}
			resCh <- getResult{status: status, err: reqErr}
		}()
		<-requestHeld

		// While T1 is in flight, another process writes an unexpired-looking T2
		// (e.g., server clock skew or early revocation) that the server rejects with 401.
		futureExpiry := transportTestNow.Add(time.Hour)
		unexpiredT2 := seedTransportToken(t, store, oauthServer.URL, endpoint, "revoked-t2-token", "valid-r2-refresh")
		unexpiredT2.Expiry = &futureExpiry
		saveStoreTestToken(t, store, unexpiredT2)
		unblock()

		res := <-resCh
		if res.err != nil {
			t.Fatalf("GET after rejected newer T2: %v", res.err)
		}
		if res.status != http.StatusOK {
			t.Fatalf("status = %d, want 200 after refreshing T2", res.status)
		}

		mu.Lock()
		gotAuths := slices.Clone(seenAuths)
		mu.Unlock()
		wantAuth := []string{"Bearer stale-t1-token", "Bearer revoked-t2-token", "Bearer refreshed-t3-token"}
		if !slices.Equal(gotAuths, wantAuth) {
			t.Fatalf("/mcp Authorizations = %v, want %v", gotAuths, wantAuth)
		}
		if tokenReqs := oauthServer.RequestsAt("/token"); len(tokenReqs) != 1 {
			t.Fatalf("/token requests = %d, want 1", len(tokenReqs))
		}
		stored, found, loadErr := store.LoadToken(oauthServer.URL, endpoint)
		if loadErr != nil || !found {
			t.Fatalf("LoadToken = (%+v, found=%v, err=%v)", stored, found, loadErr)
		}
		if stored.State != TokenStateOK || stored.AccessToken != "refreshed-t3-token" {
			t.Fatalf("stored token = %+v, want ok with refreshed-t3-token", stored)
		}
	})

	t.Run("cold connect with expired ok token refreshes without sending expired bearer", func(t *testing.T) {
		t.Parallel()
		env := newTransportTestEnv(t)
		store, server, script, endpoint, cfg := env.store, env.server, env.script, env.endpoint, env.cfg
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
		)
		script.handleJSON("/token", flowTestTokenSuccess("cold-refreshed-token", "cold-rotated-refresh", "files:read files:write"))
		expiredAt := transportTestNow.Add(-time.Minute)
		expired := seedTransportToken(t, store, server.URL, endpoint, "expired-cold-token", "valid-cold-refresh")
		expired.Expiry = &expiredAt
		saveStoreTestToken(t, store, expired)

		client := transportNewClientWithNow(t, store, server.Client, endpoint, cfg, transportTestNow)
		resp, err := client.Get(endpoint)
		if err != nil {
			t.Fatalf("cold GET with expired ok token: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		transportReadAllAndClose(t, resp)

		mcpReqs := server.RequestsAt("/mcp")
		if len(mcpReqs) != 2 {
			t.Fatalf("/mcp requests = %d, want 2 (anonymous then refreshed)", len(mcpReqs))
		}
		if got := mcpReqs[0].Header.Get("Authorization"); got != "" {
			t.Fatalf("first /mcp Authorization = %q, want empty", got)
		}
		if got := mcpReqs[1].Header.Get("Authorization"); got != "Bearer cold-refreshed-token" {
			t.Fatalf("retried /mcp Authorization = %q, want refreshed bearer", got)
		}
		if tokenReqs := server.RequestsAt("/token"); len(tokenReqs) != 1 {
			t.Fatalf("/token requests = %d, want 1", len(tokenReqs))
		}
	})

	t.Run("reused concurrent tokens rejected with 401 never mark reauth_required without attempted refresh", func(t *testing.T) {
		t.Parallel()
		env := newTransportTestEnv(t)
		store, server, script, endpoint, cfg := env.store, env.server, env.script, env.endpoint, env.cfg
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportChallengeResponse(server.URL+"/prm", "invalid_token", "files:read"),
			transportChallengeResponse(server.URL+"/prm", "invalid_token", "files:read"),
			transportChallengeResponse(server.URL+"/prm", "invalid_token", "files:read"),
			transportChallengeResponse(server.URL+"/prm", "invalid_token", "files:read"),
		)
		seedTransportToken(t, store, server.URL, endpoint, "t1-access", "r1-refresh")

		futureExpiry := transportTestNow.Add(time.Hour)
		baseTransport := server.Client.Transport
		wrappedClient := *server.Client
		wrappedClient.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			resp, err := baseTransport.RoundTrip(request)
			if err == nil && request.URL.Path == "/mcp" && resp.StatusCode == http.StatusUnauthorized {
				switch request.Header.Get("Authorization") {
				case "Bearer t1-access":
					t2 := seedTransportToken(t, store, server.URL, endpoint, "t2-access", "r2-refresh")
					t2.Expiry = &futureExpiry
					saveStoreTestToken(t, store, t2)
				case "Bearer t2-access":
					t3 := seedTransportToken(t, store, server.URL, endpoint, "t3-access", "r3-refresh")
					t3.Expiry = &futureExpiry
					saveStoreTestToken(t, store, t3)
				case "Bearer t3-access":
					t4 := seedTransportToken(t, store, server.URL, endpoint, "t4-access", "r4-refresh")
					t4.Expiry = &futureExpiry
					saveStoreTestToken(t, store, t4)
				}
			}
			return resp, err
		})

		auth := NewAuthenticator(store, server.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(&wrappedClient, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		transportWarmUp(t, client, endpoint)
		server.ResetRequests()

		resp, err := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		requireAuthErrorKind(t, err, ErrKindReauthRequired)
		if tokenReqs := server.RequestsAt("/token"); len(tokenReqs) != 0 {
			t.Fatalf("/token requests = %d, want 0 (reused concurrent tokens)", len(tokenReqs))
		}
		stored := transportMustLoadToken(t, store, server.URL, endpoint)
		if stored.State != TokenStateOK || stored.AccessToken != "t4-access" {
			t.Fatalf("on-disk token = %+v, want t4-access left ok (never marked reauth_required without attempted refresh)", stored)
		}
	})
}

func TestAuthenticator_WarmRoundTripRefreshesExpiredToken(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name                 string
		method               string
		payload              []byte
		seedAccess           string
		seedRefresh          string
		seedSignIn           string
		seedExpiry           time.Duration
		advanceClock         bool
		rotateExpired        bool
		rotateExpiredAccess  string
		rotateExpiredRefresh string
		refreshedAccess      string
		refreshedRefresh     string
		checkStored          bool
	}{
		{
			name:                 "GET after another process rotates to an expired record refreshes instead of reusing it",
			method:               http.MethodGet,
			seedAccess:           "stale-t1-token",
			seedRefresh:          "old-r1-refresh",
			rotateExpired:        true,
			rotateExpiredAccess:  "expired-t2-token",
			rotateExpiredRefresh: "valid-r2-refresh",
			refreshedAccess:      "fresh-t3-token",
			refreshedRefresh:     "fresh-r3-refresh",
			checkStored:          true,
		},
		{
			name:                 "non-replayable POST after another process rotates to an expired record proactively refreshes it",
			method:               http.MethodPost,
			payload:              bytes.Repeat([]byte("z"), maxReplayRequestBodyBytes+32),
			seedAccess:           "warm-t1-token",
			seedRefresh:          "warm-r1-refresh",
			seedSignIn:           "signin-warm-rot-exp",
			rotateExpired:        true,
			rotateExpiredAccess:  "rotated-expired-t2",
			rotateExpiredRefresh: "rotated-r2-refresh",
			refreshedAccess:      "proactive-t3-token",
			refreshedRefresh:     "proactive-r3-refresh",
		},
		{
			name:             "non-replayable POST after expiry passes proactively refreshes before dispatch",
			method:           http.MethodPost,
			payload:          bytes.Repeat([]byte("a"), maxReplayRequestBodyBytes+32),
			seedAccess:       "proactive-old-token",
			seedRefresh:      "proactive-refresh",
			seedSignIn:       "signin-proactive-1",
			seedExpiry:       time.Hour,
			advanceClock:     true,
			refreshedAccess:  "proactive-fresh-token",
			refreshedRefresh: "proactive-rotated-refresh",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTransportTestEnv(t)
			store, server, script, endpoint, cfg := env.store, env.server, env.script, env.endpoint, env.cfg
			script.handle("/mcp",
				transportChallengeResponse(server.URL+"/prm", "", "files:read"),
				transportOKResponse(),
				transportOKResponse(),
			)
			script.handleJSON("/token", flowTestTokenSuccess(tc.refreshedAccess, tc.refreshedRefresh, "files:read files:write"))
			rec := seedTransportToken(t, store, server.URL, endpoint, tc.seedAccess, tc.seedRefresh)
			if tc.seedSignIn != "" {
				rec.SignInID = tc.seedSignIn
			}
			rec.SignInGeneration = 1
			if tc.seedExpiry != 0 {
				expiry := transportTestNow.Add(tc.seedExpiry)
				rec.Expiry = &expiry
			}
			saveStoreTestToken(t, store, rec)

			var clockMu sync.Mutex
			currentNow := transportTestNow
			auth := NewAuthenticator(store, server.Client)
			auth.Now = func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return currentNow
			}
			client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			transportWarmUp(t, client, endpoint)

			if tc.rotateExpired {
				expiredAt := transportTestNow.Add(-time.Minute)
				rotated := rec
				rotated.AccessToken = tc.rotateExpiredAccess
				rotated.RefreshToken = tc.rotateExpiredRefresh
				rotated.Expiry = &expiredAt
				saveStoreTestToken(t, store, rotated)
			}
			if tc.advanceClock {
				clockMu.Lock()
				currentNow = transportTestNow.Add(2 * time.Hour)
				clockMu.Unlock()
			}
			server.ResetRequests()

			var req *http.Request
			if tc.payload != nil {
				req, err = http.NewRequest(tc.method, endpoint, io.NopCloser(bytes.NewReader(tc.payload)))
				if err == nil {
					req.GetBody = nil
				}
			} else {
				req, err = http.NewRequest(tc.method, endpoint, nil)
			}
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("%s with expired token: %v", tc.method, err)
			}
			if resp.StatusCode != http.StatusOK {
				closeResponse(resp)
				t.Fatalf("%s status = %d, want 200", tc.method, resp.StatusCode)
			}
			transportReadAllAndClose(t, resp)

			mcpReqs := server.RequestsAt("/mcp")
			if len(mcpReqs) != 1 {
				t.Fatalf("/mcp requests = %d, want 1", len(mcpReqs))
			}
			wantAuth := "Bearer " + tc.refreshedAccess
			if got := mcpReqs[0].Header.Get("Authorization"); got != wantAuth {
				t.Fatalf("/mcp Authorization = %q, want %q", got, wantAuth)
			}
			if tokenReqs := server.RequestsAt("/token"); len(tokenReqs) != 1 {
				t.Fatalf("/token requests = %d, want 1", len(tokenReqs))
			}
			if tc.checkStored {
				stored := transportMustLoadToken(t, store, server.URL, endpoint)
				if stored.State != TokenStateOK || stored.AccessToken != tc.refreshedAccess {
					t.Fatalf("stored token = %+v, want ok with %s", stored, tc.refreshedAccess)
				}
			}
		})
	}
}

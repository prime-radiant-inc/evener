package mcpauth

import (
	"bufio"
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

func transportTestConfig() Config {
	return Config{ClientID: transportTestClientID}
}

func newTransportTestStore(t *testing.T) *Store {
	t.Helper()
	store, _ := newStoreTestRoot(t)
	return store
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

func transportNewClient(t *testing.T, store *Store, httpClient *http.Client, endpoint string, cfg Config) *http.Client {
	t.Helper()
	auth := NewAuthenticator(store, httpClient)
	client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	return client
}

func transportRequestsForPath(requests []oauthRecordedRequest, path string) []oauthRecordedRequest {
	filtered := make([]oauthRecordedRequest, 0, len(requests))
	for _, request := range requests {
		if request.Path == path {
			filtered = append(filtered, request)
		}
	}
	return filtered
}

func transportRequireAuthError(t *testing.T, err error, what string) *AuthError {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected error, got nil", what)
	}
	authErr, ok := errors.AsType[*AuthError](err)
	if !ok {
		t.Fatalf("%s: error %v is not *AuthError", what, err)
	}
	return authErr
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
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read files:write"),
			transportOKResponse(),
		)
		seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		response, err := client.Get(endpoint)
		if err != nil {
			t.Fatalf("GET %s: %v", endpoint, err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d (body %q)", response.StatusCode, http.StatusOK, transportReadAllAndClose(t, response))
		}
		transportReadAllAndClose(t, response)

		requests := server.Requests()
		paths := make([]string, len(requests))
		for i, request := range requests {
			paths[i] = request.Path
		}
		wantPaths := []string{"/mcp", "/prm", "/.well-known/oauth-authorization-server", "/mcp"}
		if !slices.Equal(paths, wantPaths) {
			t.Fatalf("request paths = %v, want %v", paths, wantPaths)
		}
		mcpRequests := transportRequestsForPath(requests, "/mcp")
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
		if tokenRequests := transportRequestsForPath(requests, "/token"); len(tokenRequests) != 0 {
			t.Fatalf("unexpected token requests: %d", len(tokenRequests))
		}
		challenge, found, err := store.LoadChallenge(endpoint)
		if err != nil {
			t.Fatalf("LoadChallenge: %v", err)
		}
		if !found {
			t.Fatal("cold token attachment did not persist challenge record")
		}
		if challenge.ResourceMetadataURL != server.URL+"/prm" {
			t.Fatalf("challenge metadata URL = %q, want %q", challenge.ResourceMetadataURL, server.URL+"/prm")
		}
		if !slices.Equal(challenge.Scopes, []string{"files:read", "files:write"}) {
			t.Fatalf("challenge scopes = %v, want [files:read files:write]", challenge.Scopes)
		}
	})

	t.Run("cold token attachment refreshes older challenge metadata when retry succeeds", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read files:write"),
			transportOKResponse(),
		)
		seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)
		old := flowTestChallenge(endpoint, EndpointFingerprint(endpoint, &cfg), server.URL+"/stale-prm", []string{"old:scope"}, []string{"daemon:admin"}, transportTestNow.Add(-2*time.Minute))
		saveFlowTestChallenge(t, store, old)

		auth := NewAuthenticator(store, server.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		response, err := client.Get(endpoint)
		if err != nil {
			t.Fatalf("GET %s: %v", endpoint, err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
		}
		transportReadAllAndClose(t, response)

		challenge, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v)", challenge, found, err)
		}
		if challenge.ResourceMetadataURL != server.URL+"/prm" {
			t.Fatalf("challenge metadata URL = %q, want refreshed %q", challenge.ResourceMetadataURL, server.URL+"/prm")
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
		fpBefore, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint before: %v", err)
		}
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read files:write"),
			transportOKResponse(),
		)
		server.mu.Lock()
		server.served["/mcp"] = 0
		server.mu.Unlock()
		server.ResetRequests()
		laterNow := transportTestNow.Add(time.Second)
		auth.Now = func() time.Time { return laterNow }
		client2, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient second: %v", err)
		}
		resp2, err := client2.Get(endpoint)
		if err != nil || resp2.StatusCode != http.StatusOK {
			t.Fatalf("second cold GET = (%v, %v), want 200", resp2, err)
		}
		transportReadAllAndClose(t, resp2)
		if got := len(transportRequestsForPath(server.Requests(), "/mcp")); got != 2 {
			t.Fatalf("second cold attach /mcp requests = %d, want 2", got)
		}
		fpAfter, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint after: %v", err)
		}
		if fpAfter != fpBefore {
			t.Fatalf("fresh identical cold attach churned CredentialFingerprint (%s -> %s)", fpBefore, fpAfter)
		}

		// Once the identical challenge ages past half the flow TTL, cold attach
		// refreshes ObservedAt so the live record does not expire prematurely.
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read files:write"),
			transportOKResponse(),
		)
		server.mu.Lock()
		server.served["/mcp"] = 0
		server.mu.Unlock()
		server.ResetRequests()
		agingNow := transportTestNow.Add(defaultFlowTTL/2 + time.Second)
		auth.Now = func() time.Time { return agingNow }
		client3, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient third: %v", err)
		}
		resp3, err := client3.Get(endpoint)
		if err != nil || resp3.StatusCode != http.StatusOK {
			t.Fatalf("aging cold GET = (%v, %v), want 200", resp3, err)
		}
		transportReadAllAndClose(t, resp3)
		if got := len(transportRequestsForPath(server.Requests(), "/mcp")); got != 2 {
			t.Fatalf("aging cold attach /mcp requests = %d, want 2", got)
		}
		refreshed, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found {
			t.Fatalf("LoadChallenge after aging refresh = (%+v, found=%v, err=%v)", refreshed, found, err)
		}
		if !refreshed.ObservedAt.Equal(agingNow) {
			t.Fatalf("aging challenge ObservedAt = %v, want refreshed %v", refreshed.ObservedAt, agingNow)
		}
	})

	t.Run("anonymous endpoint success skips metadata preflight", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp", transportChallengeResponse(server.URL+"/prm", "", "files:read files:write"))

		auth := NewAuthenticator(store, server.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		response, err := client.Get(endpoint)
		if response != nil {
			_ = response.Body.Close()
		}
		authErr := transportRequireAuthError(t, err, "cold connect without token")
		if authErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindNeedsAuth)
		}
		if authErr.Issuer != server.URL {
			t.Fatalf("error issuer = %q, want %q", authErr.Issuer, server.URL)
		}
		if authErr.Resource != endpoint {
			t.Fatalf("error resource = %q, want %q", authErr.Resource, endpoint)
		}
		if !slices.Equal(authErr.Scopes, []string{"files:read", "files:write"}) {
			t.Fatalf("error scopes = %v, want challenge scopes", authErr.Scopes)
		}

		requests := server.Requests()
		mcpRequests := transportRequestsForPath(requests, "/mcp")
		if len(mcpRequests) != 1 {
			t.Fatalf("/mcp request count = %d, want 1", len(mcpRequests))
		}
		if got := mcpRequests[0].Header.Get("Authorization"); got != "" {
			t.Fatalf("/mcp Authorization = %q, want empty", got)
		}
		if len(transportRequestsForPath(requests, "/prm")) != 1 {
			t.Fatalf("PRM requests = %v, want 1", server.RequestPaths())
		}
		if len(transportRequestsForPath(requests, "/.well-known/oauth-authorization-server")) != 1 {
			t.Fatalf("AS metadata requests = %v, want 1", server.RequestPaths())
		}

		challenge, found, err := store.LoadChallenge(endpoint)
		if err != nil {
			t.Fatalf("LoadChallenge: %v", err)
		}
		if !found {
			t.Fatal("challenge record was not written")
		}
		if challenge.Endpoint != endpoint {
			t.Fatalf("challenge endpoint = %q, want %q", challenge.Endpoint, endpoint)
		}
		if want := EndpointFingerprint(endpoint, &cfg); challenge.ConfigFingerprint != want {
			t.Fatalf("challenge fingerprint = %q, want %q", challenge.ConfigFingerprint, want)
		}
		if challenge.ResourceMetadataURL != server.URL+"/prm" {
			t.Fatalf("challenge metadata URL = %q, want %q", challenge.ResourceMetadataURL, server.URL+"/prm")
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
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp", transportChallengeResponse(server.URL+"/prm", "", "files:read"))
		seedTransportTokenWithResource(t, store, server.URL, endpoint, endpoint+"-other-resource", transportTestAccessToken, transportTestRefreshToken)

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		response, err := client.Get(endpoint)
		if response != nil {
			_ = response.Body.Close()
		}
		authErr := transportRequireAuthError(t, err, "resource mismatch")
		if authErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindNeedsAuth)
		}
		mcpRequests := transportRequestsForPath(server.Requests(), "/mcp")
		if len(mcpRequests) != 1 {
			t.Fatalf("/mcp request count = %d, want 1", len(mcpRequests))
		}
		if got := mcpRequests[0].Header.Get("Authorization"); got != "" {
			t.Fatalf("/mcp Authorization = %q, want empty", got)
		}
	})

	t.Run("unknown-length body is buffered and replayed on retry", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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

		mcpRequests := transportRequestsForPath(server.Requests(), "/mcp")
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
		store := newTransportTestStore(t)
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
		transportRequireAuthError(t, err, "non-replayable body")
		mcpRequests := transportRequestsForPath(server.Requests(), "/mcp")
		if len(mcpRequests) != 1 {
			t.Fatalf("/mcp request count = %d, want 1 (no retry)", len(mcpRequests))
		}
		if got := len(mcpRequests[0].Body); got != len(payload) {
			t.Fatalf("received body length = %d, want %d", got, len(payload))
		}
	})

	t.Run("replayable GetBody is preserved on outgoing requests", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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
	store := newTransportTestStore(t)
	auth := NewAuthenticator(store, nil)

	for _, withTimeout := range []bool{false, true} {
		tracker := &closeTrackingRoundTripper{}
		var opts ClientOptions
		if withTimeout {
			opts.RequestTimeout = func(*http.Request) time.Duration { return time.Second }
		}
		client, err := auth.NewHTTPClient(&http.Client{Transport: tracker}, transportRedirectEndpoint, transportTestConfig(), opts)
		if err != nil {
			t.Fatalf("NewHTTPClient(withTimeout=%v): %v", withTimeout, err)
		}
		client.CloseIdleConnections()
		if tracker.closed != 1 {
			t.Fatalf("CloseIdleConnections count (withTimeout=%v) = %d, want 1", withTimeout, tracker.closed)
		}
	}
	plain, err := auth.NewHTTPClient(&http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, nil })}, transportRedirectEndpoint, transportTestConfig(), ClientOptions{
		RequestTimeout: func(*http.Request) time.Duration { return time.Second },
	})
	if err != nil {
		t.Fatalf("NewHTTPClient(plain): %v", err)
	}
	plain.CloseIdleConnections()
}

func TestAuthenticator_ColdConnectRefreshesSecond401(t *testing.T) {
	t.Parallel()

	t.Run("second 401 refreshes once and retries with rotated token", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
		)
		script.handleJSON("/token", flowTestTokenSuccess(transportTestRefreshed, transportTestRotated, "files:read files:write"))
		seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		payload := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
		request, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(payload))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("POST %s: %v", endpoint, err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d (body %q)", response.StatusCode, http.StatusOK, transportReadAllAndClose(t, response))
		}
		transportReadAllAndClose(t, response)

		requests := server.Requests()
		paths := make([]string, len(requests))
		for i, request := range requests {
			paths[i] = request.Path
		}
		wantPaths := []string{"/mcp", "/prm", "/.well-known/oauth-authorization-server", "/mcp", "/token", "/mcp"}
		if !slices.Equal(paths, wantPaths) {
			t.Fatalf("request paths = %v, want %v", paths, wantPaths)
		}
		mcpRequests := transportRequestsForPath(requests, "/mcp")
		wantAuth := []string{"", "Bearer " + transportTestAccessToken, "Bearer " + transportTestRefreshed}
		for i, want := range wantAuth {
			if got := mcpRequests[i].Header.Get("Authorization"); got != want {
				t.Fatalf("/mcp request %d Authorization = %q, want %q", i, got, want)
			}
			if mcpRequests[i].Method != http.MethodPost {
				t.Fatalf("/mcp request %d method = %q, want POST", i, mcpRequests[i].Method)
			}
			if got := string(mcpRequests[i].Body); got != payload {
				t.Fatalf("/mcp request %d body = %q, want %q", i, got, payload)
			}
		}
		tokenRequests := transportRequestsForPath(requests, "/token")
		if len(tokenRequests) != 1 {
			t.Fatalf("/token request count = %d, want 1", len(tokenRequests))
		}
		record, found, err := store.LoadToken(server.URL, endpoint)
		if err != nil {
			t.Fatalf("LoadToken: %v", err)
		}
		if !found {
			t.Fatal("token record missing after refresh")
		}
		if record.AccessToken != transportTestRefreshed {
			t.Fatalf("stored access token = %q, want %q", record.AccessToken, transportTestRefreshed)
		}
	})

	t.Run("refresh failure returns typed auth error without further retry", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
		)
		script.handle("/token", oauthScriptResponse{
			Status: http.StatusBadRequest,
			JSON:   map[string]any{"error": "invalid_grant"},
		})
		seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		request, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"id":1}`))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		response, err := client.Do(request)
		if response != nil {
			_ = response.Body.Close()
		}
		authErr := transportRequireAuthError(t, err, "refresh failure")
		if authErr.Kind != ErrKindReauthRequired && authErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("error kind = %q, want reauth_required or needs_auth", authErr.Kind)
		}
		requests := server.Requests()
		if got := len(transportRequestsForPath(requests, "/mcp")); got != 2 {
			t.Fatalf("/mcp request count = %d, want 2", got)
		}
		if got := len(transportRequestsForPath(requests, "/token")); got != 1 {
			t.Fatalf("/token request count = %d, want 1", got)
		}
		challenge, found, err := store.LoadChallenge(endpoint)
		if err != nil {
			t.Fatalf("LoadChallenge: %v", err)
		}
		if !found {
			t.Fatal("challenge record was not written for failed refresh")
		}
		if want := EndpointFingerprint(endpoint, &cfg); challenge.ConfigFingerprint != want {
			t.Fatalf("challenge fingerprint = %q, want %q", challenge.ConfigFingerprint, want)
		}
	})
}

func TestAuthenticator_InsufficientScopeNoRetry(t *testing.T) {
	t.Parallel()

	t.Run("presented token forbidden records pending scopes without retry", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		issuer := server.URL
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, issuer)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportForbiddenResponse(server.URL+"/prm", "insufficient_scope", "files:write"),
			transportForbiddenResponse(server.URL+"/prm", "", "files:admin"),
			transportOKResponse(),
		)
		seedTransportToken(t, store, issuer, endpoint, transportTestAccessToken, transportTestRefreshToken)

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		warm, err := client.Get(endpoint)
		if err != nil {
			t.Fatalf("warm-up GET: %v", err)
		}
		if warm.StatusCode != http.StatusOK {
			t.Fatalf("warm-up status = %d, want %d", warm.StatusCode, http.StatusOK)
		}
		transportReadAllAndClose(t, warm)

		first, err := client.Get(endpoint)
		if first != nil {
			_ = first.Body.Close()
		}
		firstErr := transportRequireAuthError(t, err, "insufficient scope with error code")
		if firstErr.Kind != ErrKindInsufficientScope {
			t.Fatalf("error kind = %q, want %q", firstErr.Kind, ErrKindInsufficientScope)
		}
		if !slices.Equal(firstErr.Scopes, []string{"files:write"}) {
			t.Fatalf("error scopes = %v, want [files:write]", firstErr.Scopes)
		}
		if firstErr.Issuer != issuer {
			t.Fatalf("error issuer = %q, want %q", firstErr.Issuer, issuer)
		}
		if got := len(transportRequestsForPath(server.Requests(), "/mcp")); got != 3 {
			t.Fatalf("/mcp request count after first 403 = %d, want 3 (no retry)", got)
		}
		record, found, err := store.LoadToken(issuer, endpoint)
		if err != nil {
			t.Fatalf("LoadToken: %v", err)
		}
		if !found {
			t.Fatal("token record missing")
		}
		if !slices.Equal(record.PendingRequiredScopes, []string{"files:write"}) {
			t.Fatalf("pending scopes = %v, want [files:write]", record.PendingRequiredScopes)
		}
		if record.AccessToken != transportTestAccessToken {
			t.Fatalf("access token = %q, want unchanged %q", record.AccessToken, transportTestAccessToken)
		}
		challenge, found, err := store.LoadChallenge(endpoint)
		if err != nil {
			t.Fatalf("LoadChallenge: %v", err)
		}
		if !found {
			t.Fatal("challenge record was not written")
		}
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
		secondErr := transportRequireAuthError(t, err, "insufficient scope without error code")
		if secondErr.Kind != ErrKindInsufficientScope {
			t.Fatalf("error kind = %q, want %q", secondErr.Kind, ErrKindInsufficientScope)
		}
		if !slices.Equal(secondErr.Scopes, []string{"files:admin"}) {
			t.Fatalf("error scopes = %v, want [files:admin]", secondErr.Scopes)
		}
		if got := len(transportRequestsForPath(server.Requests(), "/mcp")); got != 4 {
			t.Fatalf("/mcp request count after second 403 = %d, want 4 (no retry)", got)
		}
		record, _, err = store.LoadToken(issuer, endpoint)
		if err != nil {
			t.Fatalf("LoadToken: %v", err)
		}
		if !slices.Equal(record.PendingRequiredScopes, []string{"files:write", "files:admin"}) {
			t.Fatalf("pending scopes = %v, want merged scopes", record.PendingRequiredScopes)
		}
		challenge, found, err = store.LoadChallenge(endpoint)
		if err != nil || !found {
			t.Fatalf("LoadChallenge after second 403 = (%+v, found=%v, err=%v)", challenge, found, err)
		}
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
		requests := server.Requests()
		if got := len(transportRequestsForPath(requests, "/mcp")); got != 5 {
			t.Fatalf("/mcp request count after granted call = %d, want 5", got)
		}
		mcpRequests := transportRequestsForPath(requests, "/mcp")
		if got := mcpRequests[4].Header.Get("Authorization"); got != "Bearer "+transportTestAccessToken {
			t.Fatalf("granted call Authorization = %q, want stored token", got)
		}
		if got := len(transportRequestsForPath(requests, "/token")); got != 0 {
			t.Fatalf("/token request count = %d, want 0", got)
		}
	})

	t.Run("cold forbidden without stored token records challenge", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp", transportForbiddenResponse(server.URL+"/prm", "insufficient_scope", "files:write"))

		auth := NewAuthenticator(store, server.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		response, err := client.Get(endpoint)
		if response != nil {
			_ = response.Body.Close()
		}
		authErr := transportRequireAuthError(t, err, "cold insufficient scope")
		if authErr.Kind != ErrKindInsufficientScope {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindInsufficientScope)
		}
		if !slices.Equal(authErr.Scopes, []string{"files:write"}) {
			t.Fatalf("error scopes = %v, want [files:write]", authErr.Scopes)
		}
		if got := len(transportRequestsForPath(server.Requests(), "/mcp")); got != 1 {
			t.Fatalf("/mcp request count = %d, want 1 (no retry)", got)
		}
		challenge, found, err := store.LoadChallenge(endpoint)
		if err != nil {
			t.Fatalf("LoadChallenge: %v", err)
		}
		if !found {
			t.Fatal("challenge record was not written")
		}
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
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		issuer := server.URL
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, issuer)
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
		authErr := transportRequireAuthError(t, err, "cold insufficient scope with record")
		if authErr.Kind != ErrKindInsufficientScope {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindInsufficientScope)
		}
		if !slices.Equal(authErr.Scopes, []string{"files:admin"}) {
			t.Fatalf("error scopes = %v, want [files:admin]", authErr.Scopes)
		}
		requests := server.Requests()
		mcpRequests := transportRequestsForPath(requests, "/mcp")
		if len(mcpRequests) != 1 {
			t.Fatalf("/mcp request count = %d, want 1 (no retry)", len(mcpRequests))
		}
		if got := mcpRequests[0].Header.Get("Authorization"); got != "" {
			t.Fatalf("cold request Authorization = %q, want empty", got)
		}
		record, found, err := store.LoadToken(issuer, endpoint)
		if err != nil {
			t.Fatalf("LoadToken: %v", err)
		}
		if !found {
			t.Fatal("token record missing")
		}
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
		mcpRequests = transportRequestsForPath(server.Requests(), "/mcp")
		if len(mcpRequests) != 2 || mcpRequests[1].Header.Get("Authorization") != "" {
			t.Fatalf("follow-up /mcp Authorization = %q, want empty (unpresented token must not be bound by cold 403)", mcpRequests[len(mcpRequests)-1].Header.Get("Authorization"))
		}
		challenge, found, err := store.LoadChallenge(endpoint)
		if err != nil {
			t.Fatalf("LoadChallenge: %v", err)
		}
		if !found {
			t.Fatal("challenge record was not written")
		}
		if len(challenge.Scopes) != 0 {
			t.Fatalf("challenge scopes = %v, want empty for insufficient_scope", challenge.Scopes)
		}
		if !slices.Equal(challenge.RequiredScopes, []string{"files:admin"}) {
			t.Fatalf("challenge required scopes = %v, want [files:admin]", challenge.RequiredScopes)
		}
	})

	t.Run("insufficient_scope preserves live challenge resource metadata", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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

		auth := NewAuthenticator(store, server.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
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

		response, err := client.Get(endpoint)
		if response != nil {
			_ = response.Body.Close()
		}
		authErr := transportRequireAuthError(t, err, "insufficient scope preserving metadata")
		if authErr.Kind != ErrKindInsufficientScope {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindInsufficientScope)
		}
		challenge, found, err := store.LoadChallenge(endpoint)
		if err != nil {
			t.Fatalf("LoadChallenge: %v", err)
		}
		if !found {
			t.Fatal("challenge record missing")
		}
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

func TestAuthenticator_GETAndDELETERefreshAndTypedError(t *testing.T) {
	t.Parallel()

	t.Run("GET and DELETE follow refresh retry path", func(t *testing.T) {
		t.Parallel()
		for _, method := range []string{http.MethodGet, http.MethodDelete} {
			t.Run(method, func(t *testing.T) {
				t.Parallel()
				store := newTransportTestStore(t)
				server, script := newTransportOAuthServer(t)
				endpoint := server.URL + "/mcp"
				cfg := transportTestConfig()
				transportScriptMetadata(script, server, endpoint, server.URL)
				script.handle("/mcp",
					transportChallengeResponse(server.URL+"/prm", "", "files:read"),
					transportChallengeResponse(server.URL+"/prm", "", "files:read"),
					transportOKResponse(),
				)
				script.handleJSON("/token", flowTestTokenSuccess(transportTestRefreshed, transportTestRotated, "files:read files:write"))
				seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)

				client := transportNewClient(t, store, server.Client, endpoint, cfg)
				request, err := http.NewRequest(method, endpoint, nil)
				if err != nil {
					t.Fatalf("NewRequest: %v", err)
				}
				response, err := client.Do(request)
				if err != nil {
					t.Fatalf("%s %s: %v", method, endpoint, err)
				}
				if response.StatusCode != http.StatusOK {
					t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
				}
				transportReadAllAndClose(t, response)

				requests := server.Requests()
				mcpRequests := transportRequestsForPath(requests, "/mcp")
				if len(mcpRequests) != 3 {
					t.Fatalf("/mcp request count = %d, want 3", len(mcpRequests))
				}
				wantAuth := []string{"", "Bearer " + transportTestAccessToken, "Bearer " + transportTestRefreshed}
				for i, want := range wantAuth {
					if mcpRequests[i].Method != method {
						t.Fatalf("/mcp request %d method = %q, want %q", i, mcpRequests[i].Method, method)
					}
					if got := mcpRequests[i].Header.Get("Authorization"); got != want {
						t.Fatalf("/mcp request %d Authorization = %q, want %q", i, got, want)
					}
				}
				if got := len(transportRequestsForPath(requests, "/token")); got != 1 {
					t.Fatalf("/token request count = %d, want 1", got)
				}
			})
		}
	})

	t.Run("second 401 is typed not plain status text", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		response, err := client.Get(endpoint)
		if response != nil {
			_ = response.Body.Close()
		}
		authErr := transportRequireAuthError(t, err, "second 401")
		if authErr.Kind != ErrKindReauthRequired && authErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("error kind = %q, want reauth_required or needs_auth", authErr.Kind)
		}
		requests := server.Requests()
		if got := len(transportRequestsForPath(requests, "/mcp")); got != 3 {
			t.Fatalf("/mcp request count = %d, want 3 (bounded)", got)
		}
		if got := len(transportRequestsForPath(requests, "/token")); got != 1 {
			t.Fatalf("/token request count = %d, want 1", got)
		}
		record, found, err := store.LoadToken(server.URL, endpoint)
		if err != nil {
			t.Fatalf("LoadToken: %v", err)
		}
		if !found {
			t.Fatal("token record missing after post-refresh 401")
		}
		if record.State != TokenStateReauthRequired {
			t.Fatalf("stored token state = %q, want %q", record.State, TokenStateReauthRequired)
		}

		followUp, err := client.Get(endpoint)
		if followUp != nil {
			_ = followUp.Body.Close()
		}
		followUpErr := transportRequireAuthError(t, err, "follow-up after post-refresh 401")
		if followUpErr.Kind != ErrKindReauthRequired {
			t.Fatalf("follow-up error kind = %q, want %q", followUpErr.Kind, ErrKindReauthRequired)
		}
		requests = server.Requests()
		if got := len(transportRequestsForPath(requests, "/token")); got != 1 {
			t.Fatalf("/token request count after follow-up = %d, want 1", got)
		}
		if got := len(transportRequestsForPath(requests, "/mcp")); got != 3 {
			t.Fatalf("/mcp request count after cleared-client follow-up = %d, want 3 (fenced without hitting wire)", got)
		}

		// A fresh client seeing the persisted reauth_required record sends one
		// cold request and fails without retrying or refreshing.
		freshClient := transportNewClient(t, store, server.Client, endpoint, cfg)
		freshResp, err := freshClient.Get(endpoint)
		if freshResp != nil {
			_ = freshResp.Body.Close()
		}
		freshErr := transportRequireAuthError(t, err, "fresh client after post-refresh 401")
		if freshErr.Kind != ErrKindReauthRequired {
			t.Fatalf("fresh client error kind = %q, want %q", freshErr.Kind, ErrKindReauthRequired)
		}
		requests = server.Requests()
		if got := len(transportRequestsForPath(requests, "/token")); got != 1 {
			t.Fatalf("/token request count after fresh client = %d, want 1", got)
		}
		if got := len(transportRequestsForPath(requests, "/mcp")); got != 4 {
			t.Fatalf("/mcp request count after fresh client = %d, want 4 (no retry)", got)
		}
	})

	t.Run("second 403 is typed insufficient scope without retry", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		issuer := server.URL
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, issuer)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportForbiddenResponse(server.URL+"/prm", "insufficient_scope", "files:admin"),
		)
		script.handleJSON("/token", flowTestTokenSuccess(transportTestRefreshed, transportTestRotated, ""))
		seedTransportToken(t, store, issuer, endpoint, transportTestAccessToken, transportTestRefreshToken)

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		response, err := client.Get(endpoint)
		if response != nil {
			_ = response.Body.Close()
		}
		authErr := transportRequireAuthError(t, err, "second 403")
		if authErr.Kind != ErrKindInsufficientScope {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindInsufficientScope)
		}
		if !slices.Equal(authErr.Scopes, []string{"files:admin"}) {
			t.Fatalf("error scopes = %v, want [files:admin]", authErr.Scopes)
		}
		requests := server.Requests()
		if got := len(transportRequestsForPath(requests, "/mcp")); got != 3 {
			t.Fatalf("/mcp request count = %d, want 3 (bounded)", got)
		}
		if got := len(transportRequestsForPath(requests, "/token")); got != 1 {
			t.Fatalf("/token request count = %d, want 1", got)
		}
		record, found, err := store.LoadToken(issuer, endpoint)
		if err != nil {
			t.Fatalf("LoadToken: %v", err)
		}
		if !found {
			t.Fatal("token record missing")
		}
		if !slices.Equal(record.PendingRequiredScopes, []string{"files:admin"}) {
			t.Fatalf("pending scopes = %v, want [files:admin]", record.PendingRequiredScopes)
		}
		challenge, found, err := store.LoadChallenge(endpoint)
		if err != nil {
			t.Fatalf("LoadChallenge: %v", err)
		}
		if !found {
			t.Fatal("challenge record missing")
		}
		if !slices.Equal(challenge.Scopes, []string{"files:read"}) {
			t.Fatalf("challenge scopes = %v, want preserved [files:read]", challenge.Scopes)
		}
		if !slices.Equal(challenge.RequiredScopes, []string{"files:admin"}) {
			t.Fatalf("challenge required scopes = %v, want [files:admin]", challenge.RequiredScopes)
		}
	})

	t.Run("failed responses are closed before retries and on terminal error", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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
		transportRequireAuthError(t, err, "terminal response body close check")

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
		store := newTransportTestStore(t)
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

	store := newTransportTestStore(t)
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

	t.Run("same-origin redirect keeps authorization", func(t *testing.T) {
		recorder.reset()
		response, err := client.Get(transportRedirectIssuer + "/start-same")
		if err != nil {
			t.Fatalf("GET start-same: %v", err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
		}
		transportReadAllAndClose(t, response)
		targets := recorder.requestsFor("/target-same")
		if len(targets) != 1 {
			t.Fatalf("/target-same request count = %d, want 1", len(targets))
		}
		if got := targets[0].authorization; got != "Bearer "+transportRedirectAccessTok {
			t.Fatalf("/target-same Authorization = %q, want bearer token", got)
		}
	})

	t.Run("cross-port redirect strips authorization without re-adding credentials", func(t *testing.T) {
		recorder.reset()
		response, err := client.Get(transportRedirectIssuer + "/start-port")
		if err != nil {
			t.Fatalf("GET start-port: %v", err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
		}
		transportReadAllAndClose(t, response)
		starts := recorder.requestsFor("/start-port")
		if len(starts) != 1 || starts[0].authorization != "Bearer "+transportRedirectAccessTok {
			t.Fatalf("/start-port requests = %+v, want one authenticated request", starts)
		}
		targets := recorder.requestsFor("/target-port")
		if len(targets) != 1 {
			t.Fatalf("/target-port request count = %d, want 1", len(targets))
		}
		if targets[0].host != "example.com:8443" {
			t.Fatalf("/target-port host = %q, want example.com:8443", targets[0].host)
		}
		if got := targets[0].authorization; got != "" {
			t.Fatalf("/target-port Authorization = %q, want empty", got)
		}
	})

	t.Run("cross-subdomain redirect strips authorization without re-adding credentials", func(t *testing.T) {
		recorder.reset()
		response, err := client.Get(transportRedirectIssuer + "/start-sub")
		if err != nil {
			t.Fatalf("GET start-sub: %v", err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
		}
		transportReadAllAndClose(t, response)
		starts := recorder.requestsFor("/start-sub")
		if len(starts) != 1 || starts[0].authorization != "Bearer "+transportRedirectAccessTok {
			t.Fatalf("/start-sub requests = %+v, want one authenticated request", starts)
		}
		targets := recorder.requestsFor("/target-sub")
		if len(targets) != 1 {
			t.Fatalf("/target-sub request count = %d, want 1", len(targets))
		}
		if targets[0].host != "sub.example.com" {
			t.Fatalf("/target-sub host = %q, want sub.example.com", targets[0].host)
		}
		if got := targets[0].authorization; got != "" {
			t.Fatalf("/target-sub Authorization = %q, want empty", got)
		}
	})

	t.Run("cross-origin redirect strips explicit authorization header", func(t *testing.T) {
		recorder.reset()
		request, err := http.NewRequest(http.MethodGet, transportRedirectIssuer+"/start-sub-explicit", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		request.Header.Set("Authorization", "Bearer explicit-token")
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("GET start-sub-explicit: %v", err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
		}
		transportReadAllAndClose(t, response)
		starts := recorder.requestsFor("/start-sub-explicit")
		if len(starts) != 1 || starts[0].authorization != "Bearer explicit-token" {
			t.Fatalf("/start-sub-explicit requests = %+v, want explicit header", starts)
		}
		targets := recorder.requestsFor("/target-sub-explicit")
		if len(targets) != 1 {
			t.Fatalf("/target-sub-explicit request count = %d, want 1", len(targets))
		}
		if got := targets[0].authorization; got != "" {
			t.Fatalf("/target-sub-explicit Authorization = %q, want empty", got)
		}
	})

	t.Run("two-hop cross-subdomain redirect does not re-copy authorization", func(t *testing.T) {
		recorder.reset()
		request, err := http.NewRequest(http.MethodGet, transportRedirectIssuer+"/start-sub-two", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		request.Header.Set("Authorization", "Bearer explicit-token")
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("GET start-sub-two: %v", err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
		}
		transportReadAllAndClose(t, response)
		starts := recorder.requestsFor("/start-sub-two")
		if len(starts) != 1 || starts[0].authorization != "Bearer explicit-token" {
			t.Fatalf("/start-sub-two requests = %+v, want explicit header", starts)
		}
		hops := recorder.requestsFor("/hop-sub")
		if len(hops) != 1 || hops[0].host != "sub.example.com" {
			t.Fatalf("/hop-sub requests = %+v, want one request to sub.example.com", hops)
		}
		if got := hops[0].authorization; got != "" {
			t.Fatalf("/hop-sub Authorization = %q, want empty", got)
		}
		targets := recorder.requestsFor("/target-sub-two")
		if len(targets) != 1 || targets[0].host != "sub.example.com" {
			t.Fatalf("/target-sub-two requests = %+v, want one request to sub.example.com", targets)
		}
		if got := targets[0].authorization; got != "" {
			t.Fatalf("/target-sub-two Authorization = %q, want empty", got)
		}
	})

	t.Run("two-hop cross-port redirect does not re-copy authorization", func(t *testing.T) {
		recorder.reset()
		request, err := http.NewRequest(http.MethodGet, transportRedirectIssuer+"/start-port-two", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		request.Header.Set("Authorization", "Bearer explicit-token")
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("GET start-port-two: %v", err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
		}
		transportReadAllAndClose(t, response)
		starts := recorder.requestsFor("/start-port-two")
		if len(starts) != 1 || starts[0].authorization != "Bearer explicit-token" {
			t.Fatalf("/start-port-two requests = %+v, want explicit header", starts)
		}
		hops := recorder.requestsFor("/hop-port")
		if len(hops) != 1 || hops[0].host != "example.com:8443" {
			t.Fatalf("/hop-port requests = %+v, want one request to example.com:8443", hops)
		}
		if got := hops[0].authorization; got != "" {
			t.Fatalf("/hop-port Authorization = %q, want empty", got)
		}
		targets := recorder.requestsFor("/target-port-two")
		if len(targets) != 1 || targets[0].host != "example.com:8443" {
			t.Fatalf("/target-port-two requests = %+v, want one request to example.com:8443", targets)
		}
		if got := targets[0].authorization; got != "" {
			t.Fatalf("/target-port-two Authorization = %q, want empty", got)
		}
	})

	t.Run("cross-origin bounce-back redirect does not re-attach credentials", func(t *testing.T) {
		recorder.reset()
		response, err := client.Get(transportRedirectIssuer + "/start-bounce")
		if err != nil {
			t.Fatalf("GET start-bounce: %v", err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d", response.StatusCode, http.StatusOK)
		}
		transportReadAllAndClose(t, response)
		starts := recorder.requestsFor("/start-bounce")
		if len(starts) != 1 || starts[0].authorization != "Bearer "+transportRedirectAccessTok {
			t.Fatalf("/start-bounce requests = %+v, want one authenticated request", starts)
		}
		cross := recorder.requestsFor("/bounce")
		if len(cross) != 1 || cross[0].host != "sub.example.com" {
			t.Fatalf("/bounce requests = %+v, want one request to sub.example.com", cross)
		}
		if got := cross[0].authorization; got != "" {
			t.Fatalf("/bounce Authorization = %q, want empty", got)
		}
		back := recorder.requestsFor("/target-bounce")
		if len(back) != 1 || back[0].host != "example.com" {
			t.Fatalf("/target-bounce requests = %+v, want one request to example.com", back)
		}
		if got := back[0].authorization; got != "" {
			t.Fatalf("/target-bounce Authorization = %q, want empty", got)
		}
	})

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

func TestAuthenticator_RequestTimeoutPolicy(t *testing.T) {
	t.Parallel()

	store := newTransportTestStore(t)
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "streaming not supported", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "one\n")
			flusher.Flush()
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "two\n")
			flusher.Flush()
		case http.MethodPost, http.MethodDelete:
			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(closeRelease)

	endpoint := server.URL + "/mcp"
	observer := &transportTimeoutObserver{base: http.DefaultTransport}
	base := &http.Client{Transport: observer}
	auth := NewAuthenticator(store, base)
	var callbackMu sync.Mutex
	callbackMethods := make([]string, 0, 3)
	client, err := auth.NewHTTPClient(base, endpoint, Config{}, ClientOptions{
		RequestTimeout: func(request *http.Request) time.Duration {
			callbackMu.Lock()
			callbackMethods = append(callbackMethods, request.Method)
			callbackMu.Unlock()
			switch request.Method {
			case http.MethodPost, http.MethodDelete:
				return 80 * time.Millisecond
			default:
				return 0
			}
		},
	})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}

	streamResponse, err := client.Get(endpoint)
	if err != nil {
		t.Fatalf("streaming GET: %v", err)
	}
	if streamResponse.StatusCode != http.StatusOK {
		_ = streamResponse.Body.Close()
		t.Fatalf("streaming GET status = %d, want %d", streamResponse.StatusCode, http.StatusOK)
	}
	reader := bufio.NewReader(streamResponse.Body)
	firstLine, err := reader.ReadString('\n')
	if err != nil {
		_ = streamResponse.Body.Close()
		t.Fatalf("read first stream chunk: %v", err)
	}
	if firstLine != "one\n" {
		_ = streamResponse.Body.Close()
		t.Fatalf("first stream chunk = %q, want %q", firstLine, "one\n")
	}

	postRequest, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{}`))
	if err != nil {
		_ = streamResponse.Body.Close()
		t.Fatalf("NewRequest POST: %v", err)
	}
	postErr := transportDoWithin(t, client, postRequest)
	if !errors.Is(postErr, context.DeadlineExceeded) {
		_ = streamResponse.Body.Close()
		t.Fatalf("delayed POST error = %v, want context deadline exceeded", postErr)
	}

	deleteRequest, err := http.NewRequest(http.MethodDelete, endpoint, nil)
	if err != nil {
		_ = streamResponse.Body.Close()
		t.Fatalf("NewRequest DELETE: %v", err)
	}
	deleteErr := transportDoWithin(t, client, deleteRequest)
	if !errors.Is(deleteErr, context.DeadlineExceeded) {
		_ = streamResponse.Body.Close()
		t.Fatalf("delayed DELETE error = %v, want context deadline exceeded", deleteErr)
	}

	closeRelease()
	secondLine, err := reader.ReadString('\n')
	if err != nil {
		_ = streamResponse.Body.Close()
		t.Fatalf("read second stream chunk after timeout requests: %v", err)
	}
	if secondLine != "two\n" {
		_ = streamResponse.Body.Close()
		t.Fatalf("second stream chunk = %q, want %q", secondLine, "two\n")
	}
	if err := streamResponse.Body.Close(); err != nil {
		t.Fatalf("close stream response: %v", err)
	}

	deadlines := observer.deadlinesByMethod()
	getDeadlines, ok := deadlines[http.MethodGet]
	if !ok || len(getDeadlines) != 1 {
		t.Fatalf("GET observations = %v, want exactly one", getDeadlines)
	}
	if getDeadlines[0] {
		t.Fatal("streaming GET received a request deadline, want none")
	}
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		observed, ok := deadlines[method]
		if !ok || len(observed) != 1 {
			t.Fatalf("%s observations = %v, want exactly one", method, observed)
		}
		if !observed[0] {
			t.Fatalf("%s request had no deadline, want bounded by RequestTimeout", method)
		}
	}
	callbackMu.Lock()
	callbackSnapshot := slices.Clone(callbackMethods)
	callbackMu.Unlock()
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		if !slices.Contains(callbackSnapshot, method) {
			t.Fatalf("RequestTimeout callback saw %v, want %s", callbackSnapshot, method)
		}
	}
}

func TestAuthenticator_RequestTimeoutIgnoresInheritedClientTimeout(t *testing.T) {
	t.Parallel()

	store := newTransportTestStore(t)
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(closeRelease)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			flusher, ok := w.(http.Flusher)
			if !ok {
				http.Error(w, "streaming not supported", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "one\n")
			flusher.Flush()
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, "two\n")
			flusher.Flush()
		case http.MethodDelete:
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)

	endpoint := server.URL + "/mcp"
	auth := NewAuthenticator(store, &http.Client{Timeout: 20 * time.Millisecond})
	client, err := auth.NewHTTPClient(nil, endpoint, Config{}, ClientOptions{
		RequestTimeout: func(request *http.Request) time.Duration {
			if request.Method == http.MethodDelete {
				return 80 * time.Millisecond
			}
			return 0
		},
	})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	if client.Timeout != 0 {
		t.Fatalf("client timeout = %v, want 0 when base is omitted", client.Timeout)
	}

	streamResponse, err := client.Get(endpoint)
	if err != nil {
		t.Fatalf("streaming GET: %v", err)
	}
	if streamResponse.StatusCode != http.StatusOK {
		_ = streamResponse.Body.Close()
		t.Fatalf("streaming GET status = %d, want %d", streamResponse.StatusCode, http.StatusOK)
	}
	reader := bufio.NewReader(streamResponse.Body)
	firstLine, err := reader.ReadString('\n')
	if err != nil {
		_ = streamResponse.Body.Close()
		t.Fatalf("read first stream chunk: %v", err)
	}
	if firstLine != "one\n" {
		_ = streamResponse.Body.Close()
		t.Fatalf("first stream chunk = %q, want %q", firstLine, "one\n")
	}

	deleteRequest, err := http.NewRequest(http.MethodDelete, endpoint, nil)
	if err != nil {
		_ = streamResponse.Body.Close()
		t.Fatalf("NewRequest DELETE: %v", err)
	}
	deleteErr := transportDoWithin(t, client, deleteRequest)
	if !errors.Is(deleteErr, context.DeadlineExceeded) {
		_ = streamResponse.Body.Close()
		t.Fatalf("delayed DELETE error = %v, want context deadline exceeded", deleteErr)
	}

	closeRelease()
	secondLine, err := reader.ReadString('\n')
	if err != nil {
		_ = streamResponse.Body.Close()
		t.Fatalf("read second stream chunk after timeout request: %v", err)
	}
	if secondLine != "two\n" {
		_ = streamResponse.Body.Close()
		t.Fatalf("second stream chunk = %q, want %q", secondLine, "two\n")
	}
	if err := streamResponse.Body.Close(); err != nil {
		t.Fatalf("close stream response: %v", err)
	}
}

func TestAuthenticator_PerTransportTokenManagerHTTPClient(t *testing.T) {
	t.Parallel()

	store := newTransportTestStore(t)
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

	store := newTransportTestStore(t)
	const (
		oldAccess  = "stale-access-token"
		newAccess  = "fresh-access-token"
		oldRefresh = "stale-refresh-token"
		newRefresh = "fresh-refresh-token"
	)
	bReceived := make(chan struct{})
	releaseB := make(chan struct{})
	var releaseBOnce sync.Once
	closeReleaseB := func() { releaseBOnce.Do(func() { close(releaseB) }) }

	var (
		mu               sync.Mutex
		serverURL        string
		started          bool
		oldTokenRequests int
		newTokenRequests int
		tokenCalls       int
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			authorization := r.Header.Get("Authorization")
			mu.Lock()
			baseURL := serverURL
			raceStarted := started
			if !raceStarted {
				mu.Unlock()
				if authorization == "Bearer "+oldAccess {
					writeTransportJSON(w, http.StatusOK, map[string]any{"ok": true})
					return
				}
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(baseURL+"/prm", "", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if authorization == "Bearer "+oldAccess {
				oldTokenRequests++
				n := oldTokenRequests
				mu.Unlock()
				if n == 1 {
					close(bReceived)
					select {
					case <-releaseB:
					case <-r.Context().Done():
						return
					}
				}
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(baseURL+"/prm", "", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if authorization == "Bearer "+newAccess {
				newTokenRequests++
				mu.Unlock()
				writeTransportJSON(w, http.StatusOK, map[string]any{"ok": true})
				return
			}
			mu.Unlock()
			w.Header().Set("WWW-Authenticate", transportChallengeHeader(baseURL+"/prm", "", "files:read"))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		baseURL := serverURL
		switch r.URL.Path {
		case "/prm":
			mu.Unlock()
			writeTransportJSON(w, http.StatusOK, flowTestProtectedResource(baseURL+"/mcp", []string{"files:read", "files:write"}, baseURL))
		case "/.well-known/oauth-authorization-server":
			mu.Unlock()
			metadata := oauthAuthServerMetadata(baseURL)
			metadata["authorization_endpoint"] = baseURL + "/authorize"
			metadata["token_endpoint"] = baseURL + "/token"
			writeTransportJSON(w, http.StatusOK, metadata)
		case "/token":
			tokenCalls++
			mu.Unlock()
			writeTransportJSON(w, http.StatusOK, flowTestTokenSuccess(newAccess, newRefresh, "files:read files:write"))
		default:
			mu.Unlock()
			http.NotFound(w, r)
		}
	})
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	t.Cleanup(closeReleaseB)
	mu.Lock()
	serverURL = server.URL
	mu.Unlock()

	endpoint := server.URL + "/mcp"
	cfg := transportTestConfig()
	seedTransportToken(t, store, server.URL, endpoint, oldAccess, oldRefresh)
	auth := NewAuthenticator(store, server.Client())
	client, err := auth.NewHTTPClient(server.Client(), endpoint, cfg, ClientOptions{})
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

	mu.Lock()
	started = true
	mu.Unlock()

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
	awaitResult := func(results <-chan getResult, what string) getResult {
		t.Helper()
		select {
		case result := <-results:
			return result
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", what)
			return getResult{}
		}
	}

	secondResult := sendGet()
	awaitManagerSignal(t, bReceived, "second stale-token request to reach server")
	firstResult := sendGet()
	first := awaitResult(firstResult, "first concurrent GET")
	if first.err != nil {
		t.Fatalf("first concurrent GET: %v", first.err)
	}
	if first.status != http.StatusOK {
		t.Fatalf("first concurrent GET status = %d, want %d", first.status, http.StatusOK)
	}

	closeReleaseB()
	second := awaitResult(secondResult, "second concurrent GET")
	if second.err != nil {
		t.Fatalf("second concurrent GET: %v", second.err)
	}
	if second.status != http.StatusOK {
		t.Fatalf("second concurrent GET status = %d, want %d", second.status, http.StatusOK)
	}

	mu.Lock()
	gotTokenCalls := tokenCalls
	gotOldRequests := oldTokenRequests
	gotNewRequests := newTokenRequests
	mu.Unlock()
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

func transportDoWithin(t *testing.T, client *http.Client, request *http.Request) error {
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
		t.Fatalf("%s %s did not return within test deadline", request.Method, request.URL)
		return nil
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

type transportTimeoutObserver struct {
	base http.RoundTripper
	mu   sync.Mutex
	list []transportTimeoutObservation
}

type transportTimeoutObservation struct {
	method      string
	path        string
	hasDeadline bool
}

func (t *transportTimeoutObserver) RoundTrip(request *http.Request) (*http.Response, error) {
	_, hasDeadline := request.Context().Deadline()
	t.mu.Lock()
	t.list = append(t.list, transportTimeoutObservation{
		method:      request.Method,
		path:        request.URL.Path,
		hasDeadline: hasDeadline,
	})
	t.mu.Unlock()
	return t.base.RoundTrip(request)
}

func (t *transportTimeoutObserver) deadlinesByMethod() map[string][]bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	deadlines := make(map[string][]bool)
	for _, observation := range t.list {
		if observation.path != "/mcp" {
			continue
		}
		deadlines[observation.method] = append(deadlines[observation.method], observation.hasDeadline)
	}
	return deadlines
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

		select {
		case <-contended:
		case <-time.After(5 * time.Second):
			t.Fatal("cold connector did not wait on active refresh_pending lock")
		}
		rotated := record
		rotated.AccessToken = transportTestRefreshed
		rotated.RefreshToken = transportTestRotated
		rotated.State = TokenStateOK
		if err := holderLock.Save(rotated); err != nil {
			t.Fatalf("Save rotated token: %v", err)
		}
		holderLock.Unlock()

		var res getResult
		select {
		case res = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for cold GET after lock release")
		}
		if res.err != nil {
			t.Fatalf("GET after refresh_pending completed: %v", res.err)
		}
		if res.resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want %d", res.resp.StatusCode, http.StatusOK)
		}
		transportReadAllAndClose(t, res.resp)
		mcpRequests := transportRequestsForPath(server.Requests(), "/mcp")
		if len(mcpRequests) != 2 {
			t.Fatalf("mcp request count = %d, want 2", len(mcpRequests))
		}
		if got := mcpRequests[1].Header.Get("Authorization"); got != "Bearer "+transportTestRefreshed {
			t.Fatalf("retried Authorization = %q, want %q", got, "Bearer "+transportTestRefreshed)
		}
		if tokenReqs := transportRequestsForPath(server.Requests(), "/token"); len(tokenReqs) != 0 {
			t.Fatalf("unexpected token requests = %d, want 0", len(tokenReqs))
		}
	})

	t.Run("crashed refresh_pending transitions to reauth_required", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp", transportChallengeResponse(server.URL+"/prm", "", "files:read"))
		record := seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)
		record.State = TokenStateRefreshPending
		saveStoreTestToken(t, store, record)

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		resp, err := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := transportRequireAuthError(t, err, "crashed refresh_pending")
		if authErr.Kind != ErrKindReauthRequired {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindReauthRequired)
		}
		if authErr.Issuer != server.URL {
			t.Fatalf("error issuer = %q, want %q", authErr.Issuer, server.URL)
		}
		stored, found, loadErr := store.LoadToken(server.URL, endpoint)
		if loadErr != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, loadErr)
		}
		if stored.State != TokenStateReauthRequired {
			t.Fatalf("on-disk token state = %q, want %q", stored.State, TokenStateReauthRequired)
		}
		if tokenReqs := transportRequestsForPath(server.Requests(), "/token"); len(tokenReqs) != 0 {
			t.Fatalf("unexpected token requests = %d, want 0", len(tokenReqs))
		}
	})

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
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := client.Do(req)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := transportRequireAuthError(t, err, "lock wait deadline")
		if authErr.Kind != ErrKindTransient {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindTransient)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
		stored, found, loadErr := holderStore.LoadToken(server.URL, endpoint)
		if loadErr != nil || !found || stored.State != TokenStateRefreshPending {
			t.Fatalf("on-disk token = (%+v, found=%v, err=%v), want still refresh_pending", stored, found, loadErr)
		}
	})

	t.Run("compatible reauth_required record returns ErrKindReauthRequired", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp", transportChallengeResponse(server.URL+"/prm", "", "files:read"))
		record := seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)
		record.State = TokenStateReauthRequired
		saveStoreTestToken(t, store, record)

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		resp, err := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := transportRequireAuthError(t, err, "stored reauth_required")
		if authErr.Kind != ErrKindReauthRequired {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindReauthRequired)
		}
		if authErr.Issuer != server.URL {
			t.Fatalf("error issuer = %q, want %q", authErr.Issuer, server.URL)
		}
	})
}

func TestAuthenticator_Retry401GuardsAndDetachedContext(t *testing.T) {
	t.Parallel()

	t.Run("retry 401 does not clobber concurrently written fresh login credential", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handleJSON("/token", tokenManagerSuccessJSON(transportTestRefreshed, transportTestRotated))
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportChallengeResponse(server.URL+"/prm", "invalid_token", "files:read"),
			transportChallengeResponse(server.URL+"/prm", "invalid_token", "files:read"),
		)
		original := seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)

		// Simulate a concurrent CompleteLogin writing generation 2 right as the
		// server rejects the refreshed token on retry.
		baseTransport := server.Client.Transport
		wrappedClient := *server.Client
		wrappedClient.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			resp, err := baseTransport.RoundTrip(request)
			if err == nil && request.URL.Path == "/mcp" && request.Header.Get("Authorization") == "Bearer "+transportTestRefreshed {
				fresh := original
				fresh.AccessToken = "fresh-login-access-token"
				fresh.RefreshToken = "fresh-login-refresh-token"
				fresh.SignInGeneration = original.SignInGeneration + 1
				fresh.State = TokenStateOK
				saveStoreTestToken(t, store, fresh)
			}
			return resp, err
		})

		auth := NewAuthenticator(store, server.Client)
		client, err := auth.NewHTTPClient(&wrappedClient, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		resp, err := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := transportRequireAuthError(t, err, "retry 401 after fresh login")
		if authErr.Kind != ErrKindReauthRequired {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindReauthRequired)
		}
		stored, found, loadErr := store.LoadToken(server.URL, endpoint)
		if loadErr != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, loadErr)
		}
		if stored.State != TokenStateOK || stored.AccessToken != "fresh-login-access-token" || stored.SignInGeneration != original.SignInGeneration+1 {
			t.Fatalf("fresh login credential was clobbered: %+v", stored)
		}
	})

	t.Run("retry 401 persists reauth_required even if request context cancels on arrival", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handleJSON("/token", tokenManagerSuccessJSON(transportTestRefreshed, transportTestRotated))
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportChallengeResponse(server.URL+"/prm", "invalid_token", "files:read"),
			transportChallengeResponse(server.URL+"/prm", "invalid_token", "files:read"),
		)
		seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)

		reqCtx, reqCancel := context.WithCancel(context.Background())
		defer reqCancel()
		baseTransport := server.Client.Transport
		wrappedClient := *server.Client
		wrappedClient.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			resp, err := baseTransport.RoundTrip(request)
			if err == nil && request.URL.Path == "/mcp" && request.Header.Get("Authorization") == "Bearer "+transportTestRefreshed {
				reqCancel()
			}
			return resp, err
		})

		auth := NewAuthenticator(store, server.Client)
		client, err := auth.NewHTTPClient(&wrappedClient, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := client.Do(req)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := transportRequireAuthError(t, err, "retry 401 with canceled ctx")
		if authErr.Kind != ErrKindReauthRequired {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindReauthRequired)
		}
		if errors.Is(err, context.Canceled) {
			t.Fatalf("MarkReauthRequired failed due to canceled request ctx: %v", err)
		}
		stored, found, loadErr := store.LoadToken(server.URL, endpoint)
		if loadErr != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, loadErr)
		}
		if stored.State != TokenStateReauthRequired {
			t.Fatalf("on-disk state = %q, want %q", stored.State, TokenStateReauthRequired)
		}
	})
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
			store := newTransportTestStore(t)
			server, script := newTransportOAuthServer(t)
			endpoint := server.URL + "/mcp"
			cfg := transportTestConfig()
			transportScriptMetadata(script, server, endpoint, server.URL)
			script.handle("/mcp", oauthScriptResponse{
				Status:  http.StatusForbidden,
				Headers: tc.headers,
				Body:    "rbac-denied-body",
			})

			client := transportNewClient(t, store, server.Client, endpoint, cfg)
			resp, err := client.Get(endpoint)
			if err != nil {
				t.Fatalf("cold non-step-up 403 returned error %v, want original response unchanged", err)
			}
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", resp.StatusCode)
			}
			if body := transportReadAllAndClose(t, resp); body != "rbac-denied-body" {
				t.Fatalf("body = %q, want rbac-denied-body", body)
			}
			if paths := server.RequestPaths(); !slices.Equal(paths, []string{"/mcp"}) {
				t.Fatalf("request paths = %v, want only [/mcp] with no PRM discovery", paths)
			}
			if _, found, loadErr := store.LoadChallenge(endpoint); loadErr != nil || found {
				t.Fatalf("LoadChallenge = (found=%v, err=%v), want no challenge recorded", found, loadErr)
			}
		})

		t.Run("presented/"+tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTransportTestStore(t)
			server, script := newTransportOAuthServer(t)
			endpoint := server.URL + "/mcp"
			cfg := transportTestConfig()
			transportScriptMetadata(script, server, endpoint, server.URL)
			script.handle("/mcp",
				transportChallengeResponse(server.URL+"/prm", "", "files:read"),
				transportOKResponse(),
				oauthScriptResponse{
					Status:  http.StatusForbidden,
					Headers: tc.headers,
					Body:    "rbac-denied-body",
				},
				transportOKResponse(),
			)
			seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)

			client := transportNewClient(t, store, server.Client, endpoint, cfg)
			warm, err := client.Get(endpoint)
			if err != nil || warm.StatusCode != http.StatusOK {
				t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
			}
			transportReadAllAndClose(t, warm)
			if err := store.DeleteChallenge(endpoint); err != nil {
				t.Fatalf("DeleteChallenge: %v", err)
			}
			server.ResetRequests()

			resp, err := client.Get(endpoint)
			if err != nil {
				t.Fatalf("presented non-step-up 403 returned error %v, want original response unchanged", err)
			}
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", resp.StatusCode)
			}
			if body := transportReadAllAndClose(t, resp); body != "rbac-denied-body" {
				t.Fatalf("body = %q, want rbac-denied-body", body)
			}
			if paths := server.RequestPaths(); !slices.Equal(paths, []string{"/mcp"}) {
				t.Fatalf("request paths = %v, want only [/mcp]", paths)
			}
			if _, found, loadErr := store.LoadChallenge(endpoint); loadErr != nil || found {
				t.Fatalf("LoadChallenge = (found=%v, err=%v), want no challenge recorded", found, loadErr)
			}
			// Credential remains intact for subsequent requests.
			next, err := client.Get(endpoint)
			if err != nil || next.StatusCode != http.StatusOK {
				t.Fatalf("follow-up GET after 403: resp=%v err=%v", next, err)
			}
			transportReadAllAndClose(t, next)
			mcpReqs := transportRequestsForPath(server.Requests(), "/mcp")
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
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp", transportChallengeResponse(server.URL+"/prm", "", ""))
		existing := flowTestChallenge(
			endpoint,
			EndpointFingerprint(endpoint, &cfg),
			server.URL+"/old-prm",
			[]string{"daemon:read"},
			[]string{"daemon:write"},
			transportTestNow.Add(-time.Minute),
		)
		saveFlowTestChallenge(t, store, existing)

		auth := NewAuthenticator(store, server.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		resp, err := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		transportRequireAuthError(t, err, "probe without scope")

		challenge, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v)", challenge, found, err)
		}
		if challenge.ResourceMetadataURL != server.URL+"/prm" {
			t.Fatalf("ResourceMetadataURL = %q, want refreshed %q", challenge.ResourceMetadataURL, server.URL+"/prm")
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
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp",
			transportForbiddenResponse(server.URL+"/prm", "insufficient_scope", "files:write"),
			transportForbiddenResponse(server.URL+"/prm", "insufficient_scope", "files:admin files:write"),
		)

		auth := NewAuthenticator(store, server.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		for range 2 {
			resp, getErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			authErr := transportRequireAuthError(t, getErr, "cold 403 step-up")
			if authErr.Kind != ErrKindInsufficientScope {
				t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindInsufficientScope)
			}
		}
		challenge, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v)", challenge, found, err)
		}
		if !slices.Equal(challenge.RequiredScopes, []string{"files:write", "files:admin"}) {
			t.Fatalf("RequiredScopes = %v, want union [files:write files:admin]", challenge.RequiredScopes)
		}
	})
}

func TestAuthenticator_ExpiredNewerCredentialAndRefreshGuard(t *testing.T) {
	t.Parallel()

	t.Run("stale T1 with expired T2 on disk refreshes T2 instead of poisoning it", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportOKResponse(),
		)
		script.handleJSON("/token", flowTestTokenSuccess("fresh-t3-token", "fresh-r3-refresh", "files:read files:write"))
		seedTransportToken(t, store, server.URL, endpoint, "stale-t1-token", "old-r1-refresh")

		auth := NewAuthenticator(store, server.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
		}
		transportReadAllAndClose(t, warm)

		// Simulate another process having rotated T1 -> T2 earlier, after which T2 expired.
		expiredAt := transportTestNow.Add(-time.Minute)
		expiredT2 := seedTransportToken(t, store, server.URL, endpoint, "expired-t2-token", "valid-r2-refresh")
		expiredT2.Expiry = &expiredAt
		saveStoreTestToken(t, store, expiredT2)
		server.ResetRequests()

		resp, err := client.Get(endpoint)
		if err != nil {
			t.Fatalf("GET with stale T1 and expired T2: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		transportReadAllAndClose(t, resp)

		mcpReqs := transportRequestsForPath(server.Requests(), "/mcp")
		if len(mcpReqs) != 1 {
			t.Fatalf("/mcp requests = %d, want 1 (proactively refreshed T3 without sending stale T1 or expired T2)", len(mcpReqs))
		}
		if got := mcpReqs[0].Header.Get("Authorization"); got != "Bearer fresh-t3-token" {
			t.Fatalf("/mcp Authorization = %q, want refreshed T3 (never stale T1 or expired T2)", got)
		}
		tokenReqs := transportRequestsForPath(server.Requests(), "/token")
		if len(tokenReqs) != 1 {
			t.Fatalf("/token requests = %d, want 1", len(tokenReqs))
		}
		stored, found, loadErr := store.LoadToken(server.URL, endpoint)
		if loadErr != nil || !found {
			t.Fatalf("LoadToken = (%+v, found=%v, err=%v)", stored, found, loadErr)
		}
		if stored.State != TokenStateOK || stored.AccessToken != "fresh-t3-token" {
			t.Fatalf("stored token = %+v, want ok with fresh-t3-token", stored)
		}
	})

	t.Run("in-flight stale T1 401 with expired T2 on disk refreshes T2 instead of poisoning it", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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
				_ = json.NewEncoder(w).Encode(testCustomASMetadata(srvURL))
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
		select {
		case <-inFlight:
		case <-time.After(5 * time.Second):
			t.Fatal("in-flight stale T1 never reached /mcp")
		}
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
		store := newTransportTestStore(t)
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
		if tokenReqs := transportRequestsForPath(oauthServer.Requests(), "/token"); len(tokenReqs) != 1 {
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
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
		)
		script.handleJSON("/token", flowTestTokenSuccess("cold-refreshed-token", "cold-rotated-refresh", "files:read files:write"))
		expiredAt := transportTestNow.Add(-time.Minute)
		expired := seedTransportToken(t, store, server.URL, endpoint, "expired-cold-token", "valid-cold-refresh")
		expired.Expiry = &expiredAt
		saveStoreTestToken(t, store, expired)

		auth := NewAuthenticator(store, server.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		resp, err := client.Get(endpoint)
		if err != nil {
			t.Fatalf("cold GET with expired ok token: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		transportReadAllAndClose(t, resp)

		mcpReqs := transportRequestsForPath(server.Requests(), "/mcp")
		if len(mcpReqs) != 2 {
			t.Fatalf("/mcp requests = %d, want 2 (anonymous then refreshed)", len(mcpReqs))
		}
		if got := mcpReqs[0].Header.Get("Authorization"); got != "" {
			t.Fatalf("first /mcp Authorization = %q, want empty", got)
		}
		if got := mcpReqs[1].Header.Get("Authorization"); got != "Bearer cold-refreshed-token" {
			t.Fatalf("retried /mcp Authorization = %q, want refreshed bearer", got)
		}
		if tokenReqs := transportRequestsForPath(server.Requests(), "/token"); len(tokenReqs) != 1 {
			t.Fatalf("/token requests = %d, want 1", len(tokenReqs))
		}
	})

	t.Run("reused concurrent tokens rejected with 401 never mark reauth_required without attempted refresh", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, server, endpoint, server.URL)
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
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
		}
		transportReadAllAndClose(t, warm)
		server.ResetRequests()

		resp, err := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := transportRequireAuthError(t, err, "reused concurrent tokens rejected")
		if authErr.Kind != ErrKindReauthRequired {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindReauthRequired)
		}
		if tokenReqs := transportRequestsForPath(server.Requests(), "/token"); len(tokenReqs) != 0 {
			t.Fatalf("/token requests = %d, want 0 (reused concurrent tokens)", len(tokenReqs))
		}
		stored, found, loadErr := store.LoadToken(server.URL, endpoint)
		if loadErr != nil || !found {
			t.Fatalf("LoadToken = (%+v, found=%v, err=%v)", stored, found, loadErr)
		}
		if stored.State != TokenStateOK || stored.AccessToken != "t4-access" {
			t.Fatalf("on-disk token = %+v, want t4-access left ok (never marked reauth_required without attempted refresh)", stored)
		}
	})
}

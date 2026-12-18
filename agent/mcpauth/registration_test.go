package mcpauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newRegistrationTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(filepath.Join(t.TempDir(), "mcp-oauth"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	return store
}

func newQuietTLSServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func registrationTestMeta(server *oauthTestServer) AuthServerMeta {
	return AuthServerMeta{
		Issuer:                        server.URL,
		AuthorizationEndpoint:         server.URL + "/authorize",
		TokenEndpoint:                 server.URL + "/token",
		RegistrationEndpoint:          server.URL + "/register",
		CodeChallengeMethodsSupported: []string{"S256"},
		AuthorizationResponseISSParameterSupported: true,
	}
}

func registrationTestCIMDDoc(path, redirectURI string) map[string]any {
	return map[string]any{
		"client_id":     "{{base}}" + path,
		"client_name":   "Evener",
		"redirect_uris": []string{redirectURI},
	}
}

func registrationTestDCRResponse(redirectURI, clientID string) map[string]any {
	return map[string]any{
		"client_id":                  clientID,
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}
}

func registrationTestClientRecord(issuer, redirectURI string, source ClientSource, clientID string) ClientRecord {
	return ClientRecord{
		Version:                 recordVersion,
		Issuer:                  issuer,
		Source:                  source,
		ClientID:                clientID,
		RedirectURI:             redirectURI,
		TokenEndpointAuthMethod: "none",
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
	}
}

type registrationRequestJSON struct {
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

func decodeRegistrationRequest(t *testing.T, request oauthRecordedRequest) registrationRequestJSON {
	t.Helper()
	var body registrationRequestJSON
	if err := json.Unmarshal(request.Body, &body); err != nil {
		t.Fatalf("decode registration request body: %v", err)
	}
	return body
}

func TestValidateCIMDURL(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{name: "https path", raw: "https://client.example.test/client.json"},
		{name: "nested path", raw: "https://client.example.test/apps/evener/client-metadata.json"},
		{name: "root path", raw: "https://client.example.test/"},
		{name: "port and query", raw: "https://client.example.test:8443/client.json?v=1"},
		{name: "query with redirect uri", raw: "https://client.example.test/client.json?redirect_uri=https%3A%2F%2Fapp.example.test%2Fcallback"},
		{name: "query with at sign", raw: "https://client.example.test/client.json?contact=a@b.example.test"},
		{name: "ipv6 host", raw: "https://[2001:db8::1]/client.json"},
		{name: "empty", raw: "", wantErr: true},
		{name: "http scheme", raw: "http://client.example.test/client.json", wantErr: true},
		{name: "ftp scheme", raw: "ftp://client.example.test/client.json", wantErr: true},
		{name: "empty path", raw: "https://client.example.test", wantErr: true},
		{name: "empty path with query", raw: "https://client.example.test?client_id=abc", wantErr: true},
		{name: "missing host", raw: "https:///client.json", wantErr: true},
		{name: "single dot segment", raw: "https://client.example.test/./client.json", wantErr: true},
		{name: "bare single dot segment", raw: "https://client.example.test/.", wantErr: true},
		{name: "double dot segment", raw: "https://client.example.test/a/../client.json", wantErr: true},
		{name: "encoded double dot segment", raw: "https://client.example.test/a/%2e%2e/client.json", wantErr: true},
		{name: "bare double dot segment", raw: "https://client.example.test/..", wantErr: true},
		{name: "fragment", raw: "https://client.example.test/client.json#fragment", wantErr: true},
		{name: "bare fragment", raw: "https://client.example.test/client.json#", wantErr: true},
		{name: "userinfo", raw: "https://user:pass@client.example.test/client.json", wantErr: true},
		{name: "username only", raw: "https://user@client.example.test/client.json", wantErr: true},
		{name: "query userinfo combination", raw: "https://user:pass@client.example.test/client.json?v=1", wantErr: true},
		{name: "query username combination", raw: "https://user@client.example.test/client.json?redirect_uri=x", wantErr: true},
		{name: "userinfo query empty path combination", raw: "https://user@client.example.test?x=1", wantErr: true},
		{name: "leading whitespace", raw: " https://client.example.test/client.json", wantErr: true},
		{name: "trailing whitespace", raw: "https://client.example.test/client.json ", wantErr: true},
		{name: "embedded space", raw: "https://client.example.test/client file.json", wantErr: true},
		{name: "invalid escape", raw: "https://client.example.test/%zz", wantErr: true},
		{name: "relative", raw: "/client.json", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateCIMDURL(tc.raw)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateCIMDURL(%q) error = %v, wantErr %v", tc.raw, err, tc.wantErr)
			}
		})
	}
}

func TestCIMD_RefreshGrantsAndAuthMethodValidation(t *testing.T) {
	t.Parallel()

	t.Run("unreachable local CIMD document leaves grants unset and persists AS-issued refresh token", func(t *testing.T) {
		t.Parallel()
		var srv *httptest.Server
		srv = newQuietTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource/mcp":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              srv.URL + "/mcp",
					"authorization_servers": []string{srv.URL},
				})
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":                                         srv.URL,
					"authorization_endpoint":                         srv.URL + "/authorize",
					"token_endpoint":                                 srv.URL + "/token",
					"code_challenge_methods_supported":               []string{"S256"},
					"client_id_metadata_document_supported":          true,
					"authorization_response_iss_parameter_supported": true,
				})
			case "/token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "cimd-access-unfetched",
					"refresh_token": "cimd-refresh-as-issued",
					"token_type":    "Bearer",
					"expires_in":    3600,
				})
			default:
				http.NotFound(w, r)
			}
		}))

		store := newRegistrationTestStore(t)
		endpoint := srv.URL + "/mcp"
		cimdURL := srv.URL + "/missing-client.json"
		cfg := Config{ClientMetadataURL: cimdURL}
		if !clientSupportsRefresh(ClientRecord{Source: ClientSourceConfig, ClientID: cimdURL}, cfg) {
			t.Fatal("clientSupportsRefresh rejected uninspected CIMD client with empty GrantTypes")
		}

		svc := NewService(store, srv.Client(), func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return ResolvedServer{
				Name:        name,
				Endpoint:    endpoint,
				Transport:   "http",
				Fingerprint: EndpointFingerprint(endpoint, &cfg),
				OAuth:       cfg,
			}, nil
		})
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "cimd-unreachable"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		parsed, err := url.Parse(login.AuthURL)
		if err != nil {
			t.Fatalf("parse AuthURL: %v", err)
		}
		state := parsed.Query().Get("state")
		callback := DefaultRedirectURI + "?code=auth-code&state=" + url.QueryEscape(state) + "&iss=" + url.QueryEscape(srv.URL)
		if _, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			FlowID:      login.FlowID,
			RedirectURL: callback,
		}); err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		stored, found, err := store.LoadToken(srv.URL, endpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = (%+v, found=%v, err=%v)", stored, found, err)
		}
		if stored.AccessToken != "cimd-access-unfetched" {
			t.Fatalf("AccessToken = %q, want cimd-access-unfetched", stored.AccessToken)
		}
		if stored.RefreshToken != "cimd-refresh-as-issued" {
			t.Fatalf("RefreshToken = %q, want %q when local CIMD document was not fetched", stored.RefreshToken, "cimd-refresh-as-issued")
		}
	})

	t.Run("fetched CIMD document omitting refresh_token does not persist refresh token", func(t *testing.T) {
		t.Parallel()
		var srv *httptest.Server
		srv = newQuietTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource/mcp":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              srv.URL + "/mcp",
					"authorization_servers": []string{srv.URL},
				})
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":                                         srv.URL,
					"authorization_endpoint":                         srv.URL + "/authorize",
					"token_endpoint":                                 srv.URL + "/token",
					"code_challenge_methods_supported":               []string{"S256"},
					"client_id_metadata_document_supported":          true,
					"authorization_response_iss_parameter_supported": true,
					"token_endpoint_auth_methods_supported":          []string{"none"},
				})
			case "/client-no-refresh.json":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"client_id":     srv.URL + "/client-no-refresh.json",
					"client_name":   "Evener CIMD No-Refresh Test",
					"redirect_uris": []string{DefaultRedirectURI},
				})
			case "/token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "cimd-access-no-refresh",
					"refresh_token": "cimd-refresh-should-not-persist",
					"token_type":    "Bearer",
					"expires_in":    3600,
				})
			default:
				http.NotFound(w, r)
			}
		}))

		store := newRegistrationTestStore(t)
		endpoint := srv.URL + "/mcp"
		cfg := Config{ClientMetadataURL: srv.URL + "/client-no-refresh.json"}
		svc := NewService(store, srv.Client(), func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return ResolvedServer{
				Name:        name,
				Endpoint:    endpoint,
				Transport:   "http",
				Fingerprint: EndpointFingerprint(endpoint, &cfg),
				OAuth:       cfg,
			}, nil
		})
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "cimd-no-refresh"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		parsed, err := url.Parse(login.AuthURL)
		if err != nil {
			t.Fatalf("parse AuthURL: %v", err)
		}
		callback := DefaultRedirectURI + "?code=auth-code&state=" + url.QueryEscape(parsed.Query().Get("state")) + "&iss=" + url.QueryEscape(srv.URL)
		if _, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			FlowID:      login.FlowID,
			RedirectURL: callback,
		}); err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		stored, found, err := store.LoadToken(srv.URL, endpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = (%+v, found=%v, err=%v)", stored, found, err)
		}
		if stored.RefreshToken != "" {
			t.Fatalf("RefreshToken = %q, want empty when fetched CIMD document omits refresh_token", stored.RefreshToken)
		}
	})

	t.Run("fetched CIMD document with explicit refresh_token persists refresh token", func(t *testing.T) {
		t.Parallel()
		var srv *httptest.Server
		srv = newQuietTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource/mcp":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              srv.URL + "/mcp",
					"authorization_servers": []string{srv.URL},
				})
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":                                         srv.URL,
					"authorization_endpoint":                         srv.URL + "/authorize",
					"token_endpoint":                                 srv.URL + "/token",
					"code_challenge_methods_supported":               []string{"S256"},
					"client_id_metadata_document_supported":          true,
					"authorization_response_iss_parameter_supported": true,
					"token_endpoint_auth_methods_supported":          []string{"client_secret_basic", "none"},
				})
			case "/client-refresh.json":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"client_id":     srv.URL + "/client-refresh.json",
					"client_name":   "Evener CIMD Refresh Test",
					"redirect_uris": []string{DefaultRedirectURI},
					"grant_types":   []string{grantTypeAuthorizationCode, grantTypeRefreshToken},
				})
			case "/token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "cimd-access-with-refresh",
					"refresh_token": "cimd-refresh-persisted",
					"token_type":    "Bearer",
					"expires_in":    3600,
				})
			default:
				http.NotFound(w, r)
			}
		}))

		store := newRegistrationTestStore(t)
		endpoint := srv.URL + "/mcp"
		cfg := Config{ClientMetadataURL: srv.URL + "/client-refresh.json"}
		svc := NewService(store, srv.Client(), func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return ResolvedServer{
				Name:        name,
				Endpoint:    endpoint,
				Transport:   "http",
				Fingerprint: EndpointFingerprint(endpoint, &cfg),
				OAuth:       cfg,
			}, nil
		})
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "cimd-refresh"})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		parsed, err := url.Parse(login.AuthURL)
		if err != nil {
			t.Fatalf("parse AuthURL: %v", err)
		}
		callback := DefaultRedirectURI + "?code=auth-code&state=" + url.QueryEscape(parsed.Query().Get("state")) + "&iss=" + url.QueryEscape(srv.URL)
		if _, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			FlowID:      login.FlowID,
			RedirectURL: callback,
		}); err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		stored, found, err := store.LoadToken(srv.URL, endpoint)
		if err != nil || !found || stored.RefreshToken != "cimd-refresh-persisted" {
			t.Fatalf("LoadToken = (%+v, found=%v, err=%v), want RefreshToken persisted", stored, found, err)
		}
	})

	t.Run("CIMD login fails fast when AS metadata excludes none auth method", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			path string
		}{
			{name: "fetched CIMD document", path: "/client.json"},
			{name: "unreachable CIMD document", path: "/missing.json"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var srv *httptest.Server
				srv = newQuietTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/.well-known/oauth-protected-resource/mcp":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"resource":              srv.URL + "/mcp",
							"authorization_servers": []string{srv.URL},
						})
					case "/.well-known/oauth-authorization-server":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"issuer":                                         srv.URL,
							"authorization_endpoint":                         srv.URL + "/authorize",
							"token_endpoint":                                 srv.URL + "/token",
							"code_challenge_methods_supported":               []string{"S256"},
							"client_id_metadata_document_supported":          true,
							"authorization_response_iss_parameter_supported": true,
							"token_endpoint_auth_methods_supported":          []string{"client_secret_basic"},
						})
					case "/client.json":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"client_id":     srv.URL + "/client.json",
							"client_name":   "Evener CIMD Test",
							"redirect_uris": []string{DefaultRedirectURI},
						})
					default:
						http.NotFound(w, r)
					}
				}))

				store := newRegistrationTestStore(t)
				endpoint := srv.URL + "/mcp"
				cfg := Config{ClientMetadataURL: srv.URL + tc.path}
				svc := NewService(store, srv.Client(), func(_ context.Context, name, _ string) (ResolvedServer, error) {
					return ResolvedServer{
						Name:        name,
						Endpoint:    endpoint,
						Transport:   "http",
						Fingerprint: EndpointFingerprint(endpoint, &cfg),
						OAuth:       cfg,
					}, nil
				})
				login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "cimd-no-none"})
				requireAuthErrorKind(t, err, ErrKindConfiguration)
				if login.AuthURL != "" || login.FlowID != "" {
					t.Fatalf("BeginLogin returned authorize flow despite unsupported none auth method: %+v", login)
				}
			})
		}
	})
}

type cimdDeadlineProbeTransport struct {
	base       http.RoundTripper
	targetPath string
	mu         sync.Mutex
	sawRequest bool
	hasBound   bool
}

func (t *cimdDeadlineProbeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == t.targetPath {
		_, hasDeadline := req.Context().Deadline()
		t.mu.Lock()
		t.sawRequest = true
		t.hasBound = hasDeadline
		t.mu.Unlock()
	}
	return t.base.RoundTrip(req)
}

func TestCIMDLocalFetchDoesNotBlockLogin(t *testing.T) {
	t.Parallel()

	t.Run("hung CIMD server does not block BeginLogin and proceeds with URL as client ID", func(t *testing.T) {
		t.Parallel()
		cimdStarted := make(chan struct{})
		releaseCIMD := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(releaseCIMD) }) }

		var registerCalls atomic.Int32
		var srvURL string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/mcp":
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp"`, srvURL))
				w.WriteHeader(http.StatusUnauthorized)
			case "/.well-known/oauth-protected-resource/mcp":
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"resource":"%s/mcp","authorization_servers":["%s"]}`, srvURL, srvURL)
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"issuer":"%s","authorization_endpoint":"%s/authorize","token_endpoint":"%s/token","registration_endpoint":"%s/register","code_challenge_methods_supported":["S256"],"authorization_response_iss_parameter_supported":true,"client_id_metadata_document_supported":true}`, srvURL, srvURL, srvURL, srvURL)
			case "/register":
				registerCalls.Add(1)
				http.Error(w, "unexpected DCR", http.StatusInternalServerError)
			case "/client.json":
				// Accept the connection and never send a response.
				startOnce.Do(func() { close(cimdStarted) })
				select {
				case <-r.Context().Done():
				case <-releaseCIMD:
				}
			default:
				http.NotFound(w, r)
			}
		}))
		srvURL = srv.URL
		t.Cleanup(srv.Close)
		t.Cleanup(unblock)

		probe := &cimdDeadlineProbeTransport{
			base:       srv.Client().Transport,
			targetPath: "/client.json",
		}
		// Match production hub/CLI 30s client timeout.
		client := &http.Client{
			Transport: probe,
			Timeout:   30 * time.Second,
		}
		store := newRegistrationTestStore(t)
		cimdURL := srv.URL + "/client.json"
		endpoint := srv.URL + "/mcp"
		cfg := Config{ClientMetadataURL: cimdURL}
		svc := NewService(store, client, func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return ResolvedServer{
				Name:        name,
				Endpoint:    endpoint,
				Transport:   "http",
				Fingerprint: EndpointFingerprint(endpoint, &cfg),
				OAuth:       cfg,
			}, nil
		})

		type loginResult struct {
			resp LoginResponse
			err  error
		}
		resCh := make(chan loginResult, 1)
		go func() {
			resp, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "cimd-hung"})
			resCh <- loginResult{resp: resp, err: err}
		}()

		select {
		case <-cimdStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("CIMD local fetch never connected to test server")
		}

		var res loginResult
		select {
		case res = <-resCh:
		case <-time.After(5 * time.Second):
			t.Fatal("BeginLogin blocked on hung CIMD server instead of proceeding promptly")
		}
		if res.err != nil {
			t.Fatalf("BeginLogin with hung CIMD server failed: %v", res.err)
		}
		if res.resp.FlowID == "" {
			t.Fatal("BeginLogin returned empty FlowID")
		}
		parsed, err := url.Parse(res.resp.AuthURL)
		if err != nil {
			t.Fatalf("parse AuthURL: %v", err)
		}
		if got := parsed.Query().Get("client_id"); got != cimdURL {
			t.Fatalf("authorize client_id = %q, want %q", got, cimdURL)
		}
		if got := registerCalls.Load(); got != 0 {
			t.Fatalf("DCR /register called %d times, want 0", got)
		}
		probe.mu.Lock()
		sawReq, hasBound := probe.sawRequest, probe.hasBound
		probe.mu.Unlock()
		if !sawReq || !hasBound {
			t.Fatalf("CIMD fetch request probe = (sawRequest=%v, hasDeadline=%v), want (true, true)", sawReq, hasBound)
		}
	})

	t.Run("malformed fetched CIMD document still returns typed configuration error", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handle("/client.json", oauthScriptResponse{
				Body:    `{"client_id":`,
				Headers: map[string]string{"Content-Type": "application/json"},
			}).
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "unused-dcr-client")))
		meta := registrationTestMeta(server)
		meta.ClientIDMetadataDocumentSupported = true
		store := newRegistrationTestStore(t)
		_, err := ResolveClient(context.Background(), server.Client, store, meta, Config{ClientMetadataURL: server.URL + "/client.json"}, DefaultRedirectURI)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if paths := server.RequestPaths(); !slices.Equal(paths, []string{"/client.json"}) {
			t.Fatalf("request paths = %v, want [/client.json]", paths)
		}
	})
}

func TestResolveClient_PerIssuerLockAndErrPublished(t *testing.T) {
	t.Parallel()

	t.Run("concurrent DCR logins for same issuer register once under client lock", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		var registerCalls atomic.Int32
		started := make(chan struct{})
		release := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(unblock)

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/register" {
				http.NotFound(w, r)
				return
			}
			n := registerCalls.Add(1)
			startOnce.Do(func() { close(started) })
			<-release
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"client_id":"dcr-%d","client_secret":"secret-%d","redirect_uris":[%q],"grant_types":["authorization_code","refresh_token"],"response_types":["code"],"token_endpoint_auth_method":"client_secret_basic"}`,
				n, n, DefaultRedirectURI)
		}))
		t.Cleanup(srv.Close)

		meta := AuthServerMeta{
			Issuer:                            srv.URL,
			RegistrationEndpoint:              srv.URL + "/register",
			TokenEndpointAuthMethodsSupported: []string{"client_secret_basic"},
			AuthorizationResponseISSParameterSupported: true,
		}

		type res struct {
			rec ClientRecord
			err error
		}
		ch1 := make(chan res, 1)
		ch2 := make(chan res, 1)
		go func() {
			rec, err := ResolveClient(context.Background(), srv.Client(), store, meta, Config{}, DefaultRedirectURI)
			ch1 <- res{rec: rec, err: err}
		}()
		<-started
		contended := make(chan struct{})
		var contendOnce sync.Once
		store.onLockContention = func() { contendOnce.Do(func() { close(contended) }) }
		go func() {
			rec, err := ResolveClient(context.Background(), srv.Client(), store, meta, Config{}, DefaultRedirectURI)
			ch2 <- res{rec: rec, err: err}
		}()
		select {
		case <-contended:
		case <-time.After(2 * time.Second):
			unblock()
			t.Fatal("second ResolveClient did not contend on per-issuer client lock")
		}
		unblock()
		r1, r2 := <-ch1, <-ch2
		if r1.err != nil || r2.err != nil {
			t.Fatalf("ResolveClient errors: r1=%v r2=%v", r1.err, r2.err)
		}
		if got := registerCalls.Load(); got != 1 {
			t.Fatalf("/register called %d times, want 1", got)
		}
		if r1.rec.ClientID != r2.rec.ClientID || r1.rec.ClientSecret != r2.rec.ClientSecret {
			t.Fatalf("concurrent clients diverged: %+v vs %+v", r1.rec, r2.rec)
		}
	})

	t.Run("DCR SaveClient treats fsatomic.ErrPublished as live with warning", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		store.syncDir = func(string) error {
			return errors.New("injected dir sync failure")
		}
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/register" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"client_id":"dcr-published","redirect_uris":[%q],"grant_types":["authorization_code","refresh_token"],"response_types":["code"],"token_endpoint_auth_method":"none"}`, DefaultRedirectURI)
		}))
		t.Cleanup(srv.Close)

		meta := AuthServerMeta{
			Issuer:               srv.URL,
			RegistrationEndpoint: srv.URL + "/register",
			AuthorizationResponseISSParameterSupported: true,
		}
		rec, err := ResolveClient(context.Background(), srv.Client(), store, meta, Config{}, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("ResolveClient failed on fsatomic.ErrPublished: %v", err)
		}
		if rec.ClientID != "dcr-published" {
			t.Fatalf("ClientID = %q, want dcr-published", rec.ClientID)
		}
		stored, found, loadErr := store.LoadClient(srv.URL, DefaultRedirectURI)
		if loadErr != nil || !found || stored.ClientID != "dcr-published" {
			t.Fatalf("LoadClient = (%+v, found=%v, err=%v), want published dcr-published", stored, found, loadErr)
		}
	})
}

func TestCIMDDocumentValidation(t *testing.T) {
	t.Parallel()

	metadataPath := "/client.json"

	t.Run("documents accepted and rejected", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			mutate  func(doc map[string]any)
			wantErr bool
			leak    string
		}{
			{name: "minimal document"},
			{name: "explicit none auth method", mutate: func(doc map[string]any) {
				doc["token_endpoint_auth_method"] = "none"
			}},
			{name: "explicit authorization code grant", mutate: func(doc map[string]any) {
				doc["grant_types"] = []string{"authorization_code"}
			}},
			{name: "explicit code response", mutate: func(doc map[string]any) {
				doc["response_types"] = []string{"code"}
			}},
			{name: "client id mismatch", mutate: func(doc map[string]any) {
				doc["client_id"] = "{{base}}/client-id-secret-marker.json"
			}, wantErr: true, leak: "client-id-secret-marker"},
			{name: "missing client id", mutate: func(doc map[string]any) {
				delete(doc, "client_id")
			}, wantErr: true},
			{name: "missing client name", mutate: func(doc map[string]any) {
				delete(doc, "client_name")
			}, wantErr: true},
			{name: "blank client name", mutate: func(doc map[string]any) {
				doc["client_name"] = "   "
			}, wantErr: true},
			{name: "missing redirect uris", mutate: func(doc map[string]any) {
				delete(doc, "redirect_uris")
			}, wantErr: true},
			{name: "empty redirect uris", mutate: func(doc map[string]any) {
				doc["redirect_uris"] = []string{}
			}, wantErr: true},
			{name: "redirect mismatch", mutate: func(doc map[string]any) {
				doc["redirect_uris"] = []string{"http://127.0.0.1:18901/other/callback"}
			}, wantErr: true},
			{name: "grant types missing authorization code", mutate: func(doc map[string]any) {
				doc["grant_types"] = []string{"refresh_token"}
			}, wantErr: true},
			{name: "empty grant types", mutate: func(doc map[string]any) {
				doc["grant_types"] = []string{}
			}, wantErr: true},
			{name: "grant types without refresh token accepted", mutate: func(doc map[string]any) {
				doc["grant_types"] = []string{"authorization_code"}
			}},
			{name: "response types missing code", mutate: func(doc map[string]any) {
				doc["response_types"] = []string{"token"}
			}, wantErr: true},
			{name: "client secret basic rejected", mutate: func(doc map[string]any) {
				doc["token_endpoint_auth_method"] = "client_secret_basic"
			}, wantErr: true},
			{name: "client secret post rejected", mutate: func(doc map[string]any) {
				doc["token_endpoint_auth_method"] = "client_secret_post"
			}, wantErr: true},
			{name: "client secret jwt rejected", mutate: func(doc map[string]any) {
				doc["token_endpoint_auth_method"] = "client_secret_jwt"
			}, wantErr: true},
			{name: "private key jwt rejected", mutate: func(doc map[string]any) {
				doc["token_endpoint_auth_method"] = "private_key_jwt"
			}, wantErr: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				doc := registrationTestCIMDDoc(metadataPath, DefaultRedirectURI)
				if tc.mutate != nil {
					tc.mutate(doc)
				}
				server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON(metadataPath, doc))
				err := TryInspectCIMDDocument(context.Background(), server.Client, server.URL+metadataPath, DefaultRedirectURI)
				if tc.wantErr {
					requireAuthErrorKind(t, err, ErrKindConfiguration)
					if tc.leak != "" && strings.Contains(err.Error(), tc.leak) {
						t.Fatalf("TryInspectCIMDDocument leaked document value: %v", err)
					}
				} else if err != nil {
					t.Fatalf("TryInspectCIMDDocument: %v", err)
				}
				requests := server.Requests()
				if len(requests) != 1 || requests[0].Method != http.MethodGet || requests[0].Path != metadataPath {
					t.Fatalf("document requests = %+v, want one GET %s", requests, metadataPath)
				}
				if got := requests[0].Header.Get("Authorization"); got != "" {
					t.Fatalf("document request sent Authorization header")
				}
			})
		}
	})

	t.Run("client id matches after JSON unescaping", func(t *testing.T) {
		t.Parallel()
		body := `{"client_id":"{{base}}/client\u002ejson","client_name":"Evener",` +
			`"redirect_uris":["` + DefaultRedirectURI + `"]}`
		server := startTLSOAuthTestServer(t, newOAuthScript().handle(metadataPath, oauthScriptResponse{
			Body:    body,
			Headers: map[string]string{"Content-Type": "application/json"},
		}))
		if err := TryInspectCIMDDocument(context.Background(), server.Client, server.URL+metadataPath, DefaultRedirectURI); err != nil {
			t.Fatalf("TryInspectCIMDDocument: %v", err)
		}
	})

	t.Run("malformed document is rejected without echoing content", func(t *testing.T) {
		t.Parallel()
		const marker = "secret-document-marker"
		server := startTLSOAuthTestServer(t, newOAuthScript().handle(metadataPath, oauthScriptResponse{
			Body:    `{"client_id":"` + marker,
			Headers: map[string]string{"Content-Type": "application/json"},
		}))
		err := TryInspectCIMDDocument(context.Background(), server.Client, server.URL+metadataPath, DefaultRedirectURI)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if strings.Contains(err.Error(), marker) {
			t.Fatalf("TryInspectCIMDDocument leaked document content: %v", err)
		}
	})

	t.Run("invalid document URL is rejected before fetch", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript())
		err := TryInspectCIMDDocument(context.Background(), server.Client, "http://client.example.test/client.json", DefaultRedirectURI)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if paths := server.RequestPaths(); len(paths) != 0 {
			t.Fatalf("request paths = %v, want none", paths)
		}
	})

	t.Run("omitted defaults and absent auth method resolve to public client", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON(metadataPath, registrationTestCIMDDoc(metadataPath, DefaultRedirectURI)).
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "unused-dcr-client")))
		meta := registrationTestMeta(server)
		meta.ClientIDMetadataDocumentSupported = true
		cfg := Config{ClientMetadataURL: server.URL + metadataPath}
		store := newRegistrationTestStore(t)
		rec, err := ResolveClient(context.Background(), server.Client, store, meta, cfg, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("ResolveClient: %v", err)
		}
		if rec.Source != ClientSourceConfig || rec.ClientID != cfg.ClientMetadataURL ||
			rec.RedirectURI != DefaultRedirectURI || rec.ClientSecret != "" ||
			rec.TokenEndpointAuthMethod != "" {
			t.Fatalf("client record = %+v", rec)
		}
		if method, methodErr := NegotiateTokenEndpointAuthMethod(meta, rec, cfg); methodErr != nil || method != authMethodNone {
			t.Fatalf("NegotiateTokenEndpointAuthMethod = (%q, %v), want (%q, nil)", method, methodErr, authMethodNone)
		}
		if want := []string{"authorization_code"}; !slices.Equal(rec.GrantTypes, want) {
			t.Fatalf("GrantTypes = %v, want %v", rec.GrantTypes, want)
		}
		if want := []string{"code"}; !slices.Equal(rec.ResponseTypes, want) {
			t.Fatalf("ResponseTypes = %v, want %v", rec.ResponseTypes, want)
		}
		if paths := server.RequestPaths(); !slices.Equal(paths, []string{metadataPath}) {
			t.Fatalf("request paths = %v, want [%s]", paths, metadataPath)
		}
		clients, err := store.ListClients()
		if err != nil {
			t.Fatalf("ListClients: %v", err)
		}
		if len(clients) != 0 {
			t.Fatalf("stored clients = %+v, want none", clients)
		}
	})

	t.Run("local fetch failure does not block resolving a CIMD client", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "unused-dcr-client")))
		if err := TryInspectCIMDDocument(context.Background(), server.Client, server.URL+"/missing.json", DefaultRedirectURI); err != nil {
			t.Fatalf("TryInspectCIMDDocument unreachable document: %v", err)
		}
		server.ResetRequests()

		closed := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		closedURL := closed.URL + metadataPath
		closedClient := closed.Client()
		closed.Close()

		meta := registrationTestMeta(server)
		meta.ClientIDMetadataDocumentSupported = true
		cfg := Config{ClientMetadataURL: closedURL}
		store := newRegistrationTestStore(t)
		rec, err := ResolveClient(context.Background(), closedClient, store, meta, cfg, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("ResolveClient with unreachable local document: %v", err)
		}
		if rec.Source != ClientSourceConfig || rec.ClientID != closedURL ||
			rec.RedirectURI != DefaultRedirectURI || rec.TokenEndpointAuthMethod != "" {
			t.Fatalf("client record = %+v", rec)
		}
		if method, methodErr := NegotiateTokenEndpointAuthMethod(meta, rec, cfg); methodErr != nil || method != authMethodNone {
			t.Fatalf("NegotiateTokenEndpointAuthMethod = (%q, %v), want (%q, nil)", method, methodErr, authMethodNone)
		}
		if len(rec.GrantTypes) != 0 {
			t.Fatalf("GrantTypes = %v, want empty when local CIMD document was not fetched", rec.GrantTypes)
		}
		if len(rec.ResponseTypes) != 0 {
			t.Fatalf("ResponseTypes = %v, want empty when local CIMD document was not fetched", rec.ResponseTypes)
		}
		if paths := server.RequestPaths(); len(paths) != 0 {
			t.Fatalf("request paths = %v, want no DCR fallback", paths)
		}
	})
}

func TestResolveClientPriorityAndCache(t *testing.T) {
	t.Parallel()

	t.Run("config pre-registered client wins over manual cache and is not stored", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/client.json", registrationTestCIMDDoc("/client.json", DefaultRedirectURI)).
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "unused-dcr-client")))
		meta := registrationTestMeta(server)
		store := newRegistrationTestStore(t)
		manual := registrationTestClientRecord(meta.Issuer, DefaultRedirectURI, ClientSourceManual, "manual-client")
		manual.ClientSecret = "manual-secret"
		if err := store.SaveClient(manual); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		cfg := Config{ClientID: "config-client", ClientSecret: "config-secret"}
		got, err := ResolveClient(context.Background(), server.Client, store, meta, cfg, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("ResolveClient: %v", err)
		}
		if got.Source != ClientSourceConfig || got.ClientID != "config-client" ||
			got.ClientSecret != "config-secret" || got.RedirectURI != DefaultRedirectURI {
			t.Fatalf("client record = %+v", got)
		}
		if paths := server.RequestPaths(); len(paths) != 0 {
			t.Fatalf("request paths = %v, want none", paths)
		}
		clients, err := store.ListClients()
		if err != nil {
			t.Fatalf("ListClients: %v", err)
		}
		if len(clients) != 1 || !reflect.DeepEqual(clients[0], manual) {
			t.Fatalf("stored clients = %+v, want only manual record", clients)
		}
	})

	t.Run("config public client has no stored record", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript())
		meta := registrationTestMeta(server)
		store := newRegistrationTestStore(t)
		got, err := ResolveClient(context.Background(), server.Client, store, meta, Config{ClientID: "public-config-client"}, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("ResolveClient: %v", err)
		}
		if got.Source != ClientSourceConfig || got.ClientID != "public-config-client" || got.ClientSecret != "" {
			t.Fatalf("client record = %+v", got)
		}
		clients, err := store.ListClients()
		if err != nil {
			t.Fatalf("ListClients: %v", err)
		}
		if len(clients) != 0 {
			t.Fatalf("stored clients = %+v, want none", clients)
		}
	})

	t.Run("cached manual registration wins over configured client metadata document", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/client.json", registrationTestCIMDDoc("/client.json", DefaultRedirectURI)).
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "dcr-client")))
		meta := registrationTestMeta(server)
		meta.ClientIDMetadataDocumentSupported = true
		store := newRegistrationTestStore(t)
		manual := registrationTestClientRecord(meta.Issuer, DefaultRedirectURI, ClientSourceManual, "manual-client")
		manual.ClientSecret = "manual-secret"
		if err := store.SaveClient(manual); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		cfg := Config{ClientMetadataURL: server.URL + "/client.json"}
		got, err := ResolveClient(context.Background(), server.Client, store, meta, cfg, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("ResolveClient: %v", err)
		}
		if !reflect.DeepEqual(got, manual) {
			t.Fatalf("client record = %+v, want cached manual client %+v", got, manual)
		}
		if paths := server.RequestPaths(); len(paths) != 0 {
			t.Fatalf("request paths = %v, want none when cached manual registration wins", paths)
		}
	})

	t.Run("cached manual registration wins when configured CIMD is invalid, unreachable, or unsupported", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/client.json", map[string]any{
				"client_id":     "{{base}}/wrong.json",
				"client_name":   "Evener",
				"redirect_uris": []string{DefaultRedirectURI},
			}).
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "dcr-client")))
		meta := registrationTestMeta(server)
		meta.ClientIDMetadataDocumentSupported = true
		store := newRegistrationTestStore(t)
		manual := registrationTestClientRecord(meta.Issuer, DefaultRedirectURI, ClientSourceManual, "manual-client")
		manual.ClientSecret = "manual-secret"
		if err := store.SaveClient(manual); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}

		closed := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		unreachableCIMD := closed.URL + "/client.json"
		closed.Close()

		cases := []struct {
			name      string
			supported bool
			cimdURL   string
		}{
			{name: "invalid CIMD document", supported: true, cimdURL: server.URL + "/client.json"},
			{name: "unreachable CIMD URL", supported: true, cimdURL: unreachableCIMD},
			{name: "CIMD unsupported by server", supported: false, cimdURL: server.URL + "/client.json"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				caseMeta := meta
				caseMeta.ClientIDMetadataDocumentSupported = tc.supported
				server.ResetRequests()
				got, err := ResolveClient(context.Background(), server.Client, store, caseMeta, Config{ClientMetadataURL: tc.cimdURL}, DefaultRedirectURI)
				if err != nil {
					t.Fatalf("ResolveClient: %v", err)
				}
				if !reflect.DeepEqual(got, manual) {
					t.Fatalf("client record = %+v, want cached manual client %+v", got, manual)
				}
				if paths := server.RequestPaths(); len(paths) != 0 {
					t.Fatalf("request paths = %v, want none", paths)
				}
			})
		}
	})

	t.Run("cached manual registration requires issuer identification even when CIMD is configured", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/client.json", registrationTestCIMDDoc("/client.json", DefaultRedirectURI)))
		meta := registrationTestMeta(server)
		meta.ClientIDMetadataDocumentSupported = true
		meta.AuthorizationResponseISSParameterSupported = false
		store := newRegistrationTestStore(t)
		manual := registrationTestClientRecord(meta.Issuer, DefaultRedirectURI, ClientSourceManual, "manual-client")
		if err := store.SaveClient(manual); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		_, err := ResolveClient(context.Background(), server.Client, store, meta, Config{ClientMetadataURL: server.URL + "/client.json"}, DefaultRedirectURI)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if paths := server.RequestPaths(); len(paths) != 0 {
			t.Fatalf("request paths = %v, want none", paths)
		}
	})

	t.Run("client metadata document wins over cached DCR", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/client.json", registrationTestCIMDDoc("/client.json", DefaultRedirectURI)).
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "unused-dcr-client")))
		meta := registrationTestMeta(server)
		meta.ClientIDMetadataDocumentSupported = true
		store := newRegistrationTestStore(t)
		cached := registrationTestClientRecord(meta.Issuer, DefaultRedirectURI, ClientSourceDCR, "cached-dcr-client")
		expiry := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
		cached.ClientSecretExpiresAt = &expiry
		if err := store.SaveClient(cached); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		cfg := Config{ClientMetadataURL: server.URL + "/client.json"}
		got, err := ResolveClient(context.Background(), server.Client, store, meta, cfg, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("ResolveClient: %v", err)
		}
		if got.Source != ClientSourceConfig || got.ClientID != cfg.ClientMetadataURL || got.RedirectURI != DefaultRedirectURI {
			t.Fatalf("client record = %+v", got)
		}
		if paths := server.RequestPaths(); !slices.Equal(paths, []string{"/client.json"}) {
			t.Fatalf("request paths = %v, want [/client.json]", paths)
		}
		stored, found, err := store.LoadClient(meta.Issuer, DefaultRedirectURI)
		if err != nil || !found {
			t.Fatalf("LoadClient cached DCR = %+v, %v, %v", stored, found, err)
		}
		if !reflect.DeepEqual(stored, cached) {
			t.Fatalf("cached DCR record changed: %+v", stored)
		}
	})

	t.Run("configured CIMD without server advertising fails without DCR fallback", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/client.json", registrationTestCIMDDoc("/client.json", DefaultRedirectURI)).
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "unused-dcr-client")))
		meta := registrationTestMeta(server)
		meta.ClientIDMetadataDocumentSupported = false
		store := newRegistrationTestStore(t)
		cfg := Config{ClientMetadataURL: server.URL + "/client.json"}
		_, err := ResolveClient(context.Background(), server.Client, store, meta, cfg, DefaultRedirectURI)
		authErr := requireAuthErrorKind(t, err, ErrKindConfiguration)
		if authErr.Issuer != meta.Issuer {
			t.Fatalf("AuthError issuer = %q, want %q", authErr.Issuer, meta.Issuer)
		}
		if paths := server.RequestPaths(); len(paths) != 0 {
			t.Fatalf("request paths = %v, want no DCR fallback", paths)
		}
	})

	t.Run("rejected CIMD document fails without DCR fallback", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/client.json", map[string]any{
				"client_id":     "{{base}}/other.json",
				"client_name":   "Evener",
				"redirect_uris": []string{DefaultRedirectURI},
			}).
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "unused-dcr-client")))
		meta := registrationTestMeta(server)
		meta.ClientIDMetadataDocumentSupported = true
		store := newRegistrationTestStore(t)
		cfg := Config{ClientMetadataURL: server.URL + "/client.json"}
		_, err := ResolveClient(context.Background(), server.Client, store, meta, cfg, DefaultRedirectURI)
		authErr := requireAuthErrorKind(t, err, ErrKindConfiguration)
		if authErr.Issuer != meta.Issuer {
			t.Fatalf("AuthError issuer = %q, want %q", authErr.Issuer, meta.Issuer)
		}
		if paths := server.RequestPaths(); !slices.Equal(paths, []string{"/client.json"}) {
			t.Fatalf("request paths = %v, want only /client.json", paths)
		}
	})

	t.Run("cached DCR registration is reused", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "unused-dcr-client")))
		meta := registrationTestMeta(server)
		store := newRegistrationTestStore(t)
		cached := registrationTestClientRecord(meta.Issuer, DefaultRedirectURI, ClientSourceDCR, "cached-dcr-client")
		cached.ClientSecret = "cached-secret"
		cached.RegistrationAccessToken = "cached-registration-token"
		cached.RegistrationClientURI = meta.Issuer + "/register/cached-dcr-client"
		expiry := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
		cached.ClientSecretExpiresAt = &expiry
		if err := store.SaveClient(cached); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		got, err := ResolveClient(context.Background(), server.Client, store, meta, Config{}, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("ResolveClient: %v", err)
		}
		if !reflect.DeepEqual(got, cached) {
			t.Fatalf("client record = %+v, want cached %+v", got, cached)
		}
		if paths := server.RequestPaths(); len(paths) != 0 {
			t.Fatalf("request paths = %v, want none", paths)
		}
	})

	t.Run("expired cached DCR secret is evicted and re-registered", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript())
		meta := registrationTestMeta(server)
		fresh := registrationTestDCRResponse(DefaultRedirectURI, "new-client")
		fresh["client_secret_expires_at"] = int64(4102444800)
		server.script.handleJSON("/register", fresh)
		store := newRegistrationTestStore(t)
		past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		expired := registrationTestClientRecord(meta.Issuer, DefaultRedirectURI, ClientSourceDCR, "old-client")
		expired.ClientSecretExpiresAt = &past
		if err := store.SaveClient(expired); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		got, err := ResolveClient(context.Background(), server.Client, store, meta, Config{}, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("ResolveClient: %v", err)
		}
		wantExpiry := time.Unix(4102444800, 0).UTC()
		if got.ClientID != "new-client" || got.Source != ClientSourceDCR || got.RedirectURI != DefaultRedirectURI ||
			got.ClientSecretExpiresAt == nil || !got.ClientSecretExpiresAt.Equal(wantExpiry) {
			t.Fatalf("client record = %+v", got)
		}
		stored, found, err := store.LoadClient(meta.Issuer, DefaultRedirectURI)
		if err != nil || !found {
			t.Fatalf("LoadClient after re-registration = %+v, %v, %v", stored, found, err)
		}
		if stored.ClientID != "new-client" {
			t.Fatalf("stored client id = %q, want new-client", stored.ClientID)
		}
		requests := server.Requests()
		if len(requests) != 1 || requests[0].Method != http.MethodPost || requests[0].Path != "/register" {
			t.Fatalf("registration requests = %+v, want one POST /register", requests)
		}
	})

	t.Run("expired cached DCR without registration endpoint requires a client", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript())
		meta := registrationTestMeta(server)
		meta.RegistrationEndpoint = ""
		store := newRegistrationTestStore(t)
		past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		expired := registrationTestClientRecord(meta.Issuer, DefaultRedirectURI, ClientSourceDCR, "old-client")
		expired.ClientSecretExpiresAt = &past
		if err := store.SaveClient(expired); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		_, err := ResolveClient(context.Background(), server.Client, store, meta, Config{}, DefaultRedirectURI)
		authErr := requireAuthErrorKind(t, err, ErrKindClientRequired)
		if authErr.Issuer != meta.Issuer {
			t.Fatalf("AuthError issuer = %q, want %q", authErr.Issuer, meta.Issuer)
		}
		if _, found, loadErr := store.LoadClient(meta.Issuer, DefaultRedirectURI); loadErr != nil || found {
			t.Fatalf("expired cached client still present: found=%v err=%v", found, loadErr)
		}
		if paths := server.RequestPaths(); len(paths) != 0 {
			t.Fatalf("request paths = %v, want none", paths)
		}
	})

	t.Run("cached manual record is not treated as expiring DCR", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "unused-dcr-client")))
		meta := registrationTestMeta(server)
		store := newRegistrationTestStore(t)
		past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		manual := registrationTestClientRecord(meta.Issuer, DefaultRedirectURI, ClientSourceManual, "manual-client")
		manual.ClientSecret = "manual-secret"
		manual.ClientSecretExpiresAt = &past
		if err := store.SaveClient(manual); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		got, err := ResolveClient(context.Background(), server.Client, store, meta, Config{}, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("ResolveClient: %v", err)
		}
		if !reflect.DeepEqual(got, manual) {
			t.Fatalf("client record = %+v, want manual %+v", got, manual)
		}
		if paths := server.RequestPaths(); len(paths) != 0 {
			t.Fatalf("request paths = %v, want none", paths)
		}
	})

	t.Run("DCR derives issuer-specific redirect and caches by it", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript())
		meta := registrationTestMeta(server)
		meta.AuthorizationResponseISSParameterSupported = false
		derived, err := DeriveIssuerRedirectURI(DefaultRedirectURI, meta.Issuer)
		if err != nil {
			t.Fatalf("DeriveIssuerRedirectURI: %v", err)
		}
		server.script.handleJSON("/register", registrationTestDCRResponse(derived, "dcr-derived-client"))
		store := newRegistrationTestStore(t)
		got, err := ResolveClient(context.Background(), server.Client, store, meta, Config{}, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("ResolveClient: %v", err)
		}
		if got.ClientID != "dcr-derived-client" || got.RedirectURI != derived || got.Source != ClientSourceDCR {
			t.Fatalf("client record = %+v, want derived redirect %q", got, derived)
		}
		requests := server.Requests()
		if len(requests) != 1 || requests[0].Path != "/register" {
			t.Fatalf("registration requests = %+v, want one POST /register", requests)
		}
		body := decodeRegistrationRequest(t, requests[0])
		if !slices.Equal(body.RedirectURIs, []string{derived}) {
			t.Fatalf("request redirect_uris = %v, want [%s]", body.RedirectURIs, derived)
		}
		again, err := ResolveClient(context.Background(), server.Client, store, meta, Config{}, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("second ResolveClient: %v", err)
		}
		if !reflect.DeepEqual(again, got) {
			t.Fatalf("second resolve = %+v, want cached %+v", again, got)
		}
		if requests := server.Requests(); len(requests) != 1 {
			t.Fatalf("second resolve made registration requests: %+v", requests)
		}
	})

	t.Run("no usable registration path returns client required", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript())
		meta := registrationTestMeta(server)
		meta.RegistrationEndpoint = ""
		store := newRegistrationTestStore(t)
		_, err := ResolveClient(context.Background(), server.Client, store, meta, Config{}, DefaultRedirectURI)
		authErr := requireAuthErrorKind(t, err, ErrKindClientRequired)
		if authErr.Issuer != meta.Issuer {
			t.Fatalf("AuthError issuer = %q, want %q", authErr.Issuer, meta.Issuer)
		}
		if paths := server.RequestPaths(); len(paths) != 0 {
			t.Fatalf("request paths = %v, want none", paths)
		}
	})

	t.Run("empty registration endpoint without issuer identification requires a configured client", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript())
		meta := registrationTestMeta(server)
		meta.RegistrationEndpoint = ""
		meta.AuthorizationResponseISSParameterSupported = false
		store := newRegistrationTestStore(t)
		_, err := ResolveClient(context.Background(), server.Client, store, meta, Config{}, DefaultRedirectURI)
		authErr := requireAuthErrorKind(t, err, ErrKindConfiguration)
		if authErr.Issuer != meta.Issuer {
			t.Fatalf("AuthError issuer = %q, want %q", authErr.Issuer, meta.Issuer)
		}
		if paths := server.RequestPaths(); len(paths) != 0 {
			t.Fatalf("request paths = %v, want none", paths)
		}
	})

	t.Run("issuer identification unavailable refuses config manual and CIMD clients", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			cfg  func(*oauthTestServer) Config
			seed func(*testing.T, *Store, string)
		}{
			{
				name: "config client",
				cfg: func(server *oauthTestServer) Config {
					return Config{ClientID: "config-client"}
				},
			},
			{
				name: "manual cached client",
				cfg: func(server *oauthTestServer) Config {
					return Config{}
				},
				seed: func(t *testing.T, store *Store, issuer string) {
					t.Helper()
					manual := registrationTestClientRecord(issuer, DefaultRedirectURI, ClientSourceManual, "manual-client")
					if err := store.SaveClient(manual); err != nil {
						t.Fatalf("SaveClient: %v", err)
					}
				},
			},
			{
				name: "client metadata document",
				cfg: func(server *oauthTestServer) Config {
					return Config{ClientMetadataURL: server.URL + "/client.json"}
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				server := startTLSOAuthTestServer(t, newOAuthScript().
					handleJSON("/client.json", registrationTestCIMDDoc("/client.json", DefaultRedirectURI)).
					handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "unused-dcr-client")))
				meta := registrationTestMeta(server)
				meta.AuthorizationResponseISSParameterSupported = false
				meta.ClientIDMetadataDocumentSupported = true
				store := newRegistrationTestStore(t)
				if tc.seed != nil {
					tc.seed(t, store, meta.Issuer)
				}
				_, err := ResolveClient(context.Background(), server.Client, store, meta, tc.cfg(server), DefaultRedirectURI)
				authErr := requireAuthErrorKind(t, err, ErrKindConfiguration)
				if authErr.Issuer != meta.Issuer {
					t.Fatalf("AuthError issuer = %q, want %q", authErr.Issuer, meta.Issuer)
				}
				if paths := server.RequestPaths(); len(paths) != 0 {
					t.Fatalf("request paths = %v, want none", paths)
				}
			})
		}
	})
}

func TestDCRRequestAndResponseValidation(t *testing.T) {
	t.Parallel()

	t.Run("request fields and public registration response", func(t *testing.T) {
		t.Parallel()
		const (
			clientID                = "dcr-client-1"
			registrationAccessToken = "registration-access-token-1"
		)
		response := registrationTestDCRResponse(DefaultRedirectURI, clientID)
		response["registration_access_token"] = registrationAccessToken
		response["registration_client_uri"] = "{{base}}/register/" + clientID
		response["client_secret_expires_at"] = 0
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/register", response))
		meta := registrationTestMeta(server)
		rec, err := RegisterDynamicClient(context.Background(), server.Client, meta, Config{}, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("RegisterDynamicClient: %v", err)
		}
		if rec.Version != recordVersion || rec.Issuer != meta.Issuer || rec.Source != ClientSourceDCR ||
			rec.ClientID != clientID || rec.ClientSecret != "" || rec.RedirectURI != DefaultRedirectURI ||
			rec.TokenEndpointAuthMethod != "none" ||
			rec.RegistrationAccessToken != registrationAccessToken ||
			rec.RegistrationClientURI != server.URL+"/register/"+clientID ||
			rec.ClientSecretExpiresAt != nil || rec.RegistrationExpiry != nil {
			t.Fatalf("client record = %+v", rec)
		}
		if want := []string{"authorization_code", "refresh_token"}; !slices.Equal(rec.GrantTypes, want) {
			t.Fatalf("GrantTypes = %v, want %v", rec.GrantTypes, want)
		}
		if want := []string{"code"}; !slices.Equal(rec.ResponseTypes, want) {
			t.Fatalf("ResponseTypes = %v, want %v", rec.ResponseTypes, want)
		}
		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("registration requests = %+v, want one", requests)
		}
		request := requests[0]
		if request.Method != http.MethodPost || request.Path != "/register" {
			t.Fatalf("registration request = %s %s, want POST /register", request.Method, request.Path)
		}
		if got := request.Header.Get("Content-Type"); got != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", got)
		}
		if got := request.Header.Get("Accept"); got != "application/json" {
			t.Fatalf("Accept = %q, want application/json", got)
		}
		if got := request.Header.Get("Authorization"); got != "" {
			t.Fatalf("registration request sent Authorization header")
		}
		body := decodeRegistrationRequest(t, request)
		if !slices.Equal(body.RedirectURIs, []string{DefaultRedirectURI}) {
			t.Fatalf("request redirect_uris = %v, want [%s]", body.RedirectURIs, DefaultRedirectURI)
		}
		if want := []string{"authorization_code", "refresh_token"}; !slices.Equal(body.GrantTypes, want) {
			t.Fatalf("request grant_types = %v, want %v", body.GrantTypes, want)
		}
		if want := []string{"code"}; !slices.Equal(body.ResponseTypes, want) {
			t.Fatalf("request response_types = %v, want %v", body.ResponseTypes, want)
		}
		if body.TokenEndpointAuthMethod != "none" {
			t.Fatalf("request token_endpoint_auth_method = %q, want none", body.TokenEndpointAuthMethod)
		}
	})

	t.Run("issuer-specific redirect derivation when iss parameter unsupported", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript())
		meta := registrationTestMeta(server)
		meta.AuthorizationResponseISSParameterSupported = false
		derived, err := DeriveIssuerRedirectURI(DefaultRedirectURI, meta.Issuer)
		if err != nil {
			t.Fatalf("DeriveIssuerRedirectURI: %v", err)
		}
		server.script.handleJSON("/register", registrationTestDCRResponse(derived, "dcr-derived-client"))
		rec, err := RegisterDynamicClient(context.Background(), server.Client, meta, Config{}, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("RegisterDynamicClient: %v", err)
		}
		if rec.RedirectURI != derived {
			t.Fatalf("client redirect = %q, want %q", rec.RedirectURI, derived)
		}
		body := decodeRegistrationRequest(t, server.Requests()[0])
		if !slices.Equal(body.RedirectURIs, []string{derived}) {
			t.Fatalf("request redirect_uris = %v, want [%s]", body.RedirectURIs, derived)
		}
		recAgain, err := RegisterDynamicClient(context.Background(), server.Client, meta, Config{}, derived)
		if err != nil {
			t.Fatalf("RegisterDynamicClient with derived redirect: %v", err)
		}
		if recAgain.RedirectURI != derived {
			t.Fatalf("client redirect = %q, want %q", recAgain.RedirectURI, derived)
		}
		requests := server.Requests()
		if len(requests) != 2 {
			t.Fatalf("registration requests = %d, want 2", len(requests))
		}
		body = decodeRegistrationRequest(t, requests[1])
		if !slices.Equal(body.RedirectURIs, []string{derived}) {
			t.Fatalf("second request redirect_uris = %v, want [%s]", body.RedirectURIs, derived)
		}
	})

	t.Run("returned client_secret_post overrides global basic preference and expiry is retained", func(t *testing.T) {
		t.Parallel()
		const (
			clientSecret     = "client-secret-marker"
			expiresAtSeconds = int64(4102444800)
		)
		response := registrationTestDCRResponse(DefaultRedirectURI, "confidential-client")
		response["client_secret"] = clientSecret
		response["token_endpoint_auth_method"] = "client_secret_post"
		response["client_secret_expires_at"] = expiresAtSeconds
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/register", response))
		meta := registrationTestMeta(server)
		meta.TokenEndpointAuthMethodsSupported = []string{"client_secret_basic", "client_secret_post"}
		rec, err := RegisterDynamicClient(context.Background(), server.Client, meta, Config{}, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("RegisterDynamicClient: %v", err)
		}
		wantExpiry := time.Unix(expiresAtSeconds, 0).UTC()
		if rec.ClientSecret != clientSecret || rec.TokenEndpointAuthMethod != "client_secret_post" ||
			rec.ClientSecretExpiresAt == nil || !rec.ClientSecretExpiresAt.Equal(wantExpiry) {
			t.Fatalf("client record = %+v", rec)
		}
		body := decodeRegistrationRequest(t, server.Requests()[0])
		if body.TokenEndpointAuthMethod != "client_secret_basic" {
			t.Fatalf("request token_endpoint_auth_method = %q, want client_secret_basic", body.TokenEndpointAuthMethod)
		}
		method, err := NegotiateTokenEndpointAuthMethod(meta, rec, Config{})
		if err != nil {
			t.Fatalf("NegotiateTokenEndpointAuthMethod: %v", err)
		}
		if method != "client_secret_post" {
			t.Fatalf("negotiated method = %q, want client_secret_post", method)
		}
	})

	t.Run("omitted returned auth method with client_secret negotiates confidential method", func(t *testing.T) {
		t.Parallel()
		const clientSecret = "omitted-method-secret-marker"
		cases := []struct {
			name       string
			supported  []string
			wantMethod string
			wantErr    bool
		}{
			{name: "defaults to client_secret_basic", wantMethod: "client_secret_basic"},
			{name: "uses client_secret_post when only post advertised", supported: []string{"none", "client_secret_post"}, wantMethod: "client_secret_post"},
			{name: "fails when no confidential method advertised", supported: []string{"none"}, wantErr: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				response := registrationTestDCRResponse(DefaultRedirectURI, "secret-client")
				delete(response, "token_endpoint_auth_method")
				response["client_secret"] = clientSecret
				server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/register", response))
				meta := registrationTestMeta(server)
				meta.TokenEndpointAuthMethodsSupported = tc.supported
				rec, err := RegisterDynamicClient(context.Background(), server.Client, meta, Config{}, DefaultRedirectURI)
				if tc.wantErr {
					authErr := requireAuthErrorKind(t, err, ErrKindConfiguration)
					if authErr.Issuer != meta.Issuer {
						t.Fatalf("AuthError issuer = %q, want %q", authErr.Issuer, meta.Issuer)
					}
					if strings.Contains(err.Error(), clientSecret) {
						t.Fatalf("RegisterDynamicClient leaked client secret: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("RegisterDynamicClient: %v", err)
				}
				if rec.ClientSecret != clientSecret || rec.TokenEndpointAuthMethod != tc.wantMethod {
					t.Fatalf("client record = %+v, want method %q", rec, tc.wantMethod)
				}
				method, err := NegotiateTokenEndpointAuthMethod(meta, rec, Config{})
				if err != nil {
					t.Fatalf("NegotiateTokenEndpointAuthMethod: %v", err)
				}
				if method != tc.wantMethod {
					t.Fatalf("negotiated method = %q, want %q", method, tc.wantMethod)
				}
				body := decodeRegistrationRequest(t, server.Requests()[0])
				if body.TokenEndpointAuthMethod != "none" {
					t.Fatalf("request token_endpoint_auth_method = %q, want none", body.TokenEndpointAuthMethod)
				}
			})
		}
	})

	t.Run("returned redirect and registration URL validation", func(t *testing.T) {
		t.Parallel()
		otherRedirect := "https://client.example.test/callback"
		cases := []struct {
			name    string
			mutate  func(response map[string]any)
			wantErr bool
		}{
			{name: "extra valid redirect uri accepted", mutate: func(response map[string]any) {
				response["redirect_uris"] = []string{otherRedirect, DefaultRedirectURI}
			}},
			{name: "missing requested redirect uri", mutate: func(response map[string]any) {
				response["redirect_uris"] = []string{otherRedirect}
			}, wantErr: true},
			{name: "empty redirect uris", mutate: func(response map[string]any) {
				response["redirect_uris"] = []string{}
			}, wantErr: true},
			{name: "returned non-loopback http redirect", mutate: func(response map[string]any) {
				response["redirect_uris"] = []string{DefaultRedirectURI, "http://client.example.test/callback"}
			}, wantErr: true},
			{name: "returned registration client uri must be https or loopback", mutate: func(response map[string]any) {
				response["registration_client_uri"] = "http://client.example.test/register/1"
			}, wantErr: true},
			{name: "returned registration client uri https accepted", mutate: func(response map[string]any) {
				response["registration_client_uri"] = "https://client.example.test/register/1"
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				response := registrationTestDCRResponse(DefaultRedirectURI, "dcr-client-1")
				tc.mutate(response)
				server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/register", response))
				meta := registrationTestMeta(server)
				rec, err := RegisterDynamicClient(context.Background(), server.Client, meta, Config{}, DefaultRedirectURI)
				if tc.wantErr {
					requireAuthErrorKind(t, err, ErrKindConfiguration)
					return
				}
				if err != nil {
					t.Fatalf("RegisterDynamicClient: %v", err)
				}
				if rec.RedirectURI != DefaultRedirectURI {
					t.Fatalf("client redirect = %q, want %q", rec.RedirectURI, DefaultRedirectURI)
				}
			})
		}
	})

	t.Run("oversized response is rejected without leaking body", func(t *testing.T) {
		t.Parallel()
		const marker = "oversized-response-marker"
		body := marker + strings.Repeat("x", maxMetadataResponseBytes)
		server := startTLSOAuthTestServer(t, newOAuthScript().handle("/register", oauthScriptResponse{Body: body}))
		meta := registrationTestMeta(server)
		_, err := RegisterDynamicClient(context.Background(), server.Client, meta, Config{}, DefaultRedirectURI)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if strings.Contains(err.Error(), marker) {
			t.Fatalf("RegisterDynamicClient leaked response body: %v", err)
		}
	})

	t.Run("error response bodies are sanitized", func(t *testing.T) {
		t.Parallel()
		const marker = "raw-error-description-marker"
		cases := []struct {
			name string
			body string
		}{
			{
				name: "known error code with description",
				body: `{"error":"invalid_redirect_uri","error_description":"` + marker + `"}`,
			},
			{
				name: "unknown error code marker",
				body: `{"error":"` + marker + `","error_description":"` + marker + `"}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				server := startTLSOAuthTestServer(t, newOAuthScript().handle("/register", oauthScriptResponse{
					Status:  http.StatusBadRequest,
					Body:    tc.body,
					Headers: map[string]string{"Content-Type": "application/json"},
				}))
				meta := registrationTestMeta(server)
				_, err := RegisterDynamicClient(context.Background(), server.Client, meta, Config{}, DefaultRedirectURI)
				requireAuthErrorKind(t, err, ErrKindConfiguration)
				if strings.Contains(err.Error(), marker) {
					t.Fatalf("RegisterDynamicClient leaked error body: %v", err)
				}
			})
		}
	})

	t.Run("registration endpoint and redirect validation", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name     string
			meta     func(*oauthTestServer) AuthServerMeta
			redirect string
		}{
			{
				name: "missing registration endpoint",
				meta: func(server *oauthTestServer) AuthServerMeta {
					meta := registrationTestMeta(server)
					meta.RegistrationEndpoint = ""
					return meta
				},
				redirect: DefaultRedirectURI,
			},
			{
				name: "non-https registration endpoint",
				meta: func(server *oauthTestServer) AuthServerMeta {
					meta := registrationTestMeta(server)
					meta.RegistrationEndpoint = "http://client.example.test/register"
					return meta
				},
				redirect: DefaultRedirectURI,
			},
			{
				name:     "invalid redirect uri",
				meta:     registrationTestMeta,
				redirect: "http://client.example.test/callback",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				server := startTLSOAuthTestServer(t, newOAuthScript().
					handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "unused")))
				_, err := RegisterDynamicClient(context.Background(), server.Client, tc.meta(server), Config{}, tc.redirect)
				requireAuthErrorKind(t, err, ErrKindConfiguration)
				if paths := server.RequestPaths(); len(paths) != 0 {
					t.Fatalf("request paths = %v, want none", paths)
				}
			})
		}
	})

	t.Run("returned types and auth method validation", func(t *testing.T) {
		t.Parallel()

		t.Run("omitted types and auth method use defaults", func(t *testing.T) {
			t.Parallel()
			response := map[string]any{
				"client_id":     "defaults-client",
				"redirect_uris": []string{DefaultRedirectURI},
			}
			server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/register", response))
			meta := registrationTestMeta(server)
			rec, err := RegisterDynamicClient(context.Background(), server.Client, meta, Config{}, DefaultRedirectURI)
			if err != nil {
				t.Fatalf("RegisterDynamicClient: %v", err)
			}
			if want := []string{"authorization_code"}; !slices.Equal(rec.GrantTypes, want) {
				t.Fatalf("GrantTypes = %v, want %v", rec.GrantTypes, want)
			}
			if want := []string{"code"}; !slices.Equal(rec.ResponseTypes, want) {
				t.Fatalf("ResponseTypes = %v, want %v", rec.ResponseTypes, want)
			}
			if rec.TokenEndpointAuthMethod != "none" {
				t.Fatalf("TokenEndpointAuthMethod = %q, want none", rec.TokenEndpointAuthMethod)
			}
		})

		t.Run("grant types omitting refresh_token succeed without refresh and cached reuse", func(t *testing.T) {
			t.Parallel()
			response := registrationTestDCRResponse(DefaultRedirectURI, "code-only-client")
			response["grant_types"] = []string{"authorization_code"}
			server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/register", response))
			meta := registrationTestMeta(server)
			rec, err := RegisterDynamicClient(context.Background(), server.Client, meta, Config{}, DefaultRedirectURI)
			if err != nil {
				t.Fatalf("RegisterDynamicClient: %v", err)
			}
			if slices.Contains(rec.GrantTypes, "refresh_token") {
				t.Fatalf("GrantTypes = %v, want no refresh_token", rec.GrantTypes)
			}
			store := newRegistrationTestStore(t)
			if err := store.SaveClient(rec); err != nil {
				t.Fatalf("SaveClient: %v", err)
			}
			got, err := ResolveClient(context.Background(), server.Client, store, meta, Config{}, DefaultRedirectURI)
			if err != nil {
				t.Fatalf("ResolveClient: %v", err)
			}
			if got.ClientID != rec.ClientID || !slices.Equal(got.GrantTypes, rec.GrantTypes) {
				t.Fatalf("resolved client = %+v, want cached %+v", got, rec)
			}
			if requests := server.Requests(); len(requests) != 1 {
				t.Fatalf("registration was repeated: %+v", requests)
			}
		})

		cases := []struct {
			name   string
			mutate func(response map[string]any)
		}{
			{name: "grant types missing authorization code", mutate: func(response map[string]any) {
				response["grant_types"] = []string{"refresh_token"}
			}},
			{name: "empty grant types", mutate: func(response map[string]any) {
				response["grant_types"] = []string{}
			}},
			{name: "response types missing code", mutate: func(response map[string]any) {
				response["response_types"] = []string{"token"}
			}},
			{name: "unsupported returned token auth method", mutate: func(response map[string]any) {
				response["token_endpoint_auth_method"] = "private_key_jwt"
			}},
			{name: "confidential method without client secret", mutate: func(response map[string]any) {
				response["token_endpoint_auth_method"] = "client_secret_basic"
			}},
			{name: "missing client id", mutate: func(response map[string]any) {
				delete(response, "client_id")
			}},
			{name: "missing redirect uris", mutate: func(response map[string]any) {
				delete(response, "redirect_uris")
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				response := registrationTestDCRResponse(DefaultRedirectURI, "invalid-client")
				tc.mutate(response)
				server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/register", response))
				meta := registrationTestMeta(server)
				_, err := RegisterDynamicClient(context.Background(), server.Client, meta, Config{}, DefaultRedirectURI)
				authErr := requireAuthErrorKind(t, err, ErrKindConfiguration)
				if authErr.Issuer != meta.Issuer {
					t.Fatalf("AuthError issuer = %q, want %q", authErr.Issuer, meta.Issuer)
				}
			})
		}
	})
}

func TestRevocationAuthMethodNegotiation(t *testing.T) {
	t.Parallel()
	const (
		issuer = "https://issuer.example.test"
		secret = "client-secret-marker"
	)
	cases := []struct {
		name    string
		meta    AuthServerMeta
		rec     ClientRecord
		cfg     Config
		want    string
		wantErr bool
	}{
		{
			name: "public client defaults to none",
			meta: AuthServerMeta{Issuer: issuer},
			rec:  ClientRecord{ClientID: "public-client"},
			want: "none",
		},
		{
			name: "public client accepted when none is advertised",
			meta: AuthServerMeta{Issuer: issuer, RevocationEndpointAuthMethodsSupported: []string{"none"}},
			rec:  ClientRecord{ClientID: "public-client"},
			want: "none",
		},
		{
			name: "confidential client defaults to basic when metadata list is absent",
			meta: AuthServerMeta{Issuer: issuer},
			rec:  ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			want: "client_secret_basic",
		},
		{
			name: "confidential client prefers basic when basic and post are advertised",
			meta: AuthServerMeta{Issuer: issuer, RevocationEndpointAuthMethodsSupported: []string{"client_secret_post", "client_secret_basic"}},
			rec:  ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			want: "client_secret_basic",
		},
		{
			name: "confidential client selects post when only post is advertised",
			meta: AuthServerMeta{Issuer: issuer, RevocationEndpointAuthMethodsSupported: []string{"client_secret_post"}},
			rec:  ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			want: "client_secret_post",
		},
		{
			name: "config secret fallback selects basic",
			meta: AuthServerMeta{Issuer: issuer},
			rec:  ClientRecord{Source: ClientSourceConfig, ClientID: "config-client"},
			cfg:  Config{ClientID: "config-client", ClientSecret: secret},
			want: "client_secret_basic",
		},
		{
			name: "public DCR client ignores unrelated config secret",
			meta: AuthServerMeta{Issuer: issuer},
			rec:  ClientRecord{Source: ClientSourceDCR, ClientID: "dcr-public-client"},
			cfg:  Config{ClientID: "unrelated-config-client", ClientSecret: secret},
			want: "none",
		},
		{
			name: "public manual client ignores unrelated config secret",
			meta: AuthServerMeta{Issuer: issuer},
			rec:  ClientRecord{Source: ClientSourceManual, ClientID: "manual-public-client"},
			cfg:  Config{ClientID: "unrelated-config-client", ClientSecret: secret},
			want: "none",
		},
		{
			name: "returned client method wins over metadata",
			meta: AuthServerMeta{Issuer: issuer, RevocationEndpointAuthMethodsSupported: []string{"client_secret_basic"}},
			rec:  ClientRecord{ClientID: "confidential-client", ClientSecret: secret, RevocationAuthMethod: "client_secret_post"},
			want: "client_secret_post",
		},
		{
			name:    "unsupported metadata method fails",
			meta:    AuthServerMeta{Issuer: issuer, RevocationEndpointAuthMethodsSupported: []string{"private_key_jwt"}},
			rec:     ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			wantErr: true,
		},
		{
			name:    "unsupported returned method fails",
			meta:    AuthServerMeta{Issuer: issuer, RevocationEndpointAuthMethodsSupported: []string{"none"}},
			rec:     ClientRecord{ClientID: "confidential-client", ClientSecret: secret, RevocationAuthMethod: "private_key_jwt"},
			wantErr: true,
		},
		{
			name:    "public client fails when metadata excludes none",
			meta:    AuthServerMeta{Issuer: issuer, RevocationEndpointAuthMethodsSupported: []string{"client_secret_basic"}},
			rec:     ClientRecord{ClientID: "public-client"},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := NegotiateRevocationAuthMethod(tc.meta, tc.rec, tc.cfg)
			if tc.wantErr {
				authErr := requireAuthErrorKind(t, err, ErrKindConfiguration)
				if authErr.Issuer != issuer {
					t.Fatalf("AuthError issuer = %q, want %q", authErr.Issuer, issuer)
				}
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("negotiation error leaked client secret: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("NegotiateRevocationAuthMethod: %v", err)
			}
			if got != tc.want {
				t.Fatalf("revocation auth method = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDCRTokenEndpointAuthMethodNegotiation(t *testing.T) {
	t.Parallel()
	const (
		issuer = "https://issuer.example.test"
		secret = "client-secret-marker"
	)
	cases := []struct {
		name    string
		meta    AuthServerMeta
		rec     ClientRecord
		cfg     Config
		want    string
		wantErr bool
	}{
		{
			name: "public client defaults to none",
			meta: AuthServerMeta{Issuer: issuer},
			rec:  ClientRecord{ClientID: "public-client"},
			want: "none",
		},
		{
			name: "public client accepted when none is advertised",
			meta: AuthServerMeta{Issuer: issuer, TokenEndpointAuthMethodsSupported: []string{"none"}},
			rec:  ClientRecord{ClientID: "public-client"},
			want: "none",
		},
		{
			name: "confidential client defaults to basic when metadata list is absent",
			meta: AuthServerMeta{Issuer: issuer},
			rec:  ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			want: "client_secret_basic",
		},
		{
			name: "confidential client prefers basic when basic and post are advertised",
			meta: AuthServerMeta{Issuer: issuer, TokenEndpointAuthMethodsSupported: []string{"client_secret_post", "client_secret_basic"}},
			rec:  ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			want: "client_secret_basic",
		},
		{
			name: "confidential client selects post when only post is advertised",
			meta: AuthServerMeta{Issuer: issuer, TokenEndpointAuthMethodsSupported: []string{"client_secret_post"}},
			rec:  ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			want: "client_secret_post",
		},
		{
			name: "returned post wins over metadata basic",
			meta: AuthServerMeta{Issuer: issuer, TokenEndpointAuthMethodsSupported: []string{"client_secret_basic"}},
			rec:  ClientRecord{ClientID: "confidential-client", ClientSecret: secret, TokenEndpointAuthMethod: "client_secret_post"},
			want: "client_secret_post",
		},
		{
			name: "returned basic wins over metadata post",
			meta: AuthServerMeta{Issuer: issuer, TokenEndpointAuthMethodsSupported: []string{"client_secret_post"}},
			rec:  ClientRecord{ClientID: "confidential-client", ClientSecret: secret, TokenEndpointAuthMethod: "client_secret_basic"},
			want: "client_secret_basic",
		},
		{
			name: "config secret fallback selects basic",
			meta: AuthServerMeta{Issuer: issuer},
			rec:  ClientRecord{Source: ClientSourceConfig, ClientID: "config-client"},
			cfg:  Config{ClientID: "config-client", ClientSecret: secret},
			want: "client_secret_basic",
		},
		{
			name: "config record with empty config client id falls back to config secret",
			meta: AuthServerMeta{Issuer: issuer},
			rec:  ClientRecord{Source: ClientSourceConfig, ClientID: "config-client"},
			cfg:  Config{ClientSecret: secret},
			want: "client_secret_basic",
		},
		{
			name: "public DCR client ignores unrelated config secret",
			meta: AuthServerMeta{Issuer: issuer},
			rec:  ClientRecord{Source: ClientSourceDCR, ClientID: "dcr-public-client"},
			cfg:  Config{ClientID: "unrelated-config-client", ClientSecret: secret},
			want: "none",
		},
		{
			name: "public manual client ignores unrelated config secret",
			meta: AuthServerMeta{Issuer: issuer},
			rec:  ClientRecord{Source: ClientSourceManual, ClientID: "manual-public-client"},
			cfg:  Config{ClientID: "unrelated-config-client", ClientSecret: secret},
			want: "none",
		},
		{
			name: "config client with different client id ignores config secret",
			meta: AuthServerMeta{Issuer: issuer},
			rec:  ClientRecord{Source: ClientSourceConfig, ClientID: "other-config-client"},
			cfg:  Config{ClientID: "config-client", ClientSecret: secret},
			want: "none",
		},
		{
			name:    "unsupported returned method fails",
			meta:    AuthServerMeta{Issuer: issuer, TokenEndpointAuthMethodsSupported: []string{"none"}},
			rec:     ClientRecord{ClientID: "confidential-client", ClientSecret: secret, TokenEndpointAuthMethod: "private_key_jwt"},
			wantErr: true,
		},
		{
			name:    "unsupported metadata method fails",
			meta:    AuthServerMeta{Issuer: issuer, TokenEndpointAuthMethodsSupported: []string{"private_key_jwt"}},
			rec:     ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := NegotiateTokenEndpointAuthMethod(tc.meta, tc.rec, tc.cfg)
			if tc.wantErr {
				authErr := requireAuthErrorKind(t, err, ErrKindConfiguration)
				if authErr.Issuer != issuer {
					t.Fatalf("AuthError issuer = %q, want %q", authErr.Issuer, issuer)
				}
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("negotiation error leaked client secret: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("NegotiateTokenEndpointAuthMethod: %v", err)
			}
			if got != tc.want {
				t.Fatalf("token endpoint auth method = %q, want %q", got, tc.want)
			}
		})
	}
}

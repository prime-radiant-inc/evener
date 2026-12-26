package mcpauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/internal/testwait"
)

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

func registrationTestClientRecord(issuer, endpoint, redirectURI string, source ClientSource, clientID string) ClientRecord {
	record := ClientRecord{
		Version:                 recordVersion,
		Issuer:                  issuer,
		Source:                  source,
		ClientID:                clientID,
		RedirectURI:             redirectURI,
		TokenEndpointAuthMethod: "none",
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
	}
	if source == ClientSourceManual {
		record.Endpoint = endpoint
	}
	return record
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

	newCIMDLoginService := func(t *testing.T, authMethods []string, cimdPath string, cimdDoc map[string]any, accessTok, refreshTok string) (*Service, *Store, *oauthTestServer) {
		t.Helper()
		asMeta := oauthAuthServerMetadataAt("{{base}}", "{{base}}")
		asMeta["client_id_metadata_document_supported"] = true
		if authMethods != nil {
			asMeta["token_endpoint_auth_methods_supported"] = authMethods
		}
		script := newOAuthScript().
			handleJSON("/.well-known/oauth-protected-resource/mcp", flowTestProtectedResource("{{base}}/mcp", nil, "{{base}}")).
			handleJSON("/.well-known/oauth-authorization-server", asMeta).
			handleJSON("/token", flowTestTokenSuccess(accessTok, refreshTok, ""))
		if cimdDoc != nil {
			script.handleJSON(cimdPath, cimdDoc)
		}
		server := startTLSOAuthTestServer(t, script)
		store := newTestStore(t)
		endpoint := server.URL + "/mcp"
		cfg := Config{ClientMetadataURL: server.URL + cimdPath}
		svc := NewService(store, server.Client, func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		})
		return svc, store, server
	}

	completeCIMDLogin := func(t *testing.T, svc *Service, store *Store, server *oauthTestServer, name string) TokenRecord {
		t.Helper()
		login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: name})
		if err != nil {
			t.Fatalf("BeginLogin: %v", err)
		}
		parsed, err := url.Parse(login.AuthURL)
		if err != nil {
			t.Fatalf("parse AuthURL: %v", err)
		}
		callback := DefaultRedirectURI + "?code=auth-code&state=" + url.QueryEscape(parsed.Query().Get("state")) + "&iss=" + url.QueryEscape(server.URL)
		if _, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
			FlowID:      login.FlowID,
			RedirectURL: callback,
		}); err != nil {
			t.Fatalf("CompleteLogin: %v", err)
		}
		stored, found, err := store.LoadToken(server.URL, server.URL+"/mcp")
		if err != nil || !found {
			t.Fatalf("LoadToken = (%+v, found=%v, err=%v)", stored, found, err)
		}
		return stored
	}

	t.Run("unreachable local CIMD document leaves grants unset and persists AS-issued refresh token", func(t *testing.T) {
		t.Parallel()
		svc, store, server := newCIMDLoginService(t, nil, "/missing-client.json", nil, "cimd-access-unfetched", "cimd-refresh-as-issued")
		cimdURL := server.URL + "/missing-client.json"
		cfg := Config{ClientMetadataURL: cimdURL}
		if !clientSupportsRefresh(ClientRecord{Source: ClientSourceConfig, ClientID: cimdURL}, cfg) {
			t.Fatal("clientSupportsRefresh rejected uninspected CIMD client with empty GrantTypes")
		}
		stored := completeCIMDLogin(t, svc, store, server, "cimd-unreachable")
		if stored.AccessToken != "cimd-access-unfetched" || stored.RefreshToken != "cimd-refresh-as-issued" {
			t.Fatalf("stored = (%q, %q), want (cimd-access-unfetched, cimd-refresh-as-issued)", stored.AccessToken, stored.RefreshToken)
		}
	})

	t.Run("fetched CIMD document omitting refresh_token does not persist refresh token", func(t *testing.T) {
		t.Parallel()
		doc := registrationTestCIMDDoc("/client-no-refresh.json", DefaultRedirectURI)
		svc, store, server := newCIMDLoginService(t, []string{"none"}, "/client-no-refresh.json", doc, "cimd-access-no-refresh", "cimd-refresh-should-not-persist")
		stored := completeCIMDLogin(t, svc, store, server, "cimd-no-refresh")
		if stored.RefreshToken != "" {
			t.Fatalf("RefreshToken = %q, want empty when fetched CIMD document omits refresh_token", stored.RefreshToken)
		}
	})

	t.Run("fetched CIMD document with explicit refresh_token persists refresh token", func(t *testing.T) {
		t.Parallel()
		doc := registrationTestCIMDDoc("/client-refresh.json", DefaultRedirectURI)
		doc["grant_types"] = []string{grantTypeAuthorizationCode, grantTypeRefreshToken}
		svc, store, server := newCIMDLoginService(t, []string{"client_secret_basic", "none"}, "/client-refresh.json", doc, "cimd-access-with-refresh", "cimd-refresh-persisted")
		stored := completeCIMDLogin(t, svc, store, server, "cimd-refresh")
		if stored.RefreshToken != "cimd-refresh-persisted" {
			t.Fatalf("RefreshToken = %q, want cimd-refresh-persisted", stored.RefreshToken)
		}
	})

	t.Run("CIMD login fails fast when AS metadata excludes none auth method", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name  string
			path  string
			serve bool
		}{
			{name: "fetched CIMD document", path: "/client.json", serve: true},
			{name: "unreachable CIMD document", path: "/missing.json", serve: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var doc map[string]any
				if tc.serve {
					doc = registrationTestCIMDDoc(tc.path, DefaultRedirectURI)
				}
				svc, _, _ := newCIMDLoginService(t, []string{"client_secret_basic"}, tc.path, doc, "", "")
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

// lateAnswerTransport returns a response that the server sent only after the
// request's context ended. net/http does the same when the response reaches it
// while it is still closing the connection.
type lateAnswerTransport struct {
	base   http.RoundTripper
	gaveUp chan struct{}
}

func (t lateAnswerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	context.AfterFunc(req.Context(), func() { close(t.gaveUp) })
	return t.base.RoundTrip(req.WithContext(context.WithoutCancel(req.Context())))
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
				panic(http.ErrAbortHandler) // returning would send an empty 200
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
		store := newTestStore(t)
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

		testwait.Receive(t, "the CIMD local fetch to connect to the test server", cimdStarted)

		res := testwait.Receive(t, "BeginLogin to proceed past the hung CIMD server", resCh)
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

	t.Run("an answer that arrives only after the fetch gave up is a fetch failure", func(t *testing.T) {
		t.Parallel()
		gaveUp := make(chan struct{})
		srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			// Returning without writing sends an empty 200, as a slow server
			// does when it notices that its client hung up.
			<-gaveUp
		}))
		t.Cleanup(srv.Close)
		client := &http.Client{Transport: lateAnswerTransport{base: srv.Client().Transport, gaveUp: gaveUp}}
		if err := TryInspectCIMDDocument(context.Background(), client, srv.URL+"/client.json", DefaultRedirectURI); err != nil {
			t.Fatalf("late answer = %v, want nil", err)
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
		store := newTestStore(t)
		_, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", Config{ClientMetadataURL: server.URL + "/client.json"}, DefaultRedirectURI)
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
			rec, err := ResolveClient(context.Background(), srv.Client(), store, meta, meta.Issuer+"/mcp", Config{}, DefaultRedirectURI)
			ch1 <- res{rec: rec, err: err}
		}()
		<-started
		contended := make(chan struct{})
		var contendOnce sync.Once
		store.onLockContention = func() { contendOnce.Do(func() { close(contended) }) }
		go func() {
			rec, err := ResolveClient(context.Background(), srv.Client(), store, meta, meta.Issuer+"/mcp", Config{}, DefaultRedirectURI)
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
		rec, err := ResolveClient(context.Background(), srv.Client(), store, meta, meta.Issuer+"/mcp", Config{}, DefaultRedirectURI)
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
			{name: "explicit valid fields", mutate: func(doc map[string]any) {
				doc["token_endpoint_auth_method"] = "none"
				doc["grant_types"] = []string{"authorization_code"}
				doc["response_types"] = []string{"code"}
			}},
			{name: "client id mismatch", mutate: func(doc map[string]any) {
				doc["client_id"] = "{{base}}/client-id-secret-marker.json"
			}, wantErr: true, leak: "client-id-secret-marker"},
			{name: "blank client name", mutate: func(doc map[string]any) {
				doc["client_name"] = "   "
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
			{name: "response types missing code", mutate: func(doc map[string]any) {
				doc["response_types"] = []string{"token"}
			}, wantErr: true},
			{name: "non-none auth method rejected", mutate: func(doc map[string]any) {
				doc["token_endpoint_auth_method"] = "client_secret_basic"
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
		store := newTestStore(t)
		rec, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", cfg, DefaultRedirectURI)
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
		if stored, found, err := store.LoadClient(meta.Issuer, DefaultRedirectURI); err != nil || found {
			t.Fatalf("stored client = (%+v, found=%v, err=%v), want none", stored, found, err)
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
		store := newTestStore(t)
		rec, err := ResolveClient(context.Background(), closedClient, store, meta, meta.Issuer+"/mcp", cfg, DefaultRedirectURI)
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
		store := newTestStore(t)
		manual := registrationTestClientRecord(meta.Issuer, meta.Issuer+"/mcp", DefaultRedirectURI, ClientSourceManual, "manual-client")
		manual.ClientSecret = "manual-secret"
		if err := store.SaveClient(manual); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		cfg := Config{ClientID: "config-client", ClientSecret: "config-secret"}
		got, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", cfg, DefaultRedirectURI)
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
		if stored, found, err := store.LoadManualClient(meta.Issuer, meta.Issuer+"/mcp", DefaultRedirectURI); err != nil || !found || !reflect.DeepEqual(stored, manual) {
			t.Fatalf("stored client = (%+v, found=%v, err=%v), want only manual record %+v", stored, found, err, manual)
		}
	})

	t.Run("config public client has no stored record", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript())
		meta := registrationTestMeta(server)
		store := newTestStore(t)
		got, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", Config{ClientID: "public-config-client"}, DefaultRedirectURI)
		if err != nil {
			t.Fatalf("ResolveClient: %v", err)
		}
		if got.Source != ClientSourceConfig || got.ClientID != "public-config-client" || got.ClientSecret != "" {
			t.Fatalf("client record = %+v", got)
		}
		if stored, found, err := store.LoadClient(meta.Issuer, DefaultRedirectURI); err != nil || found {
			t.Fatalf("stored client = (%+v, found=%v, err=%v), want none", stored, found, err)
		}
	})

	t.Run("cached manual registration wins over configured client metadata document", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/client.json", registrationTestCIMDDoc("/client.json", DefaultRedirectURI)).
			handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "dcr-client")))
		meta := registrationTestMeta(server)
		meta.ClientIDMetadataDocumentSupported = true
		store := newTestStore(t)
		manual := registrationTestClientRecord(meta.Issuer, meta.Issuer+"/mcp", DefaultRedirectURI, ClientSourceManual, "manual-client")
		manual.ClientSecret = "manual-secret"
		if err := store.SaveClient(manual); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		cfg := Config{ClientMetadataURL: server.URL + "/client.json"}
		got, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", cfg, DefaultRedirectURI)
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
		store := newTestStore(t)
		manual := registrationTestClientRecord(meta.Issuer, meta.Issuer+"/mcp", DefaultRedirectURI, ClientSourceManual, "manual-client")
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
				got, err := ResolveClient(context.Background(), server.Client, store, caseMeta, caseMeta.Issuer+"/mcp", Config{ClientMetadataURL: tc.cimdURL}, DefaultRedirectURI)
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
		store := newTestStore(t)
		manual := registrationTestClientRecord(meta.Issuer, meta.Issuer+"/mcp", DefaultRedirectURI, ClientSourceManual, "manual-client")
		if err := store.SaveClient(manual); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		_, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", Config{ClientMetadataURL: server.URL + "/client.json"}, DefaultRedirectURI)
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
		store := newTestStore(t)
		cached := registrationTestClientRecord(meta.Issuer, "", DefaultRedirectURI, ClientSourceDCR, "cached-dcr-client")
		expiry := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
		cached.ClientSecretExpiresAt = &expiry
		if err := store.SaveClient(cached); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		cfg := Config{ClientMetadataURL: server.URL + "/client.json"}
		got, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", cfg, DefaultRedirectURI)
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
		store := newTestStore(t)
		cfg := Config{ClientMetadataURL: server.URL + "/client.json"}
		_, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", cfg, DefaultRedirectURI)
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
		store := newTestStore(t)
		cfg := Config{ClientMetadataURL: server.URL + "/client.json"}
		_, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", cfg, DefaultRedirectURI)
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
		store := newTestStore(t)
		cached := registrationTestClientRecord(meta.Issuer, "", DefaultRedirectURI, ClientSourceDCR, "cached-dcr-client")
		cached.ClientSecret = "cached-secret"
		cached.RegistrationAccessToken = "cached-registration-token"
		cached.RegistrationClientURI = meta.Issuer + "/register/cached-dcr-client"
		expiry := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
		cached.ClientSecretExpiresAt = &expiry
		if err := store.SaveClient(cached); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		got, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", Config{}, DefaultRedirectURI)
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
		store := newTestStore(t)
		past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		expired := registrationTestClientRecord(meta.Issuer, "", DefaultRedirectURI, ClientSourceDCR, "old-client")
		expired.ClientSecretExpiresAt = &past
		if err := store.SaveClient(expired); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		got, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", Config{}, DefaultRedirectURI)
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
		store := newTestStore(t)
		past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		expired := registrationTestClientRecord(meta.Issuer, "", DefaultRedirectURI, ClientSourceDCR, "old-client")
		expired.ClientSecretExpiresAt = &past
		if err := store.SaveClient(expired); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		_, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", Config{}, DefaultRedirectURI)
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
		store := newTestStore(t)
		past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		manual := registrationTestClientRecord(meta.Issuer, meta.Issuer+"/mcp", DefaultRedirectURI, ClientSourceManual, "manual-client")
		manual.ClientSecret = "manual-secret"
		manual.ClientSecretExpiresAt = &past
		if err := store.SaveClient(manual); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		got, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", Config{}, DefaultRedirectURI)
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
		store := newTestStore(t)
		got, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", Config{}, DefaultRedirectURI)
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
		again, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", Config{}, DefaultRedirectURI)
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
		store := newTestStore(t)
		_, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", Config{}, DefaultRedirectURI)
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
		store := newTestStore(t)
		_, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", Config{}, DefaultRedirectURI)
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
					manual := registrationTestClientRecord(issuer, issuer+"/mcp", DefaultRedirectURI, ClientSourceManual, "manual-client")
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
				store := newTestStore(t)
				if tc.seed != nil {
					tc.seed(t, store, meta.Issuer)
				}
				_, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", tc.cfg(server), DefaultRedirectURI)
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

func TestResolveClientPriorityAndCacheCases(t *testing.T) {
	t.Parallel()

	const derivedRedirect = "<derived>"
	const cimdClientID = "<cimd>"
	cases := []struct {
		name                  string
		cfg                   func(*oauthTestServer, string) Config
		meta                  func(*oauthTestServer) AuthServerMeta
		unreachableCIMD       bool
		scriptCIMD            bool
		scriptBadCIMDPath     string
		scriptRegister        bool
		scriptFreshDCR        bool
		scriptDerivedRedirect bool
		seedManual            bool
		manualSecret          string
		manualExpired         bool
		cachedDCR             string
		cachedDCRFull         bool
		cachedDCRFuture       bool
		cachedDCRExpired      bool
		wantKind              string
		wantClientID          string
		wantSecret            string
		wantRedirect          string
		wantRequests          []string
		checkManualStored     bool
		checkNoStoredClient   bool
		checkCachedDCRStored  bool
		checkExpiredGone      bool
		checkDCRStoredNew     bool
		checkDCRRedirect      bool
		secondResolve         bool
	}{
		{
			name: "config pre-registered client wins over manual cache and is not stored",
			cfg: func(*oauthTestServer, string) Config {
				return Config{ClientID: "config-client", ClientSecret: "config-secret"}
			},
			scriptCIMD:        true,
			scriptRegister:    true,
			seedManual:        true,
			manualSecret:      "manual-secret",
			wantKind:          "config",
			wantClientID:      "config-client",
			wantSecret:        "config-secret",
			wantRedirect:      DefaultRedirectURI,
			checkManualStored: true,
		},
		{
			name:                "config public client has no stored record",
			cfg:                 func(*oauthTestServer, string) Config { return Config{ClientID: "public-config-client"} },
			wantKind:            "config",
			wantClientID:        "public-config-client",
			wantSecret:          "",
			wantRedirect:        DefaultRedirectURI,
			checkNoStoredClient: true,
		},
		{
			name: "cached manual registration wins over configured client metadata document",
			cfg: func(server *oauthTestServer, _ string) Config {
				return Config{ClientMetadataURL: server.URL + "/client.json"}
			},
			meta: func(server *oauthTestServer) AuthServerMeta {
				meta := registrationTestMeta(server)
				meta.ClientIDMetadataDocumentSupported = true
				return meta
			},
			scriptCIMD:     true,
			scriptRegister: true,
			seedManual:     true,
			manualSecret:   "manual-secret",
			wantKind:       "manual",
		},
		{
			name: "cached manual registration wins when configured CIMD is invalid",
			cfg: func(server *oauthTestServer, _ string) Config {
				return Config{ClientMetadataURL: server.URL + "/client.json"}
			},
			meta: func(server *oauthTestServer) AuthServerMeta {
				meta := registrationTestMeta(server)
				meta.ClientIDMetadataDocumentSupported = true
				return meta
			},
			scriptBadCIMDPath: "/wrong.json",
			scriptRegister:    true,
			seedManual:        true,
			manualSecret:      "manual-secret",
			wantKind:          "manual",
		},
		{
			name: "cached manual registration wins when configured CIMD is unreachable",
			cfg:  func(_ *oauthTestServer, cimdURL string) Config { return Config{ClientMetadataURL: cimdURL} },
			meta: func(server *oauthTestServer) AuthServerMeta {
				meta := registrationTestMeta(server)
				meta.ClientIDMetadataDocumentSupported = true
				return meta
			},
			unreachableCIMD:   true,
			scriptBadCIMDPath: "/wrong.json",
			scriptRegister:    true,
			seedManual:        true,
			manualSecret:      "manual-secret",
			wantKind:          "manual",
		},
		{
			name: "cached manual registration wins when configured CIMD is unsupported",
			cfg: func(server *oauthTestServer, _ string) Config {
				return Config{ClientMetadataURL: server.URL + "/client.json"}
			},
			scriptBadCIMDPath: "/wrong.json",
			scriptRegister:    true,
			seedManual:        true,
			manualSecret:      "manual-secret",
			wantKind:          "manual",
		},
		{
			name: "cached manual registration requires issuer identification when CIMD is configured",
			cfg: func(server *oauthTestServer, _ string) Config {
				return Config{ClientMetadataURL: server.URL + "/client.json"}
			},
			meta: func(server *oauthTestServer) AuthServerMeta {
				meta := registrationTestMeta(server)
				meta.ClientIDMetadataDocumentSupported = true
				meta.AuthorizationResponseISSParameterSupported = false
				return meta
			},
			scriptCIMD: true,
			seedManual: true,
			wantKind:   "errConfiguration",
		},
		{
			name: "client metadata document wins over cached DCR",
			cfg: func(server *oauthTestServer, _ string) Config {
				return Config{ClientMetadataURL: server.URL + "/client.json"}
			},
			meta: func(server *oauthTestServer) AuthServerMeta {
				meta := registrationTestMeta(server)
				meta.ClientIDMetadataDocumentSupported = true
				return meta
			},
			scriptCIMD:           true,
			scriptRegister:       true,
			cachedDCR:            "cached-dcr-client",
			cachedDCRFuture:      true,
			wantKind:             "config",
			wantClientID:         cimdClientID,
			wantRedirect:         DefaultRedirectURI,
			wantRequests:         []string{"/client.json"},
			checkCachedDCRStored: true,
		},
		{
			name: "configured CIMD without server advertising fails without DCR fallback",
			cfg: func(server *oauthTestServer, _ string) Config {
				return Config{ClientMetadataURL: server.URL + "/client.json"}
			},
			scriptCIMD:     true,
			scriptRegister: true,
			wantKind:       "errConfiguration",
		},
		{
			name: "rejected CIMD document fails without DCR fallback",
			cfg: func(server *oauthTestServer, _ string) Config {
				return Config{ClientMetadataURL: server.URL + "/client.json"}
			},
			meta: func(server *oauthTestServer) AuthServerMeta {
				meta := registrationTestMeta(server)
				meta.ClientIDMetadataDocumentSupported = true
				return meta
			},
			scriptBadCIMDPath: "/other.json",
			scriptRegister:    true,
			wantKind:          "errConfiguration",
			wantRequests:      []string{"/client.json"},
		},
		{
			name:           "cached DCR registration is reused",
			cfg:            func(*oauthTestServer, string) Config { return Config{} },
			scriptRegister: true,
			cachedDCR:      "cached-dcr-client",
			cachedDCRFull:  true,
			wantKind:       "cachedDCR",
		},
		{
			name:              "expired cached DCR secret is evicted and re-registered",
			cfg:               func(*oauthTestServer, string) Config { return Config{} },
			scriptFreshDCR:    true,
			cachedDCR:         "old-client",
			cachedDCRExpired:  true,
			wantKind:          "dcr",
			wantClientID:      "new-client",
			wantRedirect:      DefaultRedirectURI,
			wantRequests:      []string{"/register"},
			checkDCRStoredNew: true,
		},
		{
			name: "expired cached DCR without registration endpoint requires a client",
			cfg:  func(*oauthTestServer, string) Config { return Config{} },
			meta: func(server *oauthTestServer) AuthServerMeta {
				meta := registrationTestMeta(server)
				meta.RegistrationEndpoint = ""
				return meta
			},
			cachedDCR:        "old-client",
			cachedDCRExpired: true,
			wantKind:         "errClientRequired",
			checkExpiredGone: true,
		},
		{
			name:           "cached manual record is not treated as expiring DCR",
			cfg:            func(*oauthTestServer, string) Config { return Config{} },
			scriptRegister: true,
			seedManual:     true,
			manualSecret:   "manual-secret",
			manualExpired:  true,
			wantKind:       "manual",
		},
		{
			name: "DCR derives issuer-specific redirect and caches by it",
			cfg:  func(*oauthTestServer, string) Config { return Config{} },
			meta: func(server *oauthTestServer) AuthServerMeta {
				meta := registrationTestMeta(server)
				meta.AuthorizationResponseISSParameterSupported = false
				return meta
			},
			scriptDerivedRedirect: true,
			wantKind:              "dcr",
			wantClientID:          "dcr-derived-client",
			wantRedirect:          derivedRedirect,
			wantRequests:          []string{"/register"},
			checkDCRRedirect:      true,
			secondResolve:         true,
		},
		{
			name: "no usable registration path returns client required",
			cfg:  func(*oauthTestServer, string) Config { return Config{} },
			meta: func(server *oauthTestServer) AuthServerMeta {
				meta := registrationTestMeta(server)
				meta.RegistrationEndpoint = ""
				return meta
			},
			wantKind: "errClientRequired",
		},
		{
			name: "empty registration endpoint without issuer identification requires a configured client",
			cfg:  func(*oauthTestServer, string) Config { return Config{} },
			meta: func(server *oauthTestServer) AuthServerMeta {
				meta := registrationTestMeta(server)
				meta.RegistrationEndpoint = ""
				meta.AuthorizationResponseISSParameterSupported = false
				return meta
			},
			wantKind: "errConfiguration",
		},
		{
			name: "issuer identification unavailable refuses config client",
			cfg:  func(*oauthTestServer, string) Config { return Config{ClientID: "config-client"} },
			meta: func(server *oauthTestServer) AuthServerMeta {
				meta := registrationTestMeta(server)
				meta.AuthorizationResponseISSParameterSupported = false
				meta.ClientIDMetadataDocumentSupported = true
				return meta
			},
			scriptCIMD:     true,
			scriptRegister: true,
			wantKind:       "errConfiguration",
		},
		{
			name: "issuer identification unavailable refuses manual cached client",
			cfg:  func(*oauthTestServer, string) Config { return Config{} },
			meta: func(server *oauthTestServer) AuthServerMeta {
				meta := registrationTestMeta(server)
				meta.AuthorizationResponseISSParameterSupported = false
				meta.ClientIDMetadataDocumentSupported = true
				return meta
			},
			scriptCIMD:     true,
			scriptRegister: true,
			seedManual:     true,
			wantKind:       "errConfiguration",
		},
		{
			name: "issuer identification unavailable refuses client metadata document",
			cfg: func(server *oauthTestServer, _ string) Config {
				return Config{ClientMetadataURL: server.URL + "/client.json"}
			},
			meta: func(server *oauthTestServer) AuthServerMeta {
				meta := registrationTestMeta(server)
				meta.AuthorizationResponseISSParameterSupported = false
				meta.ClientIDMetadataDocumentSupported = true
				return meta
			},
			scriptCIMD:     true,
			scriptRegister: true,
			wantKind:       "errConfiguration",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := newOAuthScript()
			if tc.scriptCIMD {
				script.handleJSON("/client.json", registrationTestCIMDDoc("/client.json", DefaultRedirectURI))
			}
			if tc.scriptBadCIMDPath != "" {
				script.handleJSON("/client.json", map[string]any{
					"client_id":     "{{base}}" + tc.scriptBadCIMDPath,
					"client_name":   "Evener",
					"redirect_uris": []string{DefaultRedirectURI},
				})
			}
			if tc.scriptRegister {
				script.handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "unused-dcr-client"))
			}
			if tc.scriptFreshDCR {
				fresh := registrationTestDCRResponse(DefaultRedirectURI, "new-client")
				fresh["client_secret_expires_at"] = int64(4102444800)
				script.handleJSON("/register", fresh)
			}
			var derivedURI string
			server := startTLSOAuthTestServer(t, script)
			meta := registrationTestMeta(server)
			if tc.meta != nil {
				meta = tc.meta(server)
			}
			if tc.scriptDerivedRedirect {
				var err error
				derivedURI, err = DeriveIssuerRedirectURI(DefaultRedirectURI, meta.Issuer)
				if err != nil {
					t.Fatalf("DeriveIssuerRedirectURI: %v", err)
				}
				script.handleJSON("/register", registrationTestDCRResponse(derivedURI, "dcr-derived-client"))
			}
			unreachableCIMD := ""
			if tc.unreachableCIMD {
				closed := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
				unreachableCIMD = closed.URL + "/client.json"
				closed.Close()
			}
			cimdURL := server.URL + "/client.json"
			if tc.unreachableCIMD {
				cimdURL = unreachableCIMD
			}
			cfg := Config{}
			if tc.cfg != nil {
				cfg = tc.cfg(server, cimdURL)
			}
			store := newTestStore(t)
			manual := registrationTestClientRecord(meta.Issuer, meta.Issuer+"/mcp", DefaultRedirectURI, ClientSourceManual, "manual-client")
			if tc.manualSecret != "" {
				manual.ClientSecret = tc.manualSecret
			}
			if tc.manualExpired {
				past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
				manual.ClientSecretExpiresAt = &past
			}
			if tc.seedManual {
				if err := store.SaveClient(manual); err != nil {
					t.Fatalf("SaveClient(manual): %v", err)
				}
			}
			cached := registrationTestClientRecord(meta.Issuer, "", DefaultRedirectURI, ClientSourceDCR, tc.cachedDCR)
			if tc.cachedDCRFull {
				cached.ClientSecret = "cached-secret"
				cached.RegistrationAccessToken = "cached-registration-token"
				cached.RegistrationClientURI = meta.Issuer + "/register/cached-dcr-client"
				expiry := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
				cached.ClientSecretExpiresAt = &expiry
			}
			if tc.cachedDCRFuture {
				expiry := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
				cached.ClientSecretExpiresAt = &expiry
			}
			if tc.cachedDCRExpired {
				past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
				cached.ClientSecretExpiresAt = &past
			}
			if tc.cachedDCR != "" {
				if err := store.SaveClient(cached); err != nil {
					t.Fatalf("SaveClient(cached): %v", err)
				}
			}

			got, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", cfg, DefaultRedirectURI)
			switch tc.wantKind {
			case "config":
				if err != nil {
					t.Fatalf("ResolveClient: %v", err)
				}
				wantClientID := tc.wantClientID
				if wantClientID == cimdClientID {
					wantClientID = cfg.ClientMetadataURL
				}
				if got.Source != ClientSourceConfig || got.ClientID != wantClientID ||
					got.ClientSecret != tc.wantSecret || got.RedirectURI != tc.wantRedirect {
					t.Fatalf("client record = %+v, want config id=%q secret=%q redirect=%q", got, wantClientID, tc.wantSecret, tc.wantRedirect)
				}
			case "manual":
				if err != nil {
					t.Fatalf("ResolveClient: %v", err)
				}
				if !reflect.DeepEqual(got, manual) {
					t.Fatalf("client record = %+v, want cached manual client %+v", got, manual)
				}
			case "cachedDCR":
				if err != nil {
					t.Fatalf("ResolveClient: %v", err)
				}
				if !reflect.DeepEqual(got, cached) {
					t.Fatalf("client record = %+v, want cached %+v", got, cached)
				}
			case "dcr":
				if err != nil {
					t.Fatalf("ResolveClient: %v", err)
				}
				wantRedirect := tc.wantRedirect
				if wantRedirect == derivedRedirect {
					wantRedirect = derivedURI
				}
				wantExpiry := time.Unix(4102444800, 0).UTC()
				if got.ClientID != tc.wantClientID || got.Source != ClientSourceDCR || got.RedirectURI != wantRedirect ||
					(tc.checkDCRStoredNew && (got.ClientSecretExpiresAt == nil || !got.ClientSecretExpiresAt.Equal(wantExpiry))) {
					t.Fatalf("client record = %+v, want dcr id=%q redirect=%q", got, tc.wantClientID, wantRedirect)
				}
			case "errConfiguration":
				authErr := requireAuthErrorKind(t, err, ErrKindConfiguration)
				if authErr.Issuer != meta.Issuer {
					t.Fatalf("AuthError issuer = %q, want %q", authErr.Issuer, meta.Issuer)
				}
			case "errClientRequired":
				authErr := requireAuthErrorKind(t, err, ErrKindClientRequired)
				if authErr.Issuer != meta.Issuer {
					t.Fatalf("AuthError issuer = %q, want %q", authErr.Issuer, meta.Issuer)
				}
			default:
				t.Fatalf("unknown wantKind %q", tc.wantKind)
			}
			if paths := server.RequestPaths(); !slices.Equal(paths, tc.wantRequests) {
				t.Fatalf("request paths = %v, want %v", paths, tc.wantRequests)
			}
			if tc.checkManualStored {
				if stored, found, err := store.LoadManualClient(meta.Issuer, meta.Issuer+"/mcp", DefaultRedirectURI); err != nil || !found || !reflect.DeepEqual(stored, manual) {
					t.Fatalf("stored client = (%+v, found=%v, err=%v), want only manual record %+v", stored, found, err, manual)
				}
			}
			if tc.checkNoStoredClient {
				if stored, found, err := store.LoadClient(meta.Issuer, DefaultRedirectURI); err != nil || found {
					t.Fatalf("stored client = (%+v, found=%v, err=%v), want none", stored, found, err)
				}
			}
			if tc.checkCachedDCRStored {
				stored, found, err := store.LoadClient(meta.Issuer, DefaultRedirectURI)
				if err != nil || !found {
					t.Fatalf("LoadClient cached DCR = %+v, %v, %v", stored, found, err)
				}
				if !reflect.DeepEqual(stored, cached) {
					t.Fatalf("cached DCR record changed: %+v", stored)
				}
			}
			if tc.checkExpiredGone {
				if _, found, loadErr := store.LoadClient(meta.Issuer, DefaultRedirectURI); loadErr != nil || found {
					t.Fatalf("expired cached client still present: found=%v err=%v", found, loadErr)
				}
			}
			if tc.checkDCRStoredNew {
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
			}
			if tc.checkDCRRedirect {
				requests := server.Requests()
				if len(requests) != 1 || requests[0].Path != "/register" {
					t.Fatalf("registration requests = %+v, want one POST /register", requests)
				}
				body := decodeRegistrationRequest(t, requests[0])
				if !slices.Equal(body.RedirectURIs, []string{derivedURI}) {
					t.Fatalf("request redirect_uris = %v, want [%s]", body.RedirectURIs, derivedURI)
				}
			}
			if tc.secondResolve {
				again, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", cfg, DefaultRedirectURI)
				if err != nil {
					t.Fatalf("second ResolveClient: %v", err)
				}
				if !reflect.DeepEqual(again, got) {
					t.Fatalf("second resolve = %+v, want cached %+v", again, got)
				}
				if requests := server.Requests(); len(requests) != 1 {
					t.Fatalf("second resolve made registration requests: %+v", requests)
				}
			}
		})
	}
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
			store := newTestStore(t)
			if err := store.SaveClient(rec); err != nil {
				t.Fatalf("SaveClient: %v", err)
			}
			got, err := ResolveClient(context.Background(), server.Client, store, meta, meta.Issuer+"/mcp", Config{}, DefaultRedirectURI)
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

// TestClientAuthMethodNegotiation covers both NegotiateTokenEndpointAuthMethod
// and NegotiateRevocationAuthMethod (shared negotiateClientAuthMethod logic).
func TestClientAuthMethodNegotiation(t *testing.T) {
	t.Parallel()
	const (
		issuer = "https://issuer.example.test"
		secret = "client-secret-marker"
	)
	cases := []struct {
		name         string
		supported    []string
		rec          ClientRecord
		clientMethod string
		cfg          Config
		want         string
		wantErr      bool
	}{
		{
			name: "public client defaults to none",
			rec:  ClientRecord{ClientID: "public-client"},
			want: "none",
		},
		{
			name:      "public client accepted when none is advertised",
			supported: []string{"none"},
			rec:       ClientRecord{ClientID: "public-client"},
			want:      "none",
		},
		{
			name: "confidential client defaults to basic when metadata list is absent",
			rec:  ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			want: "client_secret_basic",
		},
		{
			name:      "confidential client prefers basic when basic and post are advertised",
			supported: []string{"client_secret_post", "client_secret_basic"},
			rec:       ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			want:      "client_secret_basic",
		},
		{
			name:      "confidential client selects post when only post is advertised",
			supported: []string{"client_secret_post"},
			rec:       ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			want:      "client_secret_post",
		},
		{
			name:         "returned post wins over metadata basic",
			supported:    []string{"client_secret_basic"},
			rec:          ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			clientMethod: "client_secret_post",
			want:         "client_secret_post",
		},
		{
			name:         "returned basic wins over metadata post",
			supported:    []string{"client_secret_post"},
			rec:          ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			clientMethod: "client_secret_basic",
			want:         "client_secret_basic",
		},
		{
			name: "config secret fallback selects basic",
			rec:  ClientRecord{Source: ClientSourceConfig, ClientID: "config-client"},
			cfg:  Config{ClientID: "config-client", ClientSecret: secret},
			want: "client_secret_basic",
		},
		{
			name: "config record with empty config client id falls back to config secret",
			rec:  ClientRecord{Source: ClientSourceConfig, ClientID: "config-client"},
			cfg:  Config{ClientSecret: secret},
			want: "client_secret_basic",
		},
		{
			name: "public DCR client ignores unrelated config secret",
			rec:  ClientRecord{Source: ClientSourceDCR, ClientID: "dcr-public-client"},
			cfg:  Config{ClientID: "unrelated-config-client", ClientSecret: secret},
			want: "none",
		},
		{
			name: "public manual client ignores unrelated config secret",
			rec:  ClientRecord{Source: ClientSourceManual, ClientID: "manual-public-client"},
			cfg:  Config{ClientID: "unrelated-config-client", ClientSecret: secret},
			want: "none",
		},
		{
			name: "config client with different client id ignores config secret",
			rec:  ClientRecord{Source: ClientSourceConfig, ClientID: "other-config-client"},
			cfg:  Config{ClientID: "config-client", ClientSecret: secret},
			want: "none",
		},
		{
			name:         "unsupported returned method fails",
			supported:    []string{"none"},
			rec:          ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			clientMethod: "private_key_jwt",
			wantErr:      true,
		},
		{
			name:      "unsupported metadata method fails",
			supported: []string{"private_key_jwt"},
			rec:       ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			wantErr:   true,
		},
		{
			name:      "public client fails when metadata excludes none",
			supported: []string{"client_secret_basic"},
			rec:       ClientRecord{ClientID: "public-client"},
			wantErr:   true,
		},
	}
	endpoints := []struct {
		name string
		run  func(supported []string, rec ClientRecord, clientMethod string, cfg Config) (string, error)
	}{
		{
			name: "token",
			run: func(supported []string, rec ClientRecord, clientMethod string, cfg Config) (string, error) {
				rec.TokenEndpointAuthMethod = clientMethod
				return NegotiateTokenEndpointAuthMethod(AuthServerMeta{Issuer: issuer, TokenEndpointAuthMethodsSupported: supported}, rec, cfg)
			},
		},
		{
			name: "revocation",
			run: func(supported []string, rec ClientRecord, clientMethod string, cfg Config) (string, error) {
				rec.RevocationAuthMethod = clientMethod
				return NegotiateRevocationAuthMethod(AuthServerMeta{Issuer: issuer, RevocationEndpointAuthMethodsSupported: supported}, rec, cfg)
			},
		},
	}
	for _, ep := range endpoints {
		for _, tc := range cases {
			t.Run(ep.name+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				got, err := ep.run(tc.supported, tc.rec, tc.clientMethod, tc.cfg)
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
					t.Fatalf("negotiate(%s): %v", ep.name, err)
				}
				if got != tc.want {
					t.Fatalf("%s auth method = %q, want %q", ep.name, got, tc.want)
				}
			})
		}
	}
}

func TestResolveClient_DCRRegistrationReusedAcrossEndpoints(t *testing.T) {
	t.Parallel()
	server := startTLSOAuthTestServer(t, newOAuthScript().
		handleJSON("/register", registrationTestDCRResponse(DefaultRedirectURI, "shared-dcr-client")))
	meta := registrationTestMeta(server)
	store := newTestStore(t)

	first, err := ResolveClient(context.Background(), server.Client, store, meta, "https://mcp1.example.test/mcp", Config{}, DefaultRedirectURI)
	if err != nil {
		t.Fatalf("ResolveClient(first endpoint): %v", err)
	}
	second, err := ResolveClient(context.Background(), server.Client, store, meta, "https://mcp2.example.test/mcp", Config{}, DefaultRedirectURI)
	if err != nil {
		t.Fatalf("ResolveClient(second endpoint): %v", err)
	}
	if first.Source != ClientSourceDCR || first.ClientID != "shared-dcr-client" || first.Endpoint != "" {
		t.Fatalf("first client = %+v, want shared DCR client without endpoint", first)
	}
	if !reflect.DeepEqual(second, first) {
		t.Fatalf("second client = %+v, want reused %+v", second, first)
	}
	if registrations := server.RequestsAt("/register"); len(registrations) != 1 {
		t.Fatalf("registration requests = %d, want 1", len(registrations))
	}
	if cached, found, loadErr := store.LoadClient(meta.Issuer, DefaultRedirectURI); loadErr != nil || !found || cached.ClientID != "shared-dcr-client" {
		t.Fatalf("LoadClient = (%+v, found=%v, err=%v), want shared DCR client", cached, found, loadErr)
	}
}

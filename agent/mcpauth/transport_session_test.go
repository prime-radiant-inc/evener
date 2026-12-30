package mcpauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/internal/testwait"
)

func clientBoundFingerprint(t *testing.T, client *http.Client) string {
	t.Helper()
	for rt := client.Transport; rt != nil; {
		if authRT, ok := rt.(*authenticatingTransport); ok {
			return authRT.currentBoundFingerprint()
		}
		unwrapper, ok := rt.(interface{ Unwrap() http.RoundTripper })
		if !ok {
			break
		}
		rt = unwrapper.Unwrap()
	}
	t.Fatal("client has no authenticating transport")
	return ""
}

func nonLoopbackTestClient(t *testing.T, srv *httptest.Server) (*http.Client, string) {
	t.Helper()
	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", srv.URL, err)
	}
	targetAddr := srv.Listener.Addr().String()
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, targetAddr)
	}
	t.Cleanup(transport.CloseIdleConnections)
	endpoint := "http://mcp.nonloopback.test:" + parsed.Port() + "/mcp"
	return &http.Client{Transport: transport}, endpoint
}

func TestAuthenticator_NonLoopbackAnonymousHTTP(t *testing.T) {
	t.Parallel()

	t.Run("anonymous cold handshake succeeds without bearer or metadata", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			requests []*http.Request
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests = append(requests, r.Clone(context.Background()))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		t.Cleanup(srv.Close)

		baseClient, endpoint := nonLoopbackTestClient(t, srv)
		store := newTestStore(t)
		auth := NewAuthenticator(store, baseClient)
		client, err := auth.NewHTTPClient(baseClient, endpoint, Config{}, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient(non-loopback HTTP): %v", err)
		}

		resp, err := client.Get(endpoint)
		if err != nil {
			t.Fatalf("anonymous GET to non-loopback HTTP endpoint: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			closeResponse(resp)
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		transportReadAllAndClose(t, resp)

		mu.Lock()
		got := slices.Clone(requests)
		mu.Unlock()
		if len(got) != 1 {
			t.Fatalf("requests = %d, want 1", len(got))
		}
		if got[0].URL.Path != "/mcp" {
			t.Fatalf("request path = %q, want /mcp", got[0].URL.Path)
		}
		if got[0].Header.Get("Authorization") != "" {
			t.Fatalf("Authorization = %q, want empty", got[0].Header.Get("Authorization"))
		}
	})

	t.Run("challenge on non-loopback HTTP rejects without bearer or metadata requests", func(t *testing.T) {
		t.Parallel()
		for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
			t.Run(http.StatusText(status), func(t *testing.T) {
				t.Parallel()
				var (
					mu       sync.Mutex
					requests []*http.Request
				)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					requests = append(requests, r.Clone(context.Background()))
					mu.Unlock()
					if status == http.StatusForbidden {
						w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="files:write"`)
					} else {
						w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="https://auth.example.test/prm", scope="files:read"`)
					}
					w.WriteHeader(status)
				}))
				t.Cleanup(srv.Close)

				baseClient, endpoint := nonLoopbackTestClient(t, srv)
				store := newTestStore(t)
				canonical, err := CanonicalEndpoint(endpoint)
				if err != nil {
					t.Fatalf("CanonicalEndpoint: %v", err)
				}
				// Even if a token exists in the store for this endpoint, it must never be attached over non-loopback HTTP.
				seedTransportToken(t, store, "https://issuer.example.test", canonical, "nonloopback-secret-token", "nonloopback-refresh")

				auth := NewAuthenticator(store, baseClient)
				client, err := auth.NewHTTPClient(baseClient, endpoint, transportTestConfig(), ClientOptions{})
				if err != nil {
					t.Fatalf("NewHTTPClient(non-loopback HTTP): %v", err)
				}

				resp, err := client.Get(endpoint)
				if resp != nil {
					closeResponse(resp)
				}
				requireAuthErrorKind(t, err, ErrKindConfiguration)

				mu.Lock()
				got := slices.Clone(requests)
				mu.Unlock()
				if len(got) != 1 {
					t.Fatalf("requests = %d, want 1 (cold anonymous only; no metadata or bearer retry)", len(got))
				}
				if got[0].Header.Get("Authorization") != "" {
					t.Fatalf("Authorization = %q, want empty", got[0].Header.Get("Authorization"))
				}
				if _, found, err := store.LoadChallenge(canonical); err != nil || found {
					t.Fatalf("LoadChallenge = (found=%v, err=%v), want none", found, err)
				}
			})
		}
	})
}

func TestAuthenticator_InFlight403AfterLogoutOrAccountSwitch(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name            string
		clearBeforeCall bool
		mutate          func(t *testing.T, store *Store, manager *TokenManager, endpoint string, cfg Config, accountA TokenRecord)
		verify          func(t *testing.T, store *Store, issuer, endpoint string)
	}{
		{
			name:            "late 403 from account A does not add pending or denied scopes to account B",
			clearBeforeCall: true,
			mutate: func(t *testing.T, store *Store, _ *TokenManager, _ string, _ Config, accountA TokenRecord) {
				accountB := accountA
				accountB.AccessToken = "token-account-b"
				accountB.RefreshToken = "refresh-b"
				accountB.SignInGeneration = 2
				accountB.PendingRequiredScopes = nil
				accountB.DeniedScopeSets = nil
				saveStoreTestToken(t, store, accountB)
			},
			verify: func(t *testing.T, store *Store, issuer, endpoint string) {
				storedB := loadStoredTokenRecord(t, store, issuer, endpoint)
				if storedB.AccessToken != "token-account-b" || storedB.SignInGeneration != 2 {
					t.Fatalf("stored account B mutated unexpectedly: %+v", storedB)
				}
				if len(storedB.PendingRequiredScopes) != 0 || len(storedB.DeniedScopeSets) != 0 {
					t.Fatalf("late 403 from account A contaminated account B: pending=%v denied=%v",
						storedB.PendingRequiredScopes, storedB.DeniedScopeSets)
				}
			},
		},
		{
			name: "late 403 after logout does not resurrect challenge or token",
			mutate: func(t *testing.T, _ *Store, manager *TokenManager, endpoint string, cfg Config, _ TokenRecord) {
				if _, err := manager.LogoutWithConfig(context.Background(), endpoint, cfg); err != nil {
					t.Fatalf("LogoutWithConfig: %v", err)
				}
			},
			verify: func(t *testing.T, store *Store, _, endpoint string) {
				if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 0 {
					t.Fatalf("tokens after logout = (%+v, err=%v), want none", tokens, err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			script := newOAuthScript()
			server, held := newHeldScriptedOAuthServer(t, script, "/mcp", 3)
			endpoint := server.URL + "/mcp"
			transportScriptMetadata(script, server, endpoint, server.URL)
			script.handle("/mcp",
				transportChallengeResponse(server.URL+"/prm", "", "files:read"),
				transportOKResponse(),
				transportForbiddenResponse(server.URL+"/prm", "insufficient_scope", "files:write"),
				transportOKResponse(),
			)
			cfg := transportTestConfig()

			accountA := seedTransportToken(t, store, server.URL, endpoint, "token-account-a", "refresh-a")
			accountA.RequestedScopes = []string{"files:read", "files:write"}
			accountA.GrantedScopes = []string{"files:read"}
			accountA.SignInGeneration = 1
			saveStoreTestToken(t, store, accountA)

			manager := NewTokenManager(store, ManagerOptions{HTTPClient: server.Client})
			auth := NewAuthenticator(store, server.Client)
			auth.Manager = manager
			client, err := auth.NewHTTPClient(server.Client, endpoint, cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			transportWarmUp(t, client, endpoint)
			if tc.clearBeforeCall {
				if err := store.DeleteChallenge(endpoint); err != nil {
					t.Fatalf("DeleteChallenge: %v", err)
				}
			}

			errCh := make(chan error, 1)
			go func() {
				resp, reqErr := client.Get(endpoint)
				if resp != nil {
					closeResponse(resp)
				}
				errCh <- reqErr
			}()
			testwait.Receive(t, "the in-flight request to reach the server", held.Held())
			tc.mutate(t, store, manager, endpoint, cfg, accountA)
			held.Release()
			requireAuthErrorKind(t, <-errCh, ErrKindInsufficientScope)
			tc.verify(t, store, server.URL, endpoint)
			if ch, found, err := store.LoadChallenge(endpoint); err != nil || found {
				t.Fatalf("late 403 wrote stale challenge record: (%+v, found=%v, err=%v)", ch, found, err)
			}
		})
	}
}

func doRealLogin(t *testing.T, svc *Service, endpoint, issuer, code string) TokenRecord {
	t.Helper()
	login, err := svc.BeginLogin(context.Background(), BeginLoginRequest{
		Name: flowTestName,
		CWD:  "/workspace",
	})
	if err != nil {
		t.Fatalf("BeginLogin(%s): %v", code, err)
	}
	flow := flowTestFlow(t, svc, login.FlowID)
	complete, err := svc.CompleteLogin(context.Background(), CompleteLoginRequest{
		Name:        flowTestName,
		FlowID:      login.FlowID,
		RedirectURL: flowTestCodeRedirect(t, login.RedirectURI, code, flow.state, issuer),
	})
	if err != nil {
		t.Fatalf("CompleteLogin(%s): %v", code, err)
	}
	if complete.Restart {
		t.Fatalf("CompleteLogin(%s) unexpectedly requested restart: %+v", code, complete)
	}
	rec, found, err := svc.Store.LoadToken(issuer, endpoint)
	if err != nil || !found {
		t.Fatalf("LoadToken after %s: found=%v err=%v", code, found, err)
	}
	return rec
}

func TestAuthenticator_SameIssuerLogoutAndSignInLate401(t *testing.T) {
	t.Parallel()

	t.Run("late 401 after same-issuer logout and new login does not replay under account B", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		script := newOAuthScript()
		server, held := newHeldScriptedOAuthServer(t, script, "/mcp", 3)
		endpoint := server.URL + "/mcp"
		cfg := transportTestConfig()
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, server.URL))
		script.handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata(server.URL, func(meta map[string]any) {
			meta["authorization_response_iss_parameter_supported"] = true
		}))
		script.handle("/token",
			oauthScriptResponse{JSON: flowTestTokenSuccess("account-a-token", "account-a-refresh", "files:read")},
			oauthScriptResponse{JSON: flowTestTokenSuccess("account-b-token", "account-b-refresh", "files:read")},
		)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportChallengeResponse(server.URL+"/prm", "invalid_token", "files:read"),
			transportOKResponse(),
		)

		combinedClient := server.Client
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		}}
		svc := NewService(store, combinedClient, resolver.Resolve)
		saveFlowTestChallenge(t, store, flowTestChallenge(endpoint, EndpointFingerprint(endpoint, &cfg), server.URL+"/prm", []string{"files:read"}, nil, time.Now()))

		recA := doRealLogin(t, svc, endpoint, server.URL, "code-account-a")
		if recA.SignInGeneration != 1 || recA.SignInID == "" || recA.AccessToken != "account-a-token" {
			t.Fatalf("account A record = %+v, want gen 1 account-a-token with SignInID", recA)
		}

		manager := NewTokenManager(store, ManagerOptions{HTTPClient: combinedClient})
		auth := NewAuthenticator(store, combinedClient)
		auth.Manager = manager
		client, err := auth.NewHTTPClient(combinedClient, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		transportWarmUp(t, client, endpoint)

		type postResult struct {
			status int
			err    error
		}
		resCh := make(chan postResult, 1)
		go func() {
			req, reqErr := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"account":"A"}`))
			if reqErr != nil {
				resCh <- postResult{err: reqErr}
				return
			}
			resp, doErr := client.Do(req)
			if resp != nil {
				status := resp.StatusCode
				closeResponse(resp)
				resCh <- postResult{status: status, err: doErr}
				return
			}
			resCh <- postResult{err: doErr}
		}()

		testwait.Receive(t, "account A's in-flight request to reach the server", held.Held())

		// Logout deletes the token record, so signing in as account B at the
		// SAME issuer starts again at SignInGeneration == 1.
		if _, err := manager.LogoutWithConfig(context.Background(), endpoint, cfg); err != nil {
			t.Fatalf("LogoutWithConfig: %v", err)
		}
		saveFlowTestChallenge(t, store, flowTestChallenge(endpoint, EndpointFingerprint(endpoint, &cfg), server.URL+"/prm", []string{"files:read"}, nil, time.Now()))
		recB := doRealLogin(t, svc, endpoint, server.URL, "code-account-b")
		if recB.SignInGeneration != 1 || recB.SignInID == "" || recB.SignInID == recA.SignInID || recB.AccessToken != "account-b-token" {
			t.Fatalf("account B record = %+v, want gen 1 account-b-token with distinct SignInID (A=%q)", recB, recA.SignInID)
		}
		tokenBefore := len(server.RequestsAt("/token"))

		held.Release()
		res := <-resCh
		requireAuthErrorKind(t, res.err, ErrKindNeedsAuth)

		mcpReqs := server.RequestsAt("/mcp")
		for i, request := range mcpReqs {
			authHeader := request.Header.Get("Authorization")
			if authHeader == "Bearer account-b-token" {
				t.Fatalf("account A request %d (%q) was replayed under account B's bearer token", i, string(request.Body))
			}
		}
		if tokenReqs := len(server.RequestsAt("/token")) - tokenBefore; tokenReqs != 0 {
			t.Fatalf("/token requests = %d after late 401, want 0", tokenReqs)
		}
		storedB, found, err := store.LoadToken(server.URL, endpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken(B) = (%+v, found=%v, err=%v)", storedB, found, err)
		}
		if storedB.State != TokenStateOK || storedB.AccessToken != "account-b-token" {
			t.Fatalf("stored account B altered = %+v, want intact ok account-b-token", storedB)
		}
	})

}

func TestAuthenticator_ColdAttachStoreChangeAndClientMismatch(t *testing.T) {
	t.Parallel()

	t.Run("cold challenge attach aborts without caching or sending stale token when store changes during discovery", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, server.URL))
		script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadata(server.URL))
		script.handle("/mcp", transportChallengeResponse(server.URL+"/prm", "", "files:read"))
		var loggedOut sync.Once
		cfg := transportTestConfig()
		rec := seedTransportToken(t, store, server.URL, endpoint, "stale-logged-out-token", "refresh-1")
		rec.SignInID = "signin-cold-1"
		saveStoreTestToken(t, store, rec)

		// Logout right after resolveColdSelection's ListTokens succeeds: trigger
		// logout via the challenge lock contention / after AS discovery finishes.
		// We simulate the race deterministically by wrapping store's on-disk
		// deletion inside a RoundTripper right before the retry attempt sends,
		// by deleting inside the /prm or AS metadata response? Wait: ListTokens
		// happens AFTER AS metadata! So to delete between ListTokens and sendAttempt,
		// we intercept the challenge save (which runs between resolveColdSelection
		// and sendAttempt) using store.syncDir!
		store.syncDir = func(dir string) error {
			loggedOut.Do(func() {
				lock, err := store.AcquireTokenLock(context.Background(), server.URL, endpoint)
				if err == nil {
					_ = lock.Delete()
					lock.Unlock()
				}
			})
			return nil
		}

		auth := NewAuthenticator(store, server.Client)
		client, err := auth.NewHTTPClient(server.Client, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		resp, reqErr := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		requireAuthErrorKind(t, reqErr, ErrKindNeedsAuth)
		for _, request := range server.RequestsAt("/mcp") {
			if h := request.Header.Get("Authorization"); h != "" {
				t.Fatalf("MCP server received stale Authorization %q after logout during cold attach", h)
			}
		}
		rt := client.Transport.(*authenticatingTransport)
		if rt.currentCredential() != nil {
			t.Fatalf("transport cached stale credential %+v after store changed", rt.currentCredential())
		}
	})

	t.Run("resolveColdSelection ignores mismatched configured client records in hasRecord fallback", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		issuerA := oauthServer.URL + "/issuer-a"
		issuerB := oauthServer.URL + "/issuer-b"
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, issuerA, issuerB))
		script.handleJSON("/.well-known/oauth-authorization-server/issuer-a", oauthAuthServerMetadata(issuerA))
		script.handleJSON("/.well-known/oauth-authorization-server/issuer-b", oauthAuthServerMetadata(issuerB))
		script.handle("/mcp", transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"))

		// Seed issuer-a with a mismatched old client in reauth_required state,
		// and issuer-b with a matching client in reauth_required state.
		recOld := seedTransportToken(t, store, issuerA, endpoint, "old-tok", "old-ref")
		recOld.ClientID = "client-old"
		recOld.State = TokenStateReauthRequired
		saveStoreTestToken(t, store, recOld)

		recMatch := seedTransportToken(t, store, issuerB, endpoint, "match-tok", "match-ref")
		recMatch.ClientID = "client-new"
		recMatch.State = TokenStateReauthRequired
		saveStoreTestToken(t, store, recMatch)

		auth := NewAuthenticator(store, oauthServer.Client)
		client, err := auth.NewHTTPClient(nil, endpoint, Config{ClientID: "client-new"}, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		resp, reqErr := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := requireAuthErrorKind(t, reqErr, ErrKindReauthRequired)
		if authErr.Issuer != issuerB {
			t.Fatalf("authErr.Issuer = %q, want compatible issuer %q", authErr.Issuer, issuerB)
		}
	})
}

func TestAuthenticator_RevalidatesCachedCredentialOnNonDeleteRequests(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, store *Store, issuer, endpoint string, rec TokenRecord)
	}{
		{
			name: "after logout",
			mutate: func(t *testing.T, store *Store, issuer, endpoint string, _ TokenRecord) {
				mgr := NewTokenManager(store, ManagerOptions{})
				if _, err := mgr.Logout(context.Background(), endpoint); err != nil {
					t.Fatalf("Logout: %v", err)
				}
			},
		},
		{
			name: "after same-issuer account switch",
			mutate: func(t *testing.T, store *Store, _ string, _ string, rec TokenRecord) {
				switched := rec
				switched.AccessToken = "token-account-b"
				switched.RefreshToken = "refresh-account-b"
				switched.SignInID = "signin-account-b"
				switched.SignInGeneration = 1
				saveStoreTestToken(t, store, switched)
			},
		},
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			t.Run(tc.name+"/"+method, func(t *testing.T) {
				t.Parallel()
				store := newTestStore(t)
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				cfg := transportTestConfig()
				transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
				script.handle("/mcp",
					transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
					transportOKResponse(),
					transportOKResponse(),
				)
				recA := seedTransportToken(t, store, oauthServer.URL, endpoint, "token-account-a", "refresh-account-a")
				recA.SignInID = "signin-account-a"
				saveStoreTestToken(t, store, recA)

				auth := NewAuthenticator(store, oauthServer.Client)
				client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
				if err != nil {
					t.Fatalf("NewHTTPClient: %v", err)
				}
				transportWarmUp(t, client, endpoint)

				tc.mutate(t, store, oauthServer.URL, endpoint, recA)
				oauthServer.ResetRequests()

				var req *http.Request
				if method == http.MethodGet {
					req, err = http.NewRequestWithContext(context.Background(), http.MethodGet, endpoint, nil)
					if err == nil {
						req.Header.Set("Accept", "text/event-stream")
					}
				} else {
					req, err = http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, strings.NewReader(`{}`))
					if err == nil {
						req.Header.Set("Content-Type", "application/json")
					}
				}
				if err != nil {
					t.Fatalf("NewRequest %s: %v", method, err)
				}
				resp, reqErr := client.Do(req)
				if resp != nil {
					closeResponse(resp)
				}
				requireAuthErrorKind(t, reqErr, ErrKindNeedsAuth)
				if reqs := oauthServer.RequestsAt("/mcp"); len(reqs) != 0 {
					t.Fatalf("%s after %s still sent %d request(s) with Auth=%q, want 0", method, tc.name, len(reqs), reqs[0].Header.Get("Authorization"))
				}
			})
		}
	}
}

func TestAuthenticator_ClearedCredentialFencesAllMethods(t *testing.T) {
	t.Parallel()

	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		t.Run(method+" after clear never cold-attaches account B", func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			oauthServer, script := newTransportOAuthServer(t)
			endpoint := oauthServer.URL + "/mcp"
			cfg := transportTestConfig()
			transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
			script.handle("/mcp",
				transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
				transportOKResponse(),
				transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
				transportOKResponse(),
			)
			recA := seedTransportToken(t, store, oauthServer.URL, endpoint, "token-account-a", "refresh-a")
			recA.SignInID = "signin-account-a"
			saveStoreTestToken(t, store, recA)

			auth := NewAuthenticator(store, oauthServer.Client)
			client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			transportWarmUp(t, client, endpoint)

			// Switch to Account B on the same issuer.
			recB := recA
			recB.AccessToken = "token-account-b"
			recB.RefreshToken = "refresh-b"
			recB.SignInID = "signin-account-b"
			recB.SignInGeneration = 2
			saveStoreTestToken(t, store, recB)
			fpB, err := store.CredentialFingerprint(endpoint)
			if err != nil {
				t.Fatalf("CredentialFingerprint(B): %v", err)
			}
			oauthServer.ResetRequests()

			// First request clears Account A's cached credential on the transport.
			firstResp, firstErr := client.Get(endpoint)
			if firstResp != nil {
				closeResponse(firstResp)
			}
			requireAuthErrorKind(t, firstErr, ErrKindNeedsAuth)

			// Follow-up POST/GET/DELETE on the same cleared client must fail
			// fenced without hitting the wire or cold-attaching Account B.
			var body io.Reader
			if method == http.MethodPost {
				body = strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/call"}`)
			}
			req, err := http.NewRequestWithContext(context.Background(), method, endpoint, body)
			if err != nil {
				t.Fatalf("NewRequest(%s): %v", method, err)
			}
			followResp, followErr := client.Do(req)
			if followResp != nil {
				closeResponse(followResp)
			}
			requireAuthErrorKind(t, followErr, ErrKindNeedsAuth)
			if reqs := oauthServer.RequestsAt("/mcp"); len(reqs) != 0 {
				t.Fatalf("%s after clear sent %d /mcp request(s) (auth=%q), want 0", method, len(reqs), reqs[0].Header.Get("Authorization"))
			}
			if gotFP := clientBoundFingerprint(t, client); gotFP == fpB {
				t.Fatalf("%s after clear stamped Account B fingerprint %q onto Account A transport", method, fpB)
			}
		})
	}
}

func TestAuthenticator_ColdAuthFailureDoesNotStampConcurrentFingerprint(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		holdPath    string
		setup       func(script *oauthScript, server *oauthTestServer, endpoint string)
		seedAccess  string
		seedRefresh string
		seedSignIn  string
		wantKind    AuthErrorKind
		label       string
	}{
		{
			name:     "cold 401 needs_auth when sign-in lands during AS discovery",
			holdPath: "/.well-known/oauth-authorization-server",
			setup: func(script *oauthScript, server *oauthTestServer, endpoint string) {
				script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, server.URL))
				script.handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata(server.URL, func(meta map[string]any) {
					meta["authorization_endpoint"] = server.URL + "/authorize"
					meta["token_endpoint"] = server.URL + "/token"
				}))
				script.handle("/mcp", transportChallengeResponse(server.URL+"/prm", "", "files:read"))
			},
			seedAccess:  "token-post-login",
			seedRefresh: "refresh-post-login",
			seedSignIn:  "signin-concurrent",
			wantKind:    ErrKindNeedsAuth,
			label:       "401",
		},
		{
			name:     "cold 403 insufficient_scope when sign-in lands during request",
			holdPath: "/mcp",
			setup: func(script *oauthScript, server *oauthTestServer, _ string) {
				script.handle("/mcp", transportForbiddenResponse(server.URL+"/prm", "insufficient_scope", "files:write"))
			},
			seedAccess:  "token-post-403-login",
			seedRefresh: "refresh-post-403",
			seedSignIn:  "signin-concurrent-403",
			wantKind:    ErrKindInsufficientScope,
			label:       "403",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			cfg := transportTestConfig()
			script := newOAuthScript()
			server, held := newHeldScriptedOAuthServer(t, script, tc.holdPath, 1)
			endpoint := server.URL + "/mcp"
			tc.setup(script, server, endpoint)

			auth := NewAuthenticator(store, server.Client)
			auth.Now = func() time.Time { return transportTestNow }
			client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}

			errCh := make(chan error, 1)
			go func() {
				resp, getErr := client.Get(endpoint)
				if resp != nil {
					closeResponse(resp)
				}
				errCh <- getErr
			}()

			<-held.Held()
			rec := seedTransportToken(t, store, server.URL, endpoint, tc.seedAccess, tc.seedRefresh)
			rec.SignInID = tc.seedSignIn
			saveStoreTestToken(t, store, rec)
			postLoginFP, err := store.CredentialFingerprint(endpoint)
			if err != nil {
				t.Fatalf("CredentialFingerprint(post-login): %v", err)
			}
			held.Release()

			getErr := <-errCh
			requireAuthErrorKind(t, getErr, tc.wantKind)
			currentFP, err := store.CredentialFingerprint(endpoint)
			if err != nil {
				t.Fatalf("CredentialFingerprint(current): %v", err)
			}
			gotFP := clientBoundFingerprint(t, client)
			if gotFP == postLoginFP || gotFP == currentFP {
				t.Fatalf("stale cold %s stamped post-login fingerprint: got=%q postLogin=%q current=%q", tc.label, gotFP, postLoginFP, currentFP)
			}
		})
	}
}

func TestAuthenticator_RacingCold401DoesNotCrossAccounts(t *testing.T) {
	t.Parallel()

	past := transportTestNow.Add(-time.Minute)
	for _, tc := range []struct {
		name           string
		expireAccountB bool
		checkFollowUp  bool
	}{
		{
			name:          "concurrent cold 401 paused in discovery never overwrites bound Account A with Account B",
			checkFollowUp: true,
		},
		{
			name:           "racing cold 401 with expired Account B does not refresh or bind Account B on Account A transport",
			expireAccountB: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			cfg := transportTestConfig()

			var (
				srvURL       string
				endpoint     string
				prmCalls     atomic.Int32
				tokenCalls   atomic.Int32
				bothInPRM    = make(chan struct{})
				allowReq2PRM = make(chan struct{})
				authMu       sync.Mutex
				seenAuth     []string
			)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/mcp":
					authHeader := r.Header.Get("Authorization")
					if authHeader == "" {
						w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srvURL+`/prm", scope="files:read"`)
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					authMu.Lock()
					seenAuth = append(seenAuth, authHeader)
					authMu.Unlock()
					w.WriteHeader(http.StatusOK)
				case "/prm":
					if prmCalls.Add(1) == 2 {
						close(bothInPRM)
						<-allowReq2PRM
					} else {
						<-bothInPRM
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
				case "/.well-known/oauth-authorization-server":
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(srvURL, srvURL))
				case "/token":
					tokenCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(flowTestTokenSuccess("token-account-b-refreshed", "refresh-b-2", "files:read"))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(func() {
				for _, ch := range []chan struct{}{bothInPRM, allowReq2PRM} {
					select {
					case <-ch:
					default:
						close(ch)
					}
				}
				srv.Close()
			})
			srvURL = srv.URL
			endpoint = srvURL + "/mcp"

			recA := seedTransportToken(t, store, srvURL, endpoint, "token-account-a", "refresh-a")
			recA.SignInID = "signin-account-a"
			recA.SignInGeneration = 1
			saveStoreTestToken(t, store, recA)

			auth := NewAuthenticator(store, srv.Client())
			auth.Now = func() time.Time { return transportTestNow }
			client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}

			type callResult struct {
				status int
				err    error
			}
			results := make(chan callResult, 2)
			for range 2 {
				go func() {
					resp, callErr := client.Get(endpoint)
					status := 0
					if resp != nil {
						status = resp.StatusCode
						closeResponse(resp)
					}
					results <- callResult{status: status, err: callErr}
				}()
			}

			first := <-results
			if first.err != nil || first.status != http.StatusOK {
				t.Fatalf("first cold call = (%d, %v), want (200, nil)", first.status, first.err)
			}

			recB := recA
			recB.AccessToken = "token-account-b"
			recB.RefreshToken = "refresh-b"
			recB.SignInID = "signin-account-b"
			recB.SignInGeneration = 2
			if tc.expireAccountB {
				recB.AccessToken = "token-account-b-expired"
				recB.Expiry = &past
			}
			saveStoreTestToken(t, store, recB)
			fpB, err := store.CredentialFingerprint(endpoint)
			if err != nil {
				t.Fatalf("CredentialFingerprint(B): %v", err)
			}
			close(allowReq2PRM)

			second := <-results
			requireAuthErrorKind(t, second.err, ErrKindNeedsAuth)
			if tokenCalls.Load() != 0 {
				t.Fatalf("/token refresh calls for Account B = %d, want 0", tokenCalls.Load())
			}
			authMu.Lock()
			gotAuth := slices.Clone(seenAuth)
			authMu.Unlock()
			if !slices.Equal(gotAuth, []string{"Bearer token-account-a"}) {
				t.Fatalf("seen Authorization headers = %v, want [Bearer token-account-a]", gotAuth)
			}
			if clientBoundFingerprint(t, client) == fpB {
				t.Fatalf("racing cold call stamped Account B fingerprint %q onto Account A transport", fpB)
			}
			if tc.checkFollowUp {
				followResp, followErr := client.Get(endpoint)
				if followResp != nil {
					closeResponse(followResp)
				}
				requireAuthErrorKind(t, followErr, ErrKindNeedsAuth)
				authMu.Lock()
				gotAuthAfter := slices.Clone(seenAuth)
				authMu.Unlock()
				if slices.Contains(gotAuthAfter, "Bearer token-account-b") {
					t.Fatalf("follow-up sent Account B token on Account A session: %v", gotAuthAfter)
				}
			}
		})
	}

	t.Run("cold 401 returning after sibling bound Account A refuses Account B", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()

		var (
			srvURL        string
			endpoint      string
			anonCalls     atomic.Int32
			req2InAnon    = make(chan struct{})
			allowReq2Anon = make(chan struct{})
			authMu        sync.Mutex
			seenAuth      []string
		)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/mcp":
				authHeader := r.Header.Get("Authorization")
				if authHeader == "" {
					switch anonCalls.Add(1) {
					case 1:
						<-req2InAnon
					case 2:
						close(req2InAnon)
						<-allowReq2Anon
					}
					w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srvURL+`/prm", scope="files:read"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				authMu.Lock()
				seenAuth = append(seenAuth, authHeader)
				authMu.Unlock()
				w.WriteHeader(http.StatusOK)
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(flowTestAuthMetadata(srvURL, func(meta map[string]any) {
					meta["authorization_endpoint"] = srvURL + "/authorize"
					meta["token_endpoint"] = srvURL + "/token"
				}))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(func() {
			for _, ch := range []chan struct{}{req2InAnon, allowReq2Anon} {
				select {
				case <-ch:
				default:
					close(ch)
				}
			}
			srv.Close()
		})
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		recA := seedTransportToken(t, store, srvURL, endpoint, "token-account-a", "refresh-a")
		recA.SignInID = "signin-account-a"
		recA.SignInGeneration = 1
		saveStoreTestToken(t, store, recA)

		auth := NewAuthenticator(store, srv.Client())
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}

		results := make(chan error, 2)
		for range 2 {
			go func() {
				resp, callErr := client.Get(endpoint)
				if resp != nil {
					closeResponse(resp)
				}
				results <- callErr
			}()
		}
		<-req2InAnon
		if firstErr := <-results; firstErr != nil {
			t.Fatalf("first cold call failed: %v", firstErr)
		}
		recB := recA
		recB.AccessToken = "token-account-b"
		recB.SignInID = "signin-account-b"
		recB.SignInGeneration = 2
		saveStoreTestToken(t, store, recB)
		close(allowReq2Anon)

		requireAuthErrorKind(t, <-results, ErrKindNeedsAuth)
		authMu.Lock()
		gotAuth := slices.Clone(seenAuth)
		authMu.Unlock()
		if !slices.Equal(gotAuth, []string{"Bearer token-account-a"}) {
			t.Fatalf("seen Authorization headers = %v, want [Bearer token-account-a]", gotAuth)
		}
	})

	t.Run("concurrent cold 401 requests under the same account both succeed", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()
		var tokenRequests atomic.Int32
		oauthServer := newQuietTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			base := "https://" + r.Host
			switch r.URL.Path {
			case "/mcp":
				if r.Header.Get("Authorization") == "Bearer token-same-a" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"ok":true}`)
					return
				}
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(base+"/prm", "", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(base+"/mcp", []string{"files:read", "files:write"}, base))
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(base, base))
			case "/token":
				tokenRequests.Add(1)
				http.NotFound(w, r)
			default:
				http.NotFound(w, r)
			}
		}))
		endpoint := oauthServer.URL + "/mcp"
		recA := seedTransportToken(t, store, oauthServer.URL, endpoint, "token-same-a", "refresh-same-a")
		recA.SignInID = "signin-same-a"
		recA.SignInGeneration = 1
		saveStoreTestToken(t, store, recA)

		auth := NewAuthenticator(store, oauthServer.Client())
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		errs := make(chan error, 2)
		for range 2 {
			go func() {
				resp, callErr := client.Get(endpoint)
				if resp != nil {
					if resp.StatusCode != http.StatusOK && callErr == nil {
						callErr = errors.New("unexpected non-200 status")
					}
					closeResponse(resp)
				}
				errs <- callErr
			}()
		}
		for range 2 {
			if callErr := <-errs; callErr != nil {
				t.Fatalf("concurrent same-account cold call failed: %v", callErr)
			}
		}
		if got := tokenRequests.Load(); got != 0 {
			t.Fatalf("token endpoint requests = %d, want 0", got)
		}
	})
}

func TestAuthenticator_CrossIssuerSignInDuringInFlightDoesNotStampNewFingerprint(t *testing.T) {
	t.Parallel()

	t.Run("in-flight 401 refresh failure after cross-issuer sign-in keeps pre-switch fingerprint", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()
		script := newOAuthScript()
		server, held := newHeldScriptedOAuthServer(t, script, "/mcp", 3)
		issuerA := server.URL + "/issuer-a"
		issuerB := server.URL + "/issuer-b"
		endpoint := server.URL + "/mcp"
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, issuerB, issuerA))
		script.handleJSON("/.well-known/oauth-authorization-server/issuer-a", flowTestAuthMetadata(issuerA, func(meta map[string]any) {
			meta["authorization_endpoint"] = issuerA + "/authorize"
			meta["token_endpoint"] = issuerA + "/token"
		}))
		script.handleJSON("/.well-known/oauth-authorization-server/issuer-b", flowTestAuthMetadata(issuerB, func(meta map[string]any) {
			meta["authorization_endpoint"] = issuerB + "/authorize"
			meta["token_endpoint"] = issuerB + "/token"
		}))
		script.handle("/issuer-a/token", oauthScriptResponse{
			Status: http.StatusBadRequest,
			JSON:   map[string]any{"error": "invalid_grant"},
		})
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
		)

		recA := seedTransportToken(t, store, issuerA, endpoint, "token-a", "refresh-a")
		recA.SignInID = "signin-issuer-a"
		recA.SignInGeneration = 1
		saveStoreTestToken(t, store, recA)

		auth := NewAuthenticator(store, server.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}

		transportWarmUp(t, client, endpoint)
		warmReqs := server.RequestsAt("/mcp")
		if len(warmReqs) != 2 || warmReqs[1].Header.Get("Authorization") != "Bearer token-a" {
			t.Fatalf("warm-up /mcp requests = %+v, want anonymous challenge then Bearer token-a retry", warmReqs)
		}

		errCh := make(chan error, 1)
		go func() {
			resp, callErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			errCh <- callErr
		}()
		<-held.Held()

		// Sign in on Issuer B while Issuer A's request is in flight.
		recB := seedTransportToken(t, store, issuerB, endpoint, "token-b", "refresh-b")
		recB.SignInID = "signin-issuer-b"
		recB.SignInGeneration = 2
		saveStoreTestToken(t, store, recB)
		held.Release()

		callErr := <-errCh
		authErr := requireAuthErrorKind(t, callErr)
		if !authErr.Kind.NeedsUserAuth() {
			t.Fatalf("error kind = %q, want needs-user-auth", authErr.Kind)
		}
		currentFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint: %v", err)
		}
		lastFP := clientBoundFingerprint(t, client)
		if lastFP == currentFP {
			t.Fatalf("transport stamped post-cross-issuer fingerprint %q onto old Issuer A connection", lastFP)
		}
	})

	t.Run("in-flight 403 insufficient_scope after cross-issuer sign-in does not stamp new issuer fingerprint", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()

		issuerA, scriptA := newTransportOAuthServer(t)
		issuerB, _ := newTransportOAuthServer(t)
		endpoint := issuerA.URL + "/mcp"
		transportScriptMetadata(scriptA, issuerA, endpoint, issuerA.URL)
		scriptA.handle("/mcp",
			transportChallengeResponse(issuerA.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			oauthScriptResponse{
				Status: http.StatusForbidden,
				Headers: map[string]string{
					"WWW-Authenticate": fmt.Sprintf(`Bearer resource_metadata=%q, error="insufficient_scope", scope="files:write"`, issuerA.URL+"/prm"),
				},
			},
		)

		recA := seedTransportToken(t, store, issuerA.URL, endpoint, "token-403-a", "refresh-403-a")
		recA.SignInID = "signin-403-a"
		recA.SignInGeneration = 1
		saveStoreTestToken(t, store, recA)

		auth := NewAuthenticator(store, issuerA.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		transportWarmUp(t, client, endpoint)

		// Sign in on Issuer B before the next request receives 403 on Issuer A.
		recB := seedTransportToken(t, store, issuerB.URL, endpoint, "token-403-b", "refresh-403-b")
		recB.SignInID = "signin-403-b"
		recB.SignInGeneration = 2
		saveStoreTestToken(t, store, recB)

		resp, callErr := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		requireAuthErrorKind(t, callErr, ErrKindInsufficientScope)
		currentFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint: %v", err)
		}
		lastFP := clientBoundFingerprint(t, client)
		if lastFP == currentFP {
			t.Fatalf("403 handler stamped post-cross-issuer fingerprint %q onto old Issuer A connection", lastFP)
		}
	})

	t.Run("warm rotation adoption after cross-issuer sign-in does not stamp new issuer fingerprint", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()

		issuerA, scriptA := newTransportOAuthServer(t)
		issuerB, _ := newTransportOAuthServer(t)
		endpoint := issuerA.URL + "/mcp"
		transportScriptMetadata(scriptA, issuerA, endpoint, issuerA.URL)
		scriptA.handle("/mcp",
			transportChallengeResponse(issuerA.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportOKResponse(),
		)

		recA := seedTransportToken(t, store, issuerA.URL, endpoint, "token-a-v1", "refresh-a-v1")
		recA.SignInID = "signin-rot-a"
		recA.SignInGeneration = 1
		future := transportTestNow.Add(time.Hour)
		recA.Expiry = &future
		saveStoreTestToken(t, store, recA)

		auth := NewAuthenticator(store, issuerA.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		transportWarmUp(t, client, endpoint)

		// Rotate Issuer A's token AND sign in on Issuer B.
		recA.AccessToken = "token-a-v2"
		saveStoreTestToken(t, store, recA)
		recB := seedTransportToken(t, store, issuerB.URL, endpoint, "token-b", "refresh-b")
		recB.SignInID = "signin-rot-b"
		recB.SignInGeneration = 2
		saveStoreTestToken(t, store, recB)
		fpWithB, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint: %v", err)
		}

		resp, err := client.Get(endpoint)
		if err != nil {
			t.Fatalf("warm rotated GET: %v", err)
		}
		if resp != nil {
			transportReadAllAndClose(t, resp)
		}
		if gotFP := clientBoundFingerprint(t, client); gotFP == fpWithB {
			t.Fatalf("warm rotation adoption stamped cross-issuer fingerprint %q onto Issuer A transport", fpWithB)
		}
	})
}

func TestAuthenticator_AnonymousSessionTeardownDELETENeverColdAttaches(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	cfg := transportTestConfig()
	oauthServer, script := newTransportOAuthServer(t)
	endpoint := oauthServer.URL + "/mcp"
	transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
	script.handle("/mcp",
		transportOKResponse(),
		transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
		transportOKResponse(),
	)

	client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
	initResp, err := client.Post(endpoint, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	if err != nil || initResp.StatusCode != http.StatusOK {
		t.Fatalf("anonymous initialize POST = (%v, %v), want 200 OK", initResp, err)
	}
	transportReadAllAndClose(t, initResp)

	// User signs in after the anonymous session was established.
	seedTransportToken(t, store, oauthServer.URL, endpoint, "post-login-bearer-token", "post-login-refresh")
	oauthServer.ResetRequests()

	delReq, err := http.NewRequest(http.MethodDelete, endpoint, nil)
	if err != nil {
		t.Fatalf("NewRequest DELETE: %v", err)
	}
	delResp, delErr := client.Do(delReq)
	if delResp != nil {
		closeResponse(delResp)
	}
	requireAuthErrorKind(t, delErr, ErrKindNeedsAuth)
	for _, req := range oauthServer.RequestsAt("/mcp") {
		if req.Header.Get("Authorization") != "" {
			t.Fatalf("teardown DELETE cold-attached Authorization %q on anonymous session", req.Header.Get("Authorization"))
		}
	}
}

func TestAuthenticator_AnonymousRequestRetriesAfterMidFlightBind(t *testing.T) {
	t.Parallel()

	t.Run("non-DELETE anonymous request still retries after mid-flight bind", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()
		script := newOAuthScript()
		server, held := newHeldScriptedOAuthServer(t, script, "/mcp", 1)
		endpoint := server.URL + "/mcp"
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, server.URL))
		script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadata(server.URL))
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
		)

		seedTransportToken(t, store, server.URL, endpoint, "bound-mid-flight-token", "bound-mid-flight-refresh")
		client := transportNewClient(t, store, server.Client, endpoint, cfg)

		type getResult struct {
			resp *http.Response
			err  error
		}
		getDone := make(chan getResult, 1)
		go func() {
			resp, err := client.Get(endpoint)
			getDone <- getResult{resp: resp, err: err}
		}()

		<-held.Held()
		postResp, postErr := client.Post(endpoint, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if postErr != nil || postResp.StatusCode != http.StatusOK {
			held.Release()
			t.Fatalf("sibling POST = (%v, %v), want 200 OK", postResp, postErr)
		}
		transportReadAllAndClose(t, postResp)
		held.Release()

		res := <-getDone
		if res.err != nil {
			t.Fatalf("anonymous GET after mid-flight bind: %v", res.err)
		}
		defer closeResponse(res.resp)
		if res.resp.StatusCode != http.StatusOK {
			t.Fatalf("GET status = %d, want 200 OK after handleColdAfterBind retry", res.resp.StatusCode)
		}
		mcpReqs := server.RequestsAt("/mcp")
		wantAuths := []string{"", "", "Bearer bound-mid-flight-token", "Bearer bound-mid-flight-token"}
		if len(mcpReqs) != len(wantAuths) {
			t.Fatalf("/mcp request count = %d, want %d", len(mcpReqs), len(wantAuths))
		}
		for i, want := range wantAuths {
			if got := mcpReqs[i].Header.Get("Authorization"); got != want {
				t.Fatalf("/mcp request %d Authorization = %q, want %q", i, got, want)
			}
		}
	})
}

func TestAuthenticator_LateCold401DoesNotResurrectClearedChallenge(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name              string
		seedBeforeCall    bool
		wantNeedsAuth     bool
		mutateUnderChLock func(t *testing.T, store *Store, issuer, endpoint string)
	}{
		{
			name:          "late cold 401 blocked on challenge lock does not resurrect challenge after concurrent login",
			wantNeedsAuth: true,
			mutateUnderChLock: func(t *testing.T, store *Store, issuer, endpoint string) {
				rec := seedTransportToken(t, store, issuer, endpoint, "new-login-token", "new-login-refresh")
				rec.SignInID = "signin-concurrent-login"
				rec.SignInGeneration = 1
				saveStoreTestToken(t, store, rec)
			},
		},
		{
			name:           "late cold 401 with usable token blocked on challenge lock does not resurrect after logout",
			seedBeforeCall: true,
			mutateUnderChLock: func(t *testing.T, store *Store, issuer, endpoint string) {
				tokLock, err := store.AcquireTokenLock(context.Background(), issuer, endpoint)
				if err != nil {
					t.Fatalf("AcquireTokenLock: %v", err)
				}
				_ = tokLock.Delete()
				tokLock.Unlock()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTransportTestEnv(t)
			env.script.handle("/mcp",
				transportChallengeResponse(env.server.URL+"/prm", "", "stale:challenge"),
				transportOKResponse(),
			)
			if tc.seedBeforeCall {
				seedTransportToken(t, env.store, env.server.URL, env.endpoint, "usable-before-logout", "refresh-before-logout")
			}

			waitingForLock := make(chan struct{})
			var waitOnce sync.Once
			env.store.onLockContention = func() { waitOnce.Do(func() { close(waitingForLock) }) }
			holder, err := env.store.AcquireChallengeLock(context.Background(), env.endpoint)
			if err != nil {
				t.Fatalf("AcquireChallengeLock: %v", err)
			}
			released := false
			t.Cleanup(func() {
				if !released {
					holder.Unlock()
				}
			})

			client := transportNewClient(t, env.store, env.server.Client, env.endpoint, env.cfg)
			errCh := make(chan error, 1)
			go func() {
				resp, callErr := client.Get(env.endpoint)
				if resp != nil {
					closeResponse(resp)
				}
				errCh <- callErr
			}()

			testwait.Receive(t, "the late cold 401 to reach ChallengeLock contention", waitingForLock)
			tc.mutateUnderChLock(t, env.store, env.server.URL, env.endpoint)
			if err := holder.Delete(); err != nil {
				t.Fatalf("holder.Delete: %v", err)
			}
			released = true
			holder.Unlock()

			callErr := <-errCh
			if tc.wantNeedsAuth {
				requireAuthErrorKind(t, callErr, ErrKindNeedsAuth)
			}
			if ch, found, loadErr := env.store.LoadChallenge(env.endpoint); loadErr != nil || found {
				t.Fatalf("late cold 401 resurrected challenge: ch=%+v found=%v err=%v", ch, found, loadErr)
			}
		})
	}

	t.Run("late cold 401 during empty-token logout does not resurrect deleted challenge", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()
		script := newOAuthScript()
		server, held := newHeldScriptedOAuthServer(t, script, "/.well-known/oauth-authorization-server", 1)
		endpoint := server.URL + "/mcp"
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, nil, server.URL))
		script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadata(server.URL))
		script.handle("/mcp", transportChallengeResponse(server.URL+"/prm", "", "stale:logout"))

		// Seed an existing challenge with no tokens on disk.
		if err := store.SaveChallenge(ChallengeRecord{
			Version:             recordVersion,
			Endpoint:            endpoint,
			ConfigFingerprint:   EndpointFingerprint(endpoint, &cfg),
			ResourceMetadataURL: server.URL + "/prm",
			Scopes:              []string{"before:logout"},
			ObservedAt:          transportTestNow,
		}); err != nil {
			t.Fatalf("SaveChallenge: %v", err)
		}

		client := transportNewClient(t, store, server.Client, endpoint, cfg)
		errCh := make(chan error, 1)
		go func() {
			resp, callErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			errCh <- callErr
		}()

		testwait.Receive(t, "the cold 401 to reach the AS metadata fetch", held.Held())

		// Logout clears the endpoint challenge while tokens directory stays empty.
		tokenMgr := NewTokenManager(store, ManagerOptions{HTTPClient: server.Client})
		if res, err := tokenMgr.Logout(context.Background(), endpoint); err != nil || !res.Removed {
			t.Fatalf("Logout = (%+v, %v), want Removed=true", res, err)
		}
		held.Release()

		callErr := <-errCh
		requireAuthErrorKind(t, callErr, ErrKindNeedsAuth)
		if ch, found, loadErr := store.LoadChallenge(endpoint); loadErr != nil || found {
			t.Fatalf("late cold 401 resurrected challenge cleared by logout: ch=%+v found=%v err=%v", ch, found, loadErr)
		}
	})
}

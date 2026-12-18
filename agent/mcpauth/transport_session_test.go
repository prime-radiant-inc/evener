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
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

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
		store := newTransportTestStore(t)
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
				store := newTransportTestStore(t)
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
				authErr := transportRequireAuthError(t, err, "non-loopback challenge")
				if authErr.Kind != ErrKindConfiguration {
					t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindConfiguration)
				}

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

	t.Run("late 403 from account A does not add pending or denied scopes to account B", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)

		requestHeld := make(chan struct{})
		release403 := make(chan struct{})
		var heldOnce sync.Once
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(release403) }) }
		t.Cleanup(release)

		var callNum int
		var mu sync.Mutex
		mcpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mcp" {
				http.NotFound(w, r)
				return
			}
			mu.Lock()
			callNum++
			n := callNum
			mu.Unlock()
			switch n {
			case 1:
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			case 2:
				w.WriteHeader(http.StatusOK)
			case 3:
				heldOnce.Do(func() { close(requestHeld) })
				<-release403
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "insufficient_scope", "files:write"))
				w.WriteHeader(http.StatusForbidden)
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		t.Cleanup(mcpSrv.Close)

		endpoint := mcpSrv.URL + "/mcp"
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		combinedClient := newMultiTLSClient(t, oauthServer.Client, mcpSrv)
		cfg := transportTestConfig()

		accountA := seedTransportToken(t, store, oauthServer.URL, endpoint, "token-account-a", "refresh-a")
		accountA.RequestedScopes = []string{"files:read", "files:write"}
		accountA.GrantedScopes = []string{"files:read"}
		accountA.SignInGeneration = 1
		saveStoreTestToken(t, store, accountA)

		auth := NewAuthenticator(store, combinedClient)
		client, err := auth.NewHTTPClient(combinedClient, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
		}
		transportReadAllAndClose(t, warm)

		// Clear pre-existing challenge so we also verify account A's late 403 does not write a challenge for B.
		if err := store.DeleteChallenge(endpoint); err != nil {
			t.Fatalf("DeleteChallenge: %v", err)
		}

		errCh := make(chan error, 1)
		go func() {
			resp, reqErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			errCh <- reqErr
		}()

		select {
		case <-requestHeld:
		case <-time.After(5 * time.Second):
			t.Fatal("in-flight request never reached server")
		}

		// Switch to account B on the same issuer (new sign-in generation, also requested files:write).
		accountB := accountA
		accountB.AccessToken = "token-account-b"
		accountB.RefreshToken = "refresh-b"
		accountB.SignInGeneration = 2
		accountB.PendingRequiredScopes = nil
		accountB.DeniedScopeSets = nil
		saveStoreTestToken(t, store, accountB)

		release()
		reqErr := <-errCh
		authErr := transportRequireAuthError(t, reqErr, "late 403 after account switch")
		if authErr.Kind != ErrKindInsufficientScope {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindInsufficientScope)
		}

		storedB, found, err := store.LoadToken(oauthServer.URL, endpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken(B) = (%+v, found=%v, err=%v)", storedB, found, err)
		}
		if storedB.AccessToken != "token-account-b" || storedB.SignInGeneration != 2 {
			t.Fatalf("stored account B mutated unexpectedly: %+v", storedB)
		}
		if len(storedB.PendingRequiredScopes) != 0 || len(storedB.DeniedScopeSets) != 0 {
			t.Fatalf("late 403 from account A contaminated account B: pending=%v denied=%v",
				storedB.PendingRequiredScopes, storedB.DeniedScopeSets)
		}
		if ch, found, err := store.LoadChallenge(endpoint); err != nil || found {
			t.Fatalf("late 403 from account A wrote stale challenge record: (%+v, found=%v, err=%v)", ch, found, err)
		}
	})

	t.Run("late 403 after logout does not resurrect challenge or token", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)

		requestHeld := make(chan struct{})
		release403 := make(chan struct{})
		var heldOnce sync.Once
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(release403) }) }
		t.Cleanup(release)

		var callNum int
		var mu sync.Mutex
		mcpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mcp" {
				http.NotFound(w, r)
				return
			}
			mu.Lock()
			callNum++
			n := callNum
			mu.Unlock()
			switch n {
			case 1:
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			case 2:
				w.WriteHeader(http.StatusOK)
			case 3:
				heldOnce.Do(func() { close(requestHeld) })
				<-release403
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "insufficient_scope", "files:write"))
				w.WriteHeader(http.StatusForbidden)
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		t.Cleanup(mcpSrv.Close)

		endpoint := mcpSrv.URL + "/mcp"
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		combinedClient := newMultiTLSClient(t, oauthServer.Client, mcpSrv)
		cfg := transportTestConfig()
		seedTransportToken(t, store, oauthServer.URL, endpoint, "token-logout-a", "refresh-logout-a")

		manager := NewTokenManager(store, ManagerOptions{HTTPClient: combinedClient})
		auth := NewAuthenticator(store, combinedClient)
		auth.Manager = manager
		client, err := auth.NewHTTPClient(combinedClient, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
		}
		transportReadAllAndClose(t, warm)

		errCh := make(chan error, 1)
		go func() {
			resp, reqErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			errCh <- reqErr
		}()

		select {
		case <-requestHeld:
		case <-time.After(5 * time.Second):
			t.Fatal("in-flight request never reached server")
		}

		if _, err := manager.LogoutWithConfig(context.Background(), endpoint, cfg); err != nil {
			t.Fatalf("LogoutWithConfig: %v", err)
		}
		release()
		reqErr := <-errCh
		authErr := transportRequireAuthError(t, reqErr, "late 403 after logout")
		if authErr.Kind != ErrKindInsufficientScope {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindInsufficientScope)
		}

		if tokens, err := store.ListTokens(endpoint); err != nil || len(tokens) != 0 {
			t.Fatalf("tokens after logout = (%+v, err=%v), want none", tokens, err)
		}
		if ch, found, err := store.LoadChallenge(endpoint); err != nil || found {
			t.Fatalf("late 403 after logout resurrected challenge: (%+v, found=%v, err=%v)", ch, found, err)
		}
	})
}

func TestAuthenticator_SameIssuerLogoutAndSignInLate401(t *testing.T) {
	t.Parallel()

	doRealLogin := func(t *testing.T, svc *Service, endpoint, issuer, code string) TokenRecord {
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

	t.Run("late 401 after same-issuer logout and new login does not replay under account B", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)

		requestHeld := make(chan struct{})
		release401 := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(release401) }) }
		t.Cleanup(release)

		var (
			mu         sync.Mutex
			callNum    int
			seenAuths  []string
			seenBodies []string
		)
		mcpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mcp" {
				http.NotFound(w, r)
				return
			}
			body := transportReadAllAndClose(t, &http.Response{Body: r.Body})
			mu.Lock()
			callNum++
			n := callNum
			seenAuths = append(seenAuths, r.Header.Get("Authorization"))
			seenBodies = append(seenBodies, body)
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
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		t.Cleanup(mcpSrv.Close)

		endpoint := mcpSrv.URL + "/mcp"
		cfg := transportTestConfig()
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
		script.handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata(oauthServer.URL, func(meta map[string]any) {
			meta["authorization_response_iss_parameter_supported"] = true
		}))
		script.handle("/token",
			oauthScriptResponse{JSON: flowTestTokenSuccess("account-a-token", "account-a-refresh", "files:read")},
			oauthScriptResponse{JSON: flowTestTokenSuccess("account-b-token", "account-b-refresh", "files:read")},
		)

		combinedClient := newMultiTLSClient(t, oauthServer.Client, mcpSrv)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		}}
		svc := NewService(store, combinedClient, resolver.Resolve)
		saveFlowTestChallenge(t, store, flowTestChallenge(endpoint, EndpointFingerprint(endpoint, &cfg), oauthServer.URL+"/prm", []string{"files:read"}, nil, time.Now()))

		recA := doRealLogin(t, svc, endpoint, oauthServer.URL, "code-account-a")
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
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
		}
		transportReadAllAndClose(t, warm)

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

		select {
		case <-requestHeld:
		case <-time.After(5 * time.Second):
			t.Fatal("account A in-flight request never reached server")
		}

		// Logout deletes the token record, so signing in as account B at the
		// SAME issuer starts again at SignInGeneration == 1.
		if _, err := manager.LogoutWithConfig(context.Background(), endpoint, cfg); err != nil {
			t.Fatalf("LogoutWithConfig: %v", err)
		}
		saveFlowTestChallenge(t, store, flowTestChallenge(endpoint, EndpointFingerprint(endpoint, &cfg), oauthServer.URL+"/prm", []string{"files:read"}, nil, time.Now()))
		recB := doRealLogin(t, svc, endpoint, oauthServer.URL, "code-account-b")
		if recB.SignInGeneration != 1 || recB.SignInID == "" || recB.SignInID == recA.SignInID || recB.AccessToken != "account-b-token" {
			t.Fatalf("account B record = %+v, want gen 1 account-b-token with distinct SignInID (A=%q)", recB, recA.SignInID)
		}
		oauthServer.ResetRequests()

		release()
		res := <-resCh
		authErr := transportRequireAuthError(t, res.err, "late 401 after same-issuer logout+login")
		if authErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("error kind = %q, want %q (status=%d)", authErr.Kind, ErrKindNeedsAuth, res.status)
		}

		mu.Lock()
		gotAuths := slices.Clone(seenAuths)
		gotBodies := slices.Clone(seenBodies)
		mu.Unlock()
		for i, authHeader := range gotAuths {
			if authHeader == "Bearer account-b-token" {
				t.Fatalf("account A request %d (%q) was replayed under account B's bearer token", i, gotBodies[i])
			}
		}
		if tokenReqs := transportRequestsForPath(oauthServer.Requests(), "/token"); len(tokenReqs) != 0 {
			t.Fatalf("/token requests = %d after late 401, want 0", len(tokenReqs))
		}
		storedB, found, err := store.LoadToken(oauthServer.URL, endpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken(B) = (%+v, found=%v, err=%v)", storedB, found, err)
		}
		if storedB.State != TokenStateOK || storedB.AccessToken != "account-b-token" {
			t.Fatalf("stored account B altered = %+v, want intact ok account-b-token", storedB)
		}
	})

	t.Run("cross-process refresh rotation within same sign-in still reuses newer token", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)

		requestHeld := make(chan struct{})
		release401 := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(release401) }) }
		t.Cleanup(release)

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
			seenAuths = append(seenAuths, r.Header.Get("Authorization"))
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
			default:
				if r.Header.Get("Authorization") != "Bearer account-a-rotated" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.WriteHeader(http.StatusOK)
			}
		}))
		t.Cleanup(mcpSrv.Close)

		endpoint := mcpSrv.URL + "/mcp"
		cfg := transportTestConfig()
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
		script.handleJSON("/.well-known/oauth-authorization-server", flowTestAuthMetadata(oauthServer.URL, func(meta map[string]any) {
			meta["authorization_response_iss_parameter_supported"] = true
		}))
		script.handle("/token",
			oauthScriptResponse{JSON: flowTestTokenSuccess("account-a-token", "account-a-refresh", "files:read")},
			oauthScriptResponse{JSON: flowTestTokenSuccess("account-a-rotated", "account-a-refresh-2", "files:read")},
		)

		combinedClient := newMultiTLSClient(t, oauthServer.Client, mcpSrv)
		resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		}}
		svc := NewService(store, combinedClient, resolver.Resolve)
		saveFlowTestChallenge(t, store, flowTestChallenge(endpoint, EndpointFingerprint(endpoint, &cfg), oauthServer.URL+"/prm", []string{"files:read"}, nil, time.Now()))
		recA := doRealLogin(t, svc, endpoint, oauthServer.URL, "code-account-a")
		if recA.SignInID == "" {
			t.Fatalf("account A record missing SignInID: %+v", recA)
		}

		auth := NewAuthenticator(store, combinedClient)
		client, err := auth.NewHTTPClient(combinedClient, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
		}
		transportReadAllAndClose(t, warm)

		type getResult struct {
			status int
			err    error
		}
		resCh := make(chan getResult, 1)
		go func() {
			resp, doErr := client.Get(endpoint)
			if resp != nil {
				status := resp.StatusCode
				closeResponse(resp)
				resCh <- getResult{status: status, err: doErr}
				return
			}
			resCh <- getResult{err: doErr}
		}()

		select {
		case <-requestHeld:
		case <-time.After(5 * time.Second):
			t.Fatal("in-flight request never reached server")
		}

		// Another process rotates Account A's token within the same sign-in.
		otherManager := NewTokenManager(store, ManagerOptions{HTTPClient: combinedClient})
		rotated, err := otherManager.Refresh(context.Background(), endpoint, oauthServer.URL, "account-a-token", cfg)
		if err != nil {
			t.Fatalf("other process Refresh: %v", err)
		}
		if rotated.AccessToken != "account-a-rotated" {
			t.Fatalf("rotated AccessToken = %q, want account-a-rotated", rotated.AccessToken)
		}
		if rotated.SignInID != recA.SignInID {
			t.Fatalf("rotated SignInID = %q, want preserved %q", rotated.SignInID, recA.SignInID)
		}
		oauthServer.ResetRequests()

		release()
		res := <-resCh
		if res.err != nil || res.status != http.StatusOK {
			t.Fatalf("in-flight request after same-sign-in rotation = (status=%d, err=%v), want 200 OK", res.status, res.err)
		}
		if tokenReqs := transportRequestsForPath(oauthServer.Requests(), "/token"); len(tokenReqs) != 0 {
			t.Fatalf("/token requests = %d, want 0 (reused rotated token)", len(tokenReqs))
		}
		mu.Lock()
		gotAuths := slices.Clone(seenAuths)
		mu.Unlock()
		if len(gotAuths) != 4 || gotAuths[3] != "Bearer account-a-rotated" {
			t.Fatalf("seen Authorizations = %v, want 4th request to reuse account-a-rotated", gotAuths)
		}
	})
}

func TestAuthenticator_Late401AndRotationGuards(t *testing.T) {
	t.Parallel()

	t.Run("late 401 refresh ErrKindNeedsAuth after logout does not resurrect challenge or stamp fingerprint", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)

		var callNum atomic.Int32
		mcpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mcp" {
				http.NotFound(w, r)
				return
			}
			switch callNum.Add(1) {
			case 1:
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			case 2:
				w.WriteHeader(http.StatusOK)
			default:
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "invalid_token", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			}
		}))
		t.Cleanup(mcpSrv.Close)

		endpoint := mcpSrv.URL + "/mcp"
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		combinedClient := newMultiTLSClient(t, oauthServer.Client, mcpSrv)
		cfg := transportTestConfig()
		recA := seedTransportToken(t, store, oauthServer.URL, endpoint, "token-a", "refresh-a")
		recA.SignInID = "signin-a"
		saveStoreTestToken(t, store, recA)

		var fpMu sync.Mutex
		var observedFPs []string
		auth := NewAuthenticator(store, combinedClient)
		client, err := auth.NewHTTPClient(combinedClient, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				observedFPs = append(observedFPs, fp)
				fpMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
		}
		transportReadAllAndClose(t, warm)

		// Hold the token lock so the 401 refresh enters refreshAndRetry with
		// matchedBefore=true, then delete A and the challenge before unlocking.
		holderLock, err := store.AcquireTokenLock(context.Background(), oauthServer.URL, endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		contended := make(chan struct{})
		var contendOnce sync.Once
		store.onLockContention = func() { contendOnce.Do(func() { close(contended) }) }

		errCh := make(chan error, 1)
		go func() {
			resp, reqErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			errCh <- reqErr
		}()

		<-contended
		if err := holderLock.Delete(); err != nil {
			holderLock.Unlock()
			t.Fatalf("holderLock.Delete: %v", err)
		}
		if err := store.DeleteChallenge(endpoint); err != nil {
			holderLock.Unlock()
			t.Fatalf("DeleteChallenge: %v", err)
		}
		postLogoutFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			holderLock.Unlock()
			t.Fatalf("CredentialFingerprint(post-logout): %v", err)
		}
		holderLock.Unlock()

		reqErr := <-errCh
		authErr := transportRequireAuthError(t, reqErr, "late 401 refresh after logout")
		if authErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindNeedsAuth)
		}
		if ch, found, chErr := store.LoadChallenge(endpoint); chErr != nil || found {
			t.Fatalf("late 401 after logout resurrected challenge: (%+v, found=%v, err=%v)", ch, found, chErr)
		}
		fpMu.Lock()
		lastFP := ""
		if len(observedFPs) > 0 {
			lastFP = observedFPs[len(observedFPs)-1]
		}
		fpMu.Unlock()
		if lastFP == postLogoutFP {
			t.Fatalf("late 401 after logout stamped post-logout fingerprint %q on A's transport", postLogoutFP)
		}
	})

	t.Run("late 401 refresh ErrKindNeedsAuth after same-issuer switch does not stamp B fingerprint or write challenge", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)

		var callNum atomic.Int32
		mcpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mcp" {
				http.NotFound(w, r)
				return
			}
			switch callNum.Add(1) {
			case 1:
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			case 2:
				w.WriteHeader(http.StatusOK)
			default:
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "invalid_token", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			}
		}))
		t.Cleanup(mcpSrv.Close)

		endpoint := mcpSrv.URL + "/mcp"
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		combinedClient := newMultiTLSClient(t, oauthServer.Client, mcpSrv)
		cfg := transportTestConfig()
		recA := seedTransportToken(t, store, oauthServer.URL, endpoint, "token-a", "refresh-a")
		recA.SignInID = "signin-a"
		saveStoreTestToken(t, store, recA)

		var fpMu sync.Mutex
		var observedFPs []string
		auth := NewAuthenticator(store, combinedClient)
		client, err := auth.NewHTTPClient(combinedClient, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				observedFPs = append(observedFPs, fp)
				fpMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
		}
		transportReadAllAndClose(t, warm)

		holderLock, err := store.AcquireTokenLock(context.Background(), oauthServer.URL, endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		contended := make(chan struct{})
		var contendOnce sync.Once
		store.onLockContention = func() { contendOnce.Do(func() { close(contended) }) }

		errCh := make(chan error, 1)
		go func() {
			resp, reqErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			errCh <- reqErr
		}()

		<-contended
		recB := recA
		recB.AccessToken = "token-b"
		recB.RefreshToken = "refresh-b"
		recB.SignInID = "signin-b"
		recB.SignInGeneration = 1
		if err := holderLock.Save(recB); err != nil {
			holderLock.Unlock()
			t.Fatalf("holderLock.Save(B): %v", err)
		}
		if err := store.DeleteChallenge(endpoint); err != nil {
			holderLock.Unlock()
			t.Fatalf("DeleteChallenge: %v", err)
		}
		fpB, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			holderLock.Unlock()
			t.Fatalf("CredentialFingerprint(B): %v", err)
		}
		holderLock.Unlock()

		reqErr := <-errCh
		authErr := transportRequireAuthError(t, reqErr, "late 401 refresh after switch")
		if authErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindNeedsAuth)
		}
		if ch, found, chErr := store.LoadChallenge(endpoint); chErr != nil || found {
			t.Fatalf("late 401 after switch wrote challenge over B: (%+v, found=%v, err=%v)", ch, found, chErr)
		}
		fpMu.Lock()
		lastFP := ""
		if len(observedFPs) > 0 {
			lastFP = observedFPs[len(observedFPs)-1]
		}
		fpMu.Unlock()
		if lastFP == fpB {
			t.Fatalf("late 401 after switch stamped B's fingerprint %q on A's transport", fpB)
		}
	})

	t.Run("same-sign-in cross-process rotation preserves 403 pending and denied scopes and challenge", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)

		requestHeld := make(chan struct{})
		release403 := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(release403) }) }
		t.Cleanup(release)

		var callNum atomic.Int32
		mcpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mcp" {
				http.NotFound(w, r)
				return
			}
			switch callNum.Add(1) {
			case 1:
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			case 2:
				w.WriteHeader(http.StatusOK)
			default:
				heldOnce.Do(func() { close(requestHeld) })
				<-release403
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "insufficient_scope", "files:write"))
				w.WriteHeader(http.StatusForbidden)
			}
		}))
		t.Cleanup(mcpSrv.Close)

		endpoint := mcpSrv.URL + "/mcp"
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		combinedClient := newMultiTLSClient(t, oauthServer.Client, mcpSrv)
		cfg := transportTestConfig()
		rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "token-v1", "refresh-v1")
		rec.SignInID = "signin-same"
		rec.SignInGeneration = 1
		rec.RequestedScopes = []string{"files:read", "files:write"}
		rec.GrantedScopes = []string{"files:read"}
		saveStoreTestToken(t, store, rec)

		var fpMu sync.Mutex
		var observedFPs []string
		auth := NewAuthenticator(store, combinedClient)
		client, err := auth.NewHTTPClient(combinedClient, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				observedFPs = append(observedFPs, fp)
				fpMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
		}
		transportReadAllAndClose(t, warm)

		errCh := make(chan error, 1)
		go func() {
			resp, reqErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			errCh <- reqErr
		}()
		<-requestHeld

		// Another process rotates token within the SAME sign-in before the 403 arrives.
		rotated := rec
		rotated.AccessToken = "token-v2"
		rotated.RefreshToken = "refresh-v2"
		saveStoreTestToken(t, store, rotated)
		release()

		reqErr := <-errCh
		authErr := transportRequireAuthError(t, reqErr, "403 after cross-process same-sign-in rotation")
		if authErr.Kind != ErrKindInsufficientScope {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindInsufficientScope)
		}

		stored, found, err := store.LoadToken(oauthServer.URL, endpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = (%+v, found=%v, err=%v)", stored, found, err)
		}
		if stored.AccessToken != "token-v2" || stored.RefreshToken != "refresh-v2" {
			t.Fatalf("rotated tokens lost: access=%q refresh=%q", stored.AccessToken, stored.RefreshToken)
		}
		if !slices.Equal(stored.PendingRequiredScopes, []string{"files:write"}) {
			t.Fatalf("PendingRequiredScopes = %v, want [files:write]", stored.PendingRequiredScopes)
		}
		if len(stored.DeniedScopeSets) != 1 || !slices.Equal(stored.DeniedScopeSets[0], []string{"files:write"}) {
			t.Fatalf("DeniedScopeSets = %v, want [[files:write]]", stored.DeniedScopeSets)
		}
		ch, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found || !slices.Equal(ch.RequiredScopes, []string{"files:write"}) {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want RequiredScopes=[files:write]", ch, found, err)
		}
		wantFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint: %v", err)
		}
		fpMu.Lock()
		lastFP := ""
		if len(observedFPs) > 0 {
			lastFP = observedFPs[len(observedFPs)-1]
		}
		fpMu.Unlock()
		if lastFP != wantFP {
			t.Fatalf("bound fingerprint = %q, want updated %q after same-sign-in rotation + 403", lastFP, wantFP)
		}
	})

	t.Run("same-sign-in cross-process rotation updates bound fingerprint and challenge on 401", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)

		var callNum atomic.Int32
		mcpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mcp" {
				http.NotFound(w, r)
				return
			}
			switch callNum.Add(1) {
			case 1:
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			case 2:
				w.WriteHeader(http.StatusOK)
			default:
				if r.Header.Get("Authorization") == "Bearer token-v2" {
					w.WriteHeader(http.StatusOK)
					return
				}
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "invalid_token", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			}
		}))
		t.Cleanup(mcpSrv.Close)

		endpoint := mcpSrv.URL + "/mcp"
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		combinedClient := newMultiTLSClient(t, oauthServer.Client, mcpSrv)
		cfg := transportTestConfig()
		rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "token-v1", "refresh-v1")
		rec.SignInID = "signin-rotate-fp"
		rec.SignInGeneration = 1
		saveStoreTestToken(t, store, rec)

		var fpMu sync.Mutex
		var observedFPs []string
		auth := NewAuthenticator(store, combinedClient)
		client, err := auth.NewHTTPClient(combinedClient, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				observedFPs = append(observedFPs, fp)
				fpMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
		}
		transportReadAllAndClose(t, warm)

		// Another process rotates T1 -> T2 within same sign-in.
		rotated := rec
		rotated.AccessToken = "token-v2"
		rotated.RefreshToken = "refresh-v2"
		saveStoreTestToken(t, store, rotated)
		wantFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint: %v", err)
		}

		resp, err := client.Get(endpoint)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET after cross-process rotation: resp=%v err=%v", resp, err)
		}
		transportReadAllAndClose(t, resp)

		fpMu.Lock()
		lastFP := ""
		if len(observedFPs) > 0 {
			lastFP = observedFPs[len(observedFPs)-1]
		}
		fpMu.Unlock()
		if lastFP != wantFP {
			t.Fatalf("bound fingerprint = %q, want updated %q after adopting rotated token", lastFP, wantFP)
		}
	})

	t.Run("non-replayable 401 after logout or switch does not resurrect challenge or stamp fingerprint", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)

		requestHeld := make(chan struct{})
		release401 := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(release401) }) }
		t.Cleanup(release)

		var callNum atomic.Int32
		mcpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mcp" {
				http.NotFound(w, r)
				return
			}
			switch callNum.Add(1) {
			case 1:
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			case 2:
				w.WriteHeader(http.StatusOK)
			default:
				_, _ = io.Copy(io.Discard, r.Body)
				heldOnce.Do(func() { close(requestHeld) })
				<-release401
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthServer.URL+"/prm", "invalid_token", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			}
		}))
		t.Cleanup(mcpSrv.Close)

		endpoint := mcpSrv.URL + "/mcp"
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		combinedClient := newMultiTLSClient(t, oauthServer.Client, mcpSrv)
		cfg := transportTestConfig()
		recA := seedTransportToken(t, store, oauthServer.URL, endpoint, "token-a", "refresh-a")
		recA.SignInID = "signin-nonreplay-a"
		saveStoreTestToken(t, store, recA)

		var fpMu sync.Mutex
		var observedFPs []string
		auth := NewAuthenticator(store, combinedClient)
		client, err := auth.NewHTTPClient(combinedClient, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				observedFPs = append(observedFPs, fp)
				fpMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
		}
		transportReadAllAndClose(t, warm)

		// Send a non-replayable body (> maxReplayRequestBodyBytes, no GetBody).
		oversized := bytes.Repeat([]byte("a"), maxReplayRequestBodyBytes+32)
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, io.NopCloser(bytes.NewReader(oversized)))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.GetBody = nil

		errCh := make(chan error, 1)
		go func() {
			resp, reqErr := client.Do(req)
			if resp != nil {
				closeResponse(resp)
			}
			errCh <- reqErr
		}()
		<-requestHeld

		// Switch to account B and clear challenge before the 401 arrives.
		recB := recA
		recB.AccessToken = "token-b"
		recB.SignInID = "signin-nonreplay-b"
		saveStoreTestToken(t, store, recB)
		if err := store.DeleteChallenge(endpoint); err != nil {
			t.Fatalf("DeleteChallenge: %v", err)
		}
		fpB, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint(B): %v", err)
		}
		release()

		reqErr := <-errCh
		authErr := transportRequireAuthError(t, reqErr, "non-replayable 401 after switch")
		if authErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindNeedsAuth)
		}
		if ch, found, chErr := store.LoadChallenge(endpoint); chErr != nil || found {
			t.Fatalf("non-replayable 401 after switch wrote challenge: (%+v, found=%v, err=%v)", ch, found, chErr)
		}
		fpMu.Lock()
		lastFP := ""
		if len(observedFPs) > 0 {
			lastFP = observedFPs[len(observedFPs)-1]
		}
		fpMu.Unlock()
		if lastFP == fpB {
			t.Fatalf("non-replayable 401 after switch stamped B's fingerprint %q", fpB)
		}
	})

	t.Run("abandoned refresh failing after logout does not resurrect challenge or stamp fingerprint", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		tokenStarted := make(chan struct{})
		releaseToken := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		unblockToken := func() { releaseOnce.Do(func() { close(releaseToken) }) }
		t.Cleanup(unblockToken)

		var oauthURL string
		var endpoint string
		oauthSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"resource":"`+endpoint+`","authorization_servers":["`+oauthURL+`"],"scopes_supported":["files:read"]}`)
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"issuer":"`+oauthURL+`","authorization_endpoint":"`+oauthURL+`/authorize","token_endpoint":"`+oauthURL+`/token","code_challenge_methods_supported":["S256"]}`)
			case "/token":
				_, _ = io.Copy(io.Discard, r.Body)
				startOnce.Do(func() { close(tokenStarted) })
				<-releaseToken
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(oauthSrv.Close)
		oauthURL = oauthSrv.URL

		var callNum atomic.Int32
		mcpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mcp" {
				http.NotFound(w, r)
				return
			}
			switch callNum.Add(1) {
			case 1:
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthURL+"/prm", "", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			case 2:
				w.WriteHeader(http.StatusOK)
			default:
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthURL+"/prm", "invalid_token", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			}
		}))
		t.Cleanup(mcpSrv.Close)

		endpoint = mcpSrv.URL + "/mcp"
		combinedClient := newMultiTLSClient(t, oauthSrv.Client(), mcpSrv)
		cfg := transportTestConfig()
		recA := seedTransportToken(t, store, oauthURL, endpoint, "token-a", "refresh-a")
		recA.SignInID = "signin-abandoned-a"
		saveStoreTestToken(t, store, recA)

		var fpMu sync.Mutex
		var observedFPs []string
		auth := NewAuthenticator(store, combinedClient)
		t.Cleanup(func() { _ = auth.WaitPendingRefreshes(context.Background()) })
		client, err := auth.NewHTTPClient(combinedClient, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				observedFPs = append(observedFPs, fp)
				fpMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
		}
		transportReadAllAndClose(t, warm)

		reqCtx, cancelReq := context.WithCancel(context.Background())
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		errCh := make(chan error, 1)
		go func() {
			resp, reqErr := client.Do(req)
			if resp != nil {
				closeResponse(resp)
			}
			errCh <- reqErr
		}()
		<-tokenStarted
		// Cancel the caller request while /token is dispatched so the refresh
		// enters the abandoned branch.
		cancelReq()
		<-errCh

		if err := store.DeleteChallenge(endpoint); err != nil {
			t.Fatalf("DeleteChallenge: %v", err)
		}
		unblockToken()
		if err := auth.WaitPendingRefreshes(context.Background()); err != nil {
			t.Fatalf("WaitPendingRefreshes: %v", err)
		}
		stored, found, loadErr := store.LoadToken(oauthURL, endpoint)
		if loadErr != nil || !found || stored.State != TokenStateReauthRequired {
			t.Fatalf("abandoned failed refresh token = (%+v, found=%v, err=%v), want reauth_required", stored, found, loadErr)
		}
	})
}

func TestAuthenticator_ColdAttachStoreChangeAndClientMismatch(t *testing.T) {
	t.Parallel()

	t.Run("cold challenge attach aborts without caching or sending stale token when store changes during discovery", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		var (
			mu        sync.Mutex
			seenAuths []string
			endpoint  string
			oauthURL  string
		)
		mcpSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mcp" {
				http.NotFound(w, r)
				return
			}
			mu.Lock()
			seenAuths = append(seenAuths, r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("WWW-Authenticate", transportChallengeHeader(oauthURL+"/prm", "", "files:read"))
			w.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(mcpSrv.Close)
		endpoint = mcpSrv.URL + "/mcp"

		var loggedOut sync.Once
		oauthSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"resource":"`+endpoint+`","authorization_servers":["`+oauthURL+`"],"scopes_supported":["files:read"]}`)
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"issuer":"`+oauthURL+`","authorization_endpoint":"`+oauthURL+`/authorize","token_endpoint":"`+oauthURL+`/token","code_challenge_methods_supported":["S256"]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(oauthSrv.Close)
		oauthURL = oauthSrv.URL

		combinedClient := newMultiTLSClient(t, oauthSrv.Client(), mcpSrv)
		cfg := transportTestConfig()
		rec := seedTransportToken(t, store, oauthURL, endpoint, "stale-logged-out-token", "refresh-1")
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
				lock, err := store.AcquireTokenLock(context.Background(), oauthURL, endpoint)
				if err == nil {
					_ = lock.Delete()
					lock.Unlock()
				}
			})
			return nil
		}

		auth := NewAuthenticator(store, combinedClient)
		client, err := auth.NewHTTPClient(combinedClient, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		resp, reqErr := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := transportRequireAuthError(t, reqErr, "cold attach after store change")
		if authErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindNeedsAuth)
		}
		mu.Lock()
		gotAuths := slices.Clone(seenAuths)
		mu.Unlock()
		for _, h := range gotAuths {
			if h != "" {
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
		store := newTransportTestStore(t)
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
		authErr := transportRequireAuthError(t, reqErr, "cold selection with mismatched client")
		if authErr.Issuer != issuerB || authErr.Kind != ErrKindReauthRequired {
			t.Fatalf("authErr = (issuer=%q, kind=%q), want compatible issuer %q with %q", authErr.Issuer, authErr.Kind, issuerB, ErrKindReauthRequired)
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
				store := newTransportTestStore(t)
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
				warm, err := client.Get(endpoint)
				if err != nil || warm.StatusCode != http.StatusOK {
					t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
				}
				transportReadAllAndClose(t, warm)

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
				authErr := transportRequireAuthError(t, reqErr, method+" after auth state change")
				if authErr.Kind != ErrKindNeedsAuth {
					t.Fatalf("%s error kind = %q, want %q", method, authErr.Kind, ErrKindNeedsAuth)
				}
				if reqs := transportRequestsForPath(oauthServer.Requests(), "/mcp"); len(reqs) != 0 {
					t.Fatalf("%s after %s still sent %d request(s) with Auth=%q, want 0", method, tc.name, len(reqs), reqs[0].Header.Get("Authorization"))
				}
			})
		}
	}
}

func TestStore_ChallengeLockSerializesConcurrentMergesAndErrPublished(t *testing.T) {
	t.Parallel()

	t.Run("concurrent recordChallenge merges preserve scopes from both writers under challenge lock", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		endpoint := "https://mcp.example.test/mcp"
		cfg := transportTestConfig()
		auth := NewAuthenticator(store, nil)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		rt := client.Transport.(*authenticatingTransport)

		holderLock, err := store.AcquireChallengeLock(context.Background(), endpoint)
		if err != nil {
			t.Fatalf("AcquireChallengeLock: %v", err)
		}
		if err := holderLock.Save(ChallengeRecord{
			Version:             recordVersion,
			Endpoint:            endpoint,
			ConfigFingerprint:   EndpointFingerprint(endpoint, &cfg),
			ResourceMetadataURL: "https://mcp.example.test/prm",
			Scopes:              []string{"files:read"},
			RequiredScopes:      []string{"scope:a"},
			ObservedAt:          transportTestNow,
		}); err != nil {
			holderLock.Unlock()
			t.Fatalf("holderLock.Save: %v", err)
		}

		contended := make(chan struct{})
		var contendOnce sync.Once
		store.onLockContention = func() { contendOnce.Do(func() { close(contended) }) }

		errCh := make(chan error, 1)
		go func() {
			ch := Challenge{Scheme: "bearer", Params: map[string]string{"scope": "scope:b"}}
			errCh <- rt.recordChallenge(context.Background(), ch, true, http.StatusForbidden, []string{"scope:b"}, challengeClearGen{}, nil)
		}()

		select {
		case <-contended:
		case <-time.After(2 * time.Second):
			holderLock.Unlock()
			t.Fatal("recordChallenge did not contend on per-endpoint challenge lock")
		}
		holderLock.Unlock()
		if err := <-errCh; err != nil {
			t.Fatalf("recordChallenge: %v", err)
		}
		got, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v)", got, found, err)
		}
		if got.ResourceMetadataURL != "https://mcp.example.test/prm" {
			t.Fatalf("ResourceMetadataURL = %q, want preserved", got.ResourceMetadataURL)
		}
		if !slices.Equal(got.Scopes, []string{"files:read"}) {
			t.Fatalf("Scopes = %v, want [files:read]", got.Scopes)
		}
		if !slices.Equal(got.RequiredScopes, []string{"scope:a", "scope:b"}) {
			t.Fatalf("RequiredScopes = %v, want [scope:a scope:b]", got.RequiredScopes)
		}
	})

	t.Run("recordChallenge treats fsatomic.ErrPublished as live", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		store.syncDir = func(string) error { return errors.New("injected dir sync failure") }
		endpoint := "https://mcp.example.test/mcp"
		cfg := transportTestConfig()
		auth := NewAuthenticator(store, nil)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		rt := client.Transport.(*authenticatingTransport)
		ch := Challenge{Scheme: "bearer", Params: map[string]string{"resource_metadata": "https://mcp.example.test/prm", "scope": "files:read"}}
		if err := rt.recordChallenge(context.Background(), ch, true, http.StatusUnauthorized, nil, challengeClearGen{}, nil); err != nil {
			t.Fatalf("recordChallenge failed on ErrPublished: %v", err)
		}
		got, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found || got.ResourceMetadataURL != "https://mcp.example.test/prm" {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want published challenge", got, found, err)
		}
	})
}

func TestAuthenticator_ClearedCredentialFencesAllMethods(t *testing.T) {
	t.Parallel()

	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		t.Run(method+" after clear never cold-attaches account B", func(t *testing.T) {
			t.Parallel()
			store := newTransportTestStore(t)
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

			var fpMu sync.Mutex
			var observedFPs []string
			auth := NewAuthenticator(store, oauthServer.Client)
			client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{
				OnCredentialFingerprint: func(fp string) {
					fpMu.Lock()
					observedFPs = append(observedFPs, fp)
					fpMu.Unlock()
				},
			})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			warm, err := client.Get(endpoint)
			if err != nil || warm.StatusCode != http.StatusOK {
				t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
			}
			transportReadAllAndClose(t, warm)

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
			firstAuthErr := transportRequireAuthError(t, firstErr, "first request after account switch")
			if firstAuthErr.Kind != ErrKindNeedsAuth {
				t.Fatalf("first error kind = %q, want %q", firstAuthErr.Kind, ErrKindNeedsAuth)
			}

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
			followAuthErr := transportRequireAuthError(t, followErr, method+" after credential clear")
			if followAuthErr.Kind != ErrKindNeedsAuth {
				t.Fatalf("%s error kind = %q, want %q", method, followAuthErr.Kind, ErrKindNeedsAuth)
			}
			if reqs := transportRequestsForPath(oauthServer.Requests(), "/mcp"); len(reqs) != 0 {
				t.Fatalf("%s after clear sent %d /mcp request(s) (auth=%q), want 0", method, len(reqs), reqs[0].Header.Get("Authorization"))
			}
			fpMu.Lock()
			gotFPs := slices.Clone(observedFPs)
			fpMu.Unlock()
			if slices.Contains(gotFPs, fpB) {
				t.Fatalf("%s after clear stamped Account B fingerprint %q onto Account A transport", method, fpB)
			}
		})
	}
}

func TestAuthenticator_SameSignInRotationAdoptedOnDeleteGetPost(t *testing.T) {
	t.Parallel()

	for _, method := range []string{http.MethodDelete, http.MethodGet, http.MethodPost} {
		t.Run(method+" adopts rotated unexpired same-sign-in token", func(t *testing.T) {
			t.Parallel()
			store := newTransportTestStore(t)
			oauthServer, script := newTransportOAuthServer(t)
			endpoint := oauthServer.URL + "/mcp"
			cfg := transportTestConfig()
			transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
			script.handle("/mcp",
				transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
				transportOKResponse(),
				transportOKResponse(),
			)

			rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "token-v1", "refresh-v1")
			rec.SignInID = "signin-adopt-1"
			rec.SignInGeneration = 1
			future := transportTestNow.Add(time.Hour)
			rec.Expiry = &future
			saveStoreTestToken(t, store, rec)

			var fpMu sync.Mutex
			var observedFPs []string
			auth := NewAuthenticator(store, oauthServer.Client)
			auth.Now = func() time.Time { return transportTestNow }
			client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{
				OnCredentialFingerprint: func(fp string) {
					fpMu.Lock()
					observedFPs = append(observedFPs, fp)
					fpMu.Unlock()
				},
			})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			warm, err := client.Get(endpoint)
			if err != nil || warm.StatusCode != http.StatusOK {
				t.Fatalf("warm-up GET: resp=%v err=%v", warm, err)
			}
			transportReadAllAndClose(t, warm)

			// Another process rotates T1 -> T2 within the same sign-in.
			rotated := rec
			rotated.AccessToken = "token-v2"
			rotated.RefreshToken = "refresh-v2"
			saveStoreTestToken(t, store, rotated)
			wantFP, err := store.CredentialFingerprint(endpoint)
			if err != nil {
				t.Fatalf("CredentialFingerprint: %v", err)
			}
			oauthServer.ResetRequests()

			var body io.Reader
			if method == http.MethodPost {
				body = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
			}
			req, err := http.NewRequestWithContext(context.Background(), method, endpoint, body)
			if err != nil {
				t.Fatalf("NewRequest(%s): %v", method, err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("%s after same-sign-in rotation failed: %v", method, err)
			}
			if resp.StatusCode != http.StatusOK {
				closeResponse(resp)
				t.Fatalf("%s status = %d, want 200", method, resp.StatusCode)
			}
			transportReadAllAndClose(t, resp)

			mcpReqs := transportRequestsForPath(oauthServer.Requests(), "/mcp")
			if len(mcpReqs) != 1 {
				t.Fatalf("%s /mcp requests = %d, want 1 (adopted rotated token before send)", method, len(mcpReqs))
			}
			if got := mcpReqs[0].Header.Get("Authorization"); got != "Bearer token-v2" {
				t.Fatalf("%s Authorization = %q, want %q", method, got, "Bearer token-v2")
			}
			fpMu.Lock()
			lastFP := ""
			if len(observedFPs) > 0 {
				lastFP = observedFPs[len(observedFPs)-1]
			}
			fpMu.Unlock()
			if lastFP != wantFP {
				t.Fatalf("bound fingerprint = %q, want rotated %q", lastFP, wantFP)
			}
		})
	}
}

func TestAuthenticator_ResolveColdSelectionDoesNotWaitOnSlowLaterIssuer(t *testing.T) {
	t.Parallel()

	t.Run("stops at earlier usable issuer without contacting slow later issuer", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		releaseSlow := make(chan struct{})
		var releaseOnce sync.Once
		t.Cleanup(func() { releaseOnce.Do(func() { close(releaseSlow) }) })
		var slowHits atomic.Int32

		var srvURL string
		var endpoint string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/mcp":
				if r.Header.Get("Authorization") == "Bearer token-issuer-a" {
					w.WriteHeader(http.StatusOK)
					return
				}
				w.Header().Set("WWW-Authenticate", transportChallengeHeader(srvURL+"/prm", "", "files:read"))
				w.WriteHeader(http.StatusUnauthorized)
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"resource":"`+endpoint+`","authorization_servers":["`+srvURL+`/issuer-a","`+srvURL+`/issuer-b"],"scopes_supported":["files:read"]}`)
			case "/.well-known/oauth-authorization-server/issuer-a":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"issuer":"`+srvURL+`/issuer-a","authorization_endpoint":"`+srvURL+`/issuer-a/authorize","token_endpoint":"`+srvURL+`/issuer-a/token","code_challenge_methods_supported":["S256"]}`)
			case "/.well-known/oauth-authorization-server/issuer-b":
				slowHits.Add(1)
				select {
				case <-releaseSlow:
				case <-r.Context().Done():
				}
				w.WriteHeader(http.StatusGatewayTimeout)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		seedTransportToken(t, store, srvURL+"/issuer-a", endpoint, "token-issuer-a", "refresh-a")
		auth := NewAuthenticator(store, srv.Client())
		client, err := auth.NewHTTPClient(srv.Client(), endpoint, transportTestConfig(), ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET with slow second issuer failed: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			closeResponse(resp)
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		transportReadAllAndClose(t, resp)
		if got := slowHits.Load(); got != 0 {
			t.Fatalf("slow later issuer metadata requests = %d, want 0", got)
		}
	})
}

func TestAuthenticator_ChallengeScopesValidatedAndBounded(t *testing.T) {
	t.Parallel()
	store := newTransportTestStore(t)
	oauthServer, script := newTransportOAuthServer(t)
	endpoint := oauthServer.URL + "/mcp"
	cfg := transportTestConfig()
	transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)

	overlong := strings.Repeat("s", maxErrorScopeLength+10)
	var scopeTokens []string
	scopeTokens = append(scopeTokens, `bad\slash`, overlong)
	for i := range maxErrorScopes + 10 {
		scopeTokens = append(scopeTokens, "scope:"+string(rune('a'+(i%26)))+string(rune('0'+(i/26))))
	}
	rawScope := strings.Join(scopeTokens, " ")
	script.handle("/mcp",
		oauthScriptResponse{
			Status: http.StatusUnauthorized,
			Headers: map[string]string{
				"WWW-Authenticate": `Bearer resource_metadata="` + oauthServer.URL + `/prm", scope="` + strings.ReplaceAll(rawScope, `\`, `\\`) + `"`,
			},
		},
	)

	auth := NewAuthenticator(store, oauthServer.Client)
	auth.Now = func() time.Time { return transportTestNow }
	client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	resp, err := client.Get(endpoint)
	if resp != nil {
		closeResponse(resp)
	}
	authErr := transportRequireAuthError(t, err, "bounded challenge scopes")
	if authErr.Kind != ErrKindNeedsAuth {
		t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindNeedsAuth)
	}
	if len(authErr.Scopes) != maxErrorScopes {
		t.Fatalf("AuthError.Scopes count = %d, want %d", len(authErr.Scopes), maxErrorScopes)
	}
	for _, sc := range authErr.Scopes {
		if !isValidScopeToken(sc) || len(sc) > maxErrorScopeLength {
			t.Fatalf("AuthError.Scopes contained invalid/overlong scope %q", sc)
		}
	}
	ch, found, loadErr := store.LoadChallenge(endpoint)
	if loadErr != nil || !found {
		t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v)", ch, found, loadErr)
	}
	if len(ch.Scopes) != maxErrorScopes {
		t.Fatalf("stored ChallengeRecord.Scopes count = %d, want %d", len(ch.Scopes), maxErrorScopes)
	}
	for _, sc := range ch.Scopes {
		if !isValidScopeToken(sc) || len(sc) > maxErrorScopeLength {
			t.Fatalf("stored ChallengeRecord.Scopes contained invalid/overlong scope %q", sc)
		}
	}

	// Merging additional scopes into an already-full challenge stays capped and valid.
	rt := client.Transport.(*authenticatingTransport)
	extra := Challenge{Scheme: "bearer", Params: map[string]string{"scope": "extra:one extra:two"}}
	if err := rt.recordChallenge(context.Background(), extra, true, http.StatusUnauthorized, nil, challengeClearGen{}, nil); err != nil {
		t.Fatalf("recordChallenge merge over cap: %v", err)
	}
	ch2, found, loadErr := store.LoadChallenge(endpoint)
	if loadErr != nil || !found {
		t.Fatalf("LoadChallenge after merge = (%+v, found=%v, err=%v)", ch2, found, loadErr)
	}
	if len(ch2.Scopes) > maxErrorScopes {
		t.Fatalf("merged ChallengeRecord.Scopes count = %d, want <= %d", len(ch2.Scopes), maxErrorScopes)
	}
}

func TestAuthenticator_InsufficientScopeTransientOrStorageErrorPreservesLiveCredential(t *testing.T) {
	t.Parallel()

	t.Run("lock wait timeout does not clear live credential for subsequent granted calls", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		cfg := transportTestConfig()
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		script.handle("/mcp",
			transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportForbiddenResponse(oauthServer.URL+"/prm", "insufficient_scope", "files:write"),
			transportOKResponse(),
		)
		rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "token-live", "refresh-live")
		rec.SignInID = "signin-live"
		saveStoreTestToken(t, store, rec)

		auth := NewAuthenticator(store, oauthServer.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET = (%v, %v)", warm, err)
		}
		transportReadAllAndClose(t, warm)

		heldLock, err := store.AcquireTokenLock(context.Background(), oauthServer.URL, endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		reqCtx, cancelReq := context.WithCancel(context.Background())
		defer cancelReq()
		store.onLockContention = func() { cancelReq() }

		req403, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			heldLock.Unlock()
			t.Fatalf("NewRequest: %v", err)
		}
		resp403, err403 := client.Do(req403)
		heldLock.Unlock()
		store.onLockContention = nil
		if resp403 != nil {
			closeResponse(resp403)
		}
		authErr := transportRequireAuthError(t, err403, "403 with lock contention")
		if authErr.Kind != ErrKindInsufficientScope || !slices.Equal(authErr.Scopes, []string{"files:write"}) {
			t.Fatalf("403 error = %+v, want insufficient_scope [files:write]", authErr)
		}

		oauthServer.ResetRequests()
		nextResp, nextErr := client.Get(endpoint)
		if nextErr != nil {
			t.Fatalf("granted call after transient 403 storage error failed: %v", nextErr)
		}
		defer closeResponse(nextResp)
		if nextResp.StatusCode != http.StatusOK {
			t.Fatalf("granted call status = %d, want 200", nextResp.StatusCode)
		}
		reqs := transportRequestsForPath(oauthServer.Requests(), "/mcp")
		if len(reqs) != 1 || reqs[0].Header.Get("Authorization") != "Bearer token-live" {
			t.Fatalf("granted call /mcp requests = %+v, want 1 with Bearer token-live", reqs)
		}
	})

	t.Run("storage error does not clear live credential for subsequent granted calls", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()
		var (
			srvURL    string
			endpoint  string
			tokenPath string
			mcpCalls  atomic.Int32
			lastAuth  atomic.Value
		)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read", "files:write"}, srvURL))
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(flowTestAuthMetadata(srvURL, func(meta map[string]any) {
					meta["authorization_endpoint"] = srvURL + "/authorize"
					meta["token_endpoint"] = srvURL + "/token"
				}))
			case "/mcp":
				lastAuth.Store(r.Header.Get("Authorization"))
				switch mcpCalls.Add(1) {
				case 1:
					w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srvURL+`/prm", scope="files:read"`)
					w.WriteHeader(http.StatusUnauthorized)
				case 2, 4:
					w.WriteHeader(http.StatusOK)
				case 3:
					// Inject a storage error specifically while handlePresentedInsufficientScope runs
					// (checked in Go via perm&0o077 regardless of euid).
					if err := os.Chmod(tokenPath, 0o644); err != nil {
						t.Errorf("Chmod(0644): %v", err)
					}
					w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srvURL+`/prm", error="insufficient_scope", scope="files:write"`)
					w.WriteHeader(http.StatusForbidden)
				default:
					w.WriteHeader(http.StatusInternalServerError)
				}
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"
		tokenPath = store.tokenPath(srvURL, endpoint)
		rec := seedTransportToken(t, store, srvURL, endpoint, "token-live-2", "refresh-live-2")
		rec.SignInID = "signin-live-2"
		saveStoreTestToken(t, store, rec)

		auth := NewAuthenticator(store, srv.Client())
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET = (%v, %v)", warm, err)
		}
		transportReadAllAndClose(t, warm)

		resp403, err403 := client.Get(endpoint)
		if resp403 != nil {
			closeResponse(resp403)
		}
		if err := os.Chmod(tokenPath, 0o600); err != nil {
			t.Fatalf("Chmod(0600): %v", err)
		}
		authErr := transportRequireAuthError(t, err403, "403 with storage failure")
		if authErr.Kind != ErrKindInsufficientScope || !slices.Equal(authErr.Scopes, []string{"files:write"}) {
			t.Fatalf("403 error = %+v, want insufficient_scope [files:write]", authErr)
		}

		nextResp, nextErr := client.Get(endpoint)
		if nextErr != nil {
			t.Fatalf("granted call after 403 storage error failed: %v", nextErr)
		}
		defer closeResponse(nextResp)
		if nextResp.StatusCode != http.StatusOK {
			t.Fatalf("granted call status = %d, want 200", nextResp.StatusCode)
		}
		if got, _ := lastAuth.Load().(string); got != "Bearer token-live-2" || mcpCalls.Load() != 4 {
			t.Fatalf("granted call lastAuth = %q calls = %d, want Bearer token-live-2 and 4 calls", got, mcpCalls.Load())
		}
	})
}

func TestAuthenticator_ColdSelectionExpiredNonRefreshable(t *testing.T) {
	t.Parallel()

	t.Run("multi-issuer skips expired non-refreshable and refreshes next advertised issuer", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		issuerA := oauthServer.URL + "/issuer-a"
		issuerB := oauthServer.URL + "/issuer-b"
		cfg := transportTestConfig()
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, issuerA, issuerB))
		script.handleJSON("/.well-known/oauth-authorization-server/issuer-a", flowTestAuthMetadata(issuerA, func(meta map[string]any) {
			meta["token_endpoint"] = issuerA + "/token"
			meta["authorization_response_iss_parameter_supported"] = true
		}))
		script.handleJSON("/.well-known/oauth-authorization-server/issuer-b", flowTestAuthMetadata(issuerB, func(meta map[string]any) {
			meta["token_endpoint"] = issuerB + "/token"
			meta["authorization_response_iss_parameter_supported"] = true
		}))
		script.handleJSON("/issuer-b/token", flowTestTokenSuccess("token-b-refreshed", "refresh-b-2", "files:read"))
		script.handle("/mcp",
			transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
			transportOKResponse(),
		)

		past := transportTestNow.Add(-time.Minute)
		recA := seedTransportToken(t, store, issuerA, endpoint, "token-a-expired", "")
		recA.TokenEndpoint = issuerA + "/token"
		recA.Expiry = &past
		recA.RefreshToken = ""
		saveStoreTestToken(t, store, recA)

		recB := seedTransportToken(t, store, issuerB, endpoint, "token-b-expired", "refresh-b-1")
		recB.TokenEndpoint = issuerB + "/token"
		recB.Expiry = &past
		saveStoreTestToken(t, store, recB)

		auth := NewAuthenticator(store, oauthServer.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		resp, err := client.Get(endpoint)
		if err != nil {
			t.Fatalf("cold GET with issuer-a expired non-refreshable and issuer-b refreshable: %v", err)
		}
		defer closeResponse(resp)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		mcpReqs := transportRequestsForPath(oauthServer.Requests(), "/mcp")
		if len(mcpReqs) != 2 || mcpReqs[1].Header.Get("Authorization") != "Bearer token-b-refreshed" {
			t.Fatalf("/mcp requests = %+v, want retry with Bearer token-b-refreshed", mcpReqs)
		}
		if gotA := transportRequestsForPath(oauthServer.Requests(), "/issuer-a/token"); len(gotA) != 0 {
			t.Fatalf("issuer-a token requests = %d, want 0", len(gotA))
		}
	})

	t.Run("non-replayable cold request with expired non-refreshable token reports reauth_required", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		issuer := oauthServer.URL
		cfg := transportTestConfig()
		transportScriptMetadata(script, oauthServer, endpoint, issuer)
		script.handle("/mcp", transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"))

		past := transportTestNow.Add(-time.Minute)
		rec := seedTransportToken(t, store, issuer, endpoint, "token-expired-norefresh", "")
		rec.Expiry = &past
		rec.RefreshToken = ""
		saveStoreTestToken(t, store, rec)

		auth := NewAuthenticator(store, oauthServer.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		oversized := io.NopCloser(bytes.NewReader(bytes.Repeat([]byte("a"), maxReplayRequestBodyBytes+1)))
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, oversized)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.GetBody = nil
		resp, err := client.Do(req)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := transportRequireAuthError(t, err, "non-replayable expired non-refreshable")
		if authErr.Kind != ErrKindReauthRequired {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindReauthRequired)
		}
		if authErr.Issuer != issuer {
			t.Fatalf("error issuer = %q, want %q", authErr.Issuer, issuer)
		}
	})
}

func TestAuthenticator_ColdNeedsAuthDoesNotStampConcurrentLoginFingerprint(t *testing.T) {
	t.Parallel()

	t.Run("cold 401 needs_auth does not stamp post-login fingerprint when sign-in lands during AS discovery", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()
		asDiscoveryStarted := make(chan struct{})
		allowASFinish := make(chan struct{})
		var startOnce sync.Once
		var srvURL, endpoint string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/mcp":
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srvURL+`/prm", scope="files:read"`)
				w.WriteHeader(http.StatusUnauthorized)
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
			case "/.well-known/oauth-authorization-server":
				startOnce.Do(func() { close(asDiscoveryStarted) })
				<-allowASFinish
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
			select {
			case <-allowASFinish:
			default:
				close(allowASFinish)
			}
			srv.Close()
		})
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		var fpMu sync.Mutex
		var observedFPs []string
		auth := NewAuthenticator(store, srv.Client())
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				observedFPs = append(observedFPs, fp)
				fpMu.Unlock()
			},
		})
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

		<-asDiscoveryStarted
		// Concurrent sign-in completes while cold 401 discovery is paused after ListTokens.
		rec := seedTransportToken(t, store, srvURL, endpoint, "token-post-login", "refresh-post-login")
		rec.SignInID = "signin-concurrent"
		saveStoreTestToken(t, store, rec)
		postLoginFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint(post-login): %v", err)
		}
		close(allowASFinish)

		getErr := <-errCh
		authErr := transportRequireAuthError(t, getErr, "cold 401 racing concurrent login")
		if authErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindNeedsAuth)
		}
		currentFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint(current): %v", err)
		}
		fpMu.Lock()
		gotFPs := slices.Clone(observedFPs)
		fpMu.Unlock()
		if slices.Contains(gotFPs, postLoginFP) || slices.Contains(gotFPs, currentFP) {
			t.Fatalf("stale cold 401 stamped post-login fingerprint: observed=%v postLogin=%q current=%q", gotFPs, postLoginFP, currentFP)
		}
	})

	t.Run("cold 403 insufficient_scope does not stamp post-login fingerprint when sign-in lands during request", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()
		mcp403Started := make(chan struct{})
		allow403Finish := make(chan struct{})
		var startOnce sync.Once
		var srvURL, endpoint string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/mcp" {
				startOnce.Do(func() { close(mcp403Started) })
				<-allow403Finish
				w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srvURL+`/prm", error="insufficient_scope", scope="files:write"`)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(func() {
			select {
			case <-allow403Finish:
			default:
				close(allow403Finish)
			}
			srv.Close()
		})
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		var fpMu sync.Mutex
		var observedFPs []string
		auth := NewAuthenticator(store, srv.Client())
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				observedFPs = append(observedFPs, fp)
				fpMu.Unlock()
			},
		})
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

		<-mcp403Started
		rec := seedTransportToken(t, store, srvURL, endpoint, "token-post-403-login", "refresh-post-403")
		rec.SignInID = "signin-concurrent-403"
		saveStoreTestToken(t, store, rec)
		postLoginFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint(post-login): %v", err)
		}
		close(allow403Finish)

		getErr := <-errCh
		authErr := transportRequireAuthError(t, getErr, "cold 403 racing concurrent login")
		if authErr.Kind != ErrKindInsufficientScope {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindInsufficientScope)
		}
		currentFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint(current): %v", err)
		}
		fpMu.Lock()
		gotFPs := slices.Clone(observedFPs)
		fpMu.Unlock()
		if slices.Contains(gotFPs, postLoginFP) || slices.Contains(gotFPs, currentFP) {
			t.Fatalf("stale cold 403 stamped post-login fingerprint: observed=%v postLogin=%q current=%q", gotFPs, postLoginFP, currentFP)
		}
	})
}

func TestAuthenticator_RacingCold401DoesNotCrossAccounts(t *testing.T) {
	t.Parallel()

	t.Run("concurrent cold 401 paused in discovery never overwrites bound Account A with Account B", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()

		var (
			srvURL       string
			endpoint     string
			prmCalls     atomic.Int32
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
				call := prmCalls.Add(1)
				if call == 2 {
					close(bothInPRM)
					<-allowReq2PRM
				} else {
					<-bothInPRM
				}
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

		var fpMu sync.Mutex
		var observedFPs []string
		auth := NewAuthenticator(store, srv.Client())
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				observedFPs = append(observedFPs, fp)
				fpMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}

		type callResult struct {
			status int
			err    error
		}
		results := make(chan callResult, 2)
		runCall := func() {
			resp, callErr := client.Get(endpoint)
			status := 0
			if resp != nil {
				status = resp.StatusCode
				closeResponse(resp)
			}
			results <- callResult{status: status, err: callErr}
		}
		go runCall()
		go runCall()

		// Both cold requests entered PRM discovery; request 1 binds Account A
		// and succeeds while request 2 remains paused in /prm.
		first := <-results
		if first.err != nil || first.status != http.StatusOK {
			t.Fatalf("first cold call = (%d, %v), want (200, nil)", first.status, first.err)
		}

		// Switch the store from Account A to Account B before releasing request 2.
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
		close(allowReq2PRM)

		second := <-results
		secondAuthErr := transportRequireAuthError(t, second.err, "second racing cold call after Account B switch")
		if secondAuthErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("second cold call error kind = %q, want %q", secondAuthErr.Kind, ErrKindNeedsAuth)
		}
		authMu.Lock()
		gotAuth := slices.Clone(seenAuth)
		authMu.Unlock()
		if slices.Contains(gotAuth, "Bearer token-account-b") {
			t.Fatalf("transport crossed accounts and sent Account B token on Account A session: %v", gotAuth)
		}
		if !slices.Equal(gotAuth, []string{"Bearer token-account-a"}) {
			t.Fatalf("seen Authorization headers = %v, want [Bearer token-account-a]", gotAuth)
		}
		fpMu.Lock()
		gotFPs := slices.Clone(observedFPs)
		fpMu.Unlock()
		if slices.Contains(gotFPs, fpB) {
			t.Fatalf("racing cold call stamped Account B fingerprint %q onto Account A transport", fpB)
		}

		// Follow-up request on the fenced transport must also refuse without sending Account B.
		followResp, followErr := client.Get(endpoint)
		if followResp != nil {
			closeResponse(followResp)
		}
		followAuthErr := transportRequireAuthError(t, followErr, "follow-up after account conflict")
		if followAuthErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("follow-up error kind = %q, want %q", followAuthErr.Kind, ErrKindNeedsAuth)
		}
		authMu.Lock()
		gotAuthAfter := slices.Clone(seenAuth)
		authMu.Unlock()
		if slices.Contains(gotAuthAfter, "Bearer token-account-b") {
			t.Fatalf("follow-up sent Account B token on Account A session: %v", gotAuthAfter)
		}
	})

	t.Run("racing cold 401 with expired Account B does not refresh or bind Account B on Account A transport", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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
				_ = json.NewEncoder(w).Encode(flowTestAuthMetadata(srvURL, func(meta map[string]any) {
					meta["authorization_endpoint"] = srvURL + "/authorize"
					meta["token_endpoint"] = srvURL + "/token"
				}))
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
		runCall := func() {
			resp, callErr := client.Get(endpoint)
			status := 0
			if resp != nil {
				status = resp.StatusCode
				closeResponse(resp)
			}
			results <- callResult{status: status, err: callErr}
		}
		go runCall()
		go runCall()

		first := <-results
		if first.err != nil || first.status != http.StatusOK {
			t.Fatalf("first cold call = (%d, %v), want (200, nil)", first.status, first.err)
		}

		past := transportTestNow.Add(-time.Minute)
		recB := recA
		recB.AccessToken = "token-account-b-expired"
		recB.RefreshToken = "refresh-b"
		recB.SignInID = "signin-account-b"
		recB.SignInGeneration = 2
		recB.Expiry = &past
		saveStoreTestToken(t, store, recB)
		close(allowReq2PRM)

		second := <-results
		secondAuthErr := transportRequireAuthError(t, second.err, "second racing cold call with expired Account B")
		if secondAuthErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("second cold call error kind = %q, want %q", secondAuthErr.Kind, ErrKindNeedsAuth)
		}
		if tokenCalls.Load() != 0 {
			t.Fatalf("/token refresh calls for Account B = %d, want 0", tokenCalls.Load())
		}
		authMu.Lock()
		gotAuth := slices.Clone(seenAuth)
		authMu.Unlock()
		if !slices.Equal(gotAuth, []string{"Bearer token-account-a"}) {
			t.Fatalf("seen Authorization headers = %v, want [Bearer token-account-a]", gotAuth)
		}
	})

	t.Run("cold 401 returning after sibling bound Account A refuses Account B", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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

		secondAuthErr := transportRequireAuthError(t, <-results, "late cold 401 after bind and account switch")
		if secondAuthErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("second error kind = %q, want %q", secondAuthErr.Kind, ErrKindNeedsAuth)
		}
		authMu.Lock()
		gotAuth := slices.Clone(seenAuth)
		authMu.Unlock()
		if !slices.Equal(gotAuth, []string{"Bearer token-account-a"}) {
			t.Fatalf("seen Authorization headers = %v, want [Bearer token-account-a]", gotAuth)
		}
	})

	t.Run("concurrent cold 401 requests under the same account both succeed", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		script.handle("/mcp",
			transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
			transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportOKResponse(),
		)
		recA := seedTransportToken(t, store, oauthServer.URL, endpoint, "token-same-a", "refresh-same-a")
		recA.SignInID = "signin-same-a"
		recA.SignInGeneration = 1
		saveStoreTestToken(t, store, recA)

		auth := NewAuthenticator(store, oauthServer.Client)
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
	})
}

func TestAuthenticator_CrossIssuerSignInDuringInFlightDoesNotStampNewFingerprint(t *testing.T) {
	t.Parallel()

	t.Run("in-flight 401 refresh failure after cross-issuer sign-in keeps pre-switch fingerprint", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()

		var issuerAURL, issuerBURL string
		issuerA := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":                           issuerAURL,
					"authorization_endpoint":           issuerAURL + "/authorize",
					"token_endpoint":                   issuerAURL + "/token",
					"code_challenge_methods_supported": []string{"S256"},
				})
			case "/token":
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(issuerA.Close)
		issuerAURL = issuerA.URL
		issuerB := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           issuerBURL,
				"authorization_endpoint":           issuerBURL + "/authorize",
				"token_endpoint":                   issuerBURL + "/token",
				"code_challenge_methods_supported": []string{"S256"},
			})
		}))
		t.Cleanup(issuerB.Close)
		issuerBURL = issuerB.URL

		callHeld := make(chan struct{})
		releaseCall := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(releaseCall) }) }
		t.Cleanup(unblock)

		var (
			srvURL   string
			endpoint string
			callNum  atomic.Int32
		)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              endpoint,
					"authorization_servers": []string{issuerBURL, issuerAURL},
					"scopes_supported":      []string{"files:read"},
				})
			case "/mcp":
				if callNum.Add(1) == 1 {
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, srvURL+"/prm"))
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if r.Header.Get("Authorization") == "Bearer token-a" && callNum.Load() == 2 {
					w.WriteHeader(http.StatusOK)
					return
				}
				heldOnce.Do(func() { close(callHeld) })
				<-releaseCall
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, srvURL+"/prm"))
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		recA := seedTransportToken(t, store, issuerAURL, endpoint, "token-a", "refresh-a")
		recA.SignInID = "signin-issuer-a"
		recA.SignInGeneration = 1
		saveStoreTestToken(t, store, recA)

		tlsClient := newMultiTLSClient(t, srv.Client(), issuerA, issuerB)
		var fpMu sync.Mutex
		var observedFPs []string
		auth := NewAuthenticator(store, tlsClient)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				observedFPs = append(observedFPs, fp)
				fpMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}

		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET: resp=%v err=%v", warm, err)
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
		<-callHeld

		// Sign in on Issuer B while Issuer A's request is in flight.
		recB := seedTransportToken(t, store, issuerBURL, endpoint, "token-b", "refresh-b")
		recB.SignInID = "signin-issuer-b"
		recB.SignInGeneration = 2
		saveStoreTestToken(t, store, recB)
		unblock()

		callErr := <-errCh
		authErr := transportRequireAuthError(t, callErr, "in-flight 401 after cross-issuer sign-in")
		if !authErr.Kind.NeedsUserAuth() {
			t.Fatalf("error kind = %q, want needs-user-auth", authErr.Kind)
		}
		currentFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint: %v", err)
		}
		fpMu.Lock()
		lastFP := ""
		if len(observedFPs) > 0 {
			lastFP = observedFPs[len(observedFPs)-1]
		}
		fpMu.Unlock()
		if lastFP == currentFP {
			t.Fatalf("transport stamped post-cross-issuer fingerprint %q onto old Issuer A connection", lastFP)
		}
	})

	t.Run("in-flight 403 insufficient_scope after cross-issuer sign-in does not stamp new issuer fingerprint", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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

		var fpMu sync.Mutex
		var observedFPs []string
		auth := NewAuthenticator(store, issuerA.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				observedFPs = append(observedFPs, fp)
				fpMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET: resp=%v err=%v", warm, err)
		}
		transportReadAllAndClose(t, warm)

		// Sign in on Issuer B before the next request receives 403 on Issuer A.
		recB := seedTransportToken(t, store, issuerB.URL, endpoint, "token-403-b", "refresh-403-b")
		recB.SignInID = "signin-403-b"
		recB.SignInGeneration = 2
		saveStoreTestToken(t, store, recB)

		resp, callErr := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := transportRequireAuthError(t, callErr, "403 after cross-issuer sign-in")
		if authErr.Kind != ErrKindInsufficientScope {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindInsufficientScope)
		}
		currentFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint: %v", err)
		}
		fpMu.Lock()
		lastFP := ""
		if len(observedFPs) > 0 {
			lastFP = observedFPs[len(observedFPs)-1]
		}
		fpMu.Unlock()
		if lastFP == currentFP {
			t.Fatalf("403 handler stamped post-cross-issuer fingerprint %q onto old Issuer A connection", lastFP)
		}
	})

	t.Run("warm rotation adoption after cross-issuer sign-in does not stamp new issuer fingerprint", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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

		var fpMu sync.Mutex
		var observedFPs []string
		auth := NewAuthenticator(store, issuerA.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				observedFPs = append(observedFPs, fp)
				fpMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET: resp=%v err=%v", warm, err)
		}
		transportReadAllAndClose(t, warm)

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
		fpMu.Lock()
		gotFPs := slices.Clone(observedFPs)
		fpMu.Unlock()
		if slices.Contains(gotFPs, fpWithB) {
			t.Fatalf("warm rotation adoption stamped cross-issuer fingerprint %q onto Issuer A transport", fpWithB)
		}
	})
}

func TestAuthenticator_AnonymousSessionTeardownDELETENeverColdAttaches(t *testing.T) {
	t.Parallel()
	store := newTransportTestStore(t)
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
	authErr := transportRequireAuthError(t, delErr, "anonymous teardown DELETE 401")
	if authErr.Kind != ErrKindNeedsAuth {
		t.Fatalf("DELETE error kind = %q, want %q", authErr.Kind, ErrKindNeedsAuth)
	}
	for _, req := range transportRequestsForPath(oauthServer.Requests(), "/mcp") {
		if req.Header.Get("Authorization") != "" {
			t.Fatalf("teardown DELETE cold-attached Authorization %q on anonymous session", req.Header.Get("Authorization"))
		}
	}
}

func TestAuthenticator_FencedTeardownDELETE401AfterMidFlightBind(t *testing.T) {
	t.Parallel()

	t.Run("fenced anonymous DELETE does not retry with mid-flight bound credential", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()

		var (
			mu          sync.Mutex
			deleteAuths []string
		)
		deleteStarted := make(chan struct{})
		releaseDelete := make(chan struct{})
		var startOnce sync.Once
		var srvURL, endpoint string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              endpoint,
					"authorization_servers": []string{srvURL},
					"scopes_supported":      []string{"files:read"},
				})
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":                           srvURL,
					"authorization_endpoint":           srvURL + "/authorize",
					"token_endpoint":                   srvURL + "/token",
					"code_challenge_methods_supported": []string{"S256"},
				})
			case "/mcp":
				if r.Method == http.MethodDelete {
					auth := r.Header.Get("Authorization")
					mu.Lock()
					deleteAuths = append(deleteAuths, auth)
					mu.Unlock()
					if auth == "" {
						startOnce.Do(func() { close(deleteStarted) })
						select {
						case <-releaseDelete:
						case <-r.Context().Done():
							return
						}
						w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, srvURL+"/prm"))
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					w.WriteHeader(http.StatusOK)
					return
				}
				if r.Header.Get("Authorization") != "Bearer bound-mid-flight-token" {
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, srvURL+"/prm"))
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		seedTransportToken(t, store, srvURL, endpoint, "bound-mid-flight-token", "bound-mid-flight-refresh")
		client := transportNewClient(t, store, srv.Client(), endpoint, cfg)

		type deleteResult struct {
			resp *http.Response
			err  error
		}
		delDone := make(chan deleteResult, 1)
		go func() {
			req, err := http.NewRequest(http.MethodDelete, endpoint, nil)
			if err != nil {
				delDone <- deleteResult{err: err}
				return
			}
			resp, err := client.Do(req)
			delDone <- deleteResult{resp: resp, err: err}
		}()

		<-deleteStarted
		// Sibling POST binds the stored credential onto this transport while DELETE is in flight.
		postResp, postErr := client.Post(endpoint, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if postErr != nil || postResp.StatusCode != http.StatusOK {
			close(releaseDelete)
			t.Fatalf("sibling POST = (%v, %v), want 200 OK after binding credential", postResp, postErr)
		}
		transportReadAllAndClose(t, postResp)

		// Fence teardown before the anonymous DELETE receives its 401.
		FenceClientTeardown(client)
		close(releaseDelete)

		res := <-delDone
		if res.resp != nil {
			closeResponse(res.resp)
		}
		authErr := transportRequireAuthError(t, res.err, "fenced teardown DELETE 401 after mid-flight bind")
		if authErr.Kind != ErrKindNeedsAuth || authErr.Resource != endpoint {
			t.Fatalf("DELETE error = %+v, want kind=%q resource=%q", authErr, ErrKindNeedsAuth, endpoint)
		}
		mu.Lock()
		gotDeleteAuths := slices.Clone(deleteAuths)
		mu.Unlock()
		if !slices.Equal(gotDeleteAuths, []string{""}) {
			t.Fatalf("DELETE Authorization headers = %q, want single anonymous attempt without retry", gotDeleteAuths)
		}
	})

	t.Run("non-DELETE anonymous request still retries after mid-flight bind", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()

		getStarted := make(chan struct{})
		releaseGet := make(chan struct{})
		var startOnce sync.Once
		var srvURL, endpoint string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              endpoint,
					"authorization_servers": []string{srvURL},
					"scopes_supported":      []string{"files:read"},
				})
			case "/.well-known/oauth-authorization-server":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":                           srvURL,
					"authorization_endpoint":           srvURL + "/authorize",
					"token_endpoint":                   srvURL + "/token",
					"code_challenge_methods_supported": []string{"S256"},
				})
			case "/mcp":
				if r.Method == http.MethodGet && r.Header.Get("Authorization") == "" {
					startOnce.Do(func() { close(getStarted) })
					select {
					case <-releaseGet:
					case <-r.Context().Done():
						return
					}
				}
				if r.Header.Get("Authorization") != "Bearer bound-mid-flight-token" {
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, srvURL+"/prm"))
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		seedTransportToken(t, store, srvURL, endpoint, "bound-mid-flight-token", "bound-mid-flight-refresh")
		client := transportNewClient(t, store, srv.Client(), endpoint, cfg)

		type getResult struct {
			resp *http.Response
			err  error
		}
		getDone := make(chan getResult, 1)
		go func() {
			resp, err := client.Get(endpoint)
			getDone <- getResult{resp: resp, err: err}
		}()

		<-getStarted
		postResp, postErr := client.Post(endpoint, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if postErr != nil || postResp.StatusCode != http.StatusOK {
			close(releaseGet)
			t.Fatalf("sibling POST = (%v, %v), want 200 OK", postResp, postErr)
		}
		transportReadAllAndClose(t, postResp)
		close(releaseGet)

		res := <-getDone
		if res.err != nil {
			t.Fatalf("anonymous GET after mid-flight bind: %v", res.err)
		}
		defer closeResponse(res.resp)
		if res.resp.StatusCode != http.StatusOK {
			t.Fatalf("GET status = %d, want 200 OK after handleColdAfterBind retry", res.resp.StatusCode)
		}
	})
}

func TestAuthenticator_ChallengeRecordSanitizesResourceMetadataURL(t *testing.T) {
	t.Parallel()

	t.Run("invalid http or malformed resource_metadata does not overwrite valid stored URL", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			status     int
			badMetaURL string
			scope      string
		}{
			{name: "401 insecure http url", status: http.StatusUnauthorized, badMetaURL: "http://evil.example.test/prm", scope: "files:write"},
			{name: "401 malformed url", status: http.StatusUnauthorized, badMetaURL: "://bad-url", scope: "files:write"},
			{name: "403 insecure http url", status: http.StatusForbidden, badMetaURL: "http://evil.example.test/prm", scope: "files:admin"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				store := newTransportTestStore(t)
				cfg := transportTestConfig()
				server, script := newTransportOAuthServer(t)
				endpoint := server.URL + "/mcp"
				validMetaURL := server.URL + "/custom-prm"
				transportScriptMetadata(script, server, endpoint, server.URL)
				script.handleJSON("/custom-prm", map[string]any{
					"resource":              endpoint,
					"authorization_servers": []string{server.URL},
					"scopes_supported":      []string{"files:read", "files:write", "files:admin"},
				})
				// Cold connect succeeds with stored token, then second call receives a presented-token challenge with bad resource_metadata.
				badChallengeHeader := fmt.Sprintf(`Bearer resource_metadata=%q, scope=%q`, tc.badMetaURL, tc.scope)
				if tc.status == http.StatusForbidden {
					badChallengeHeader = fmt.Sprintf(`Bearer error="insufficient_scope", resource_metadata=%q, scope=%q`, tc.badMetaURL, tc.scope)
				}
				script.handle("/mcp",
					transportChallengeResponse(validMetaURL, "", "files:read"),
					transportOKResponse(),
					oauthScriptResponse{
						Status: tc.status,
						Headers: map[string]string{
							"WWW-Authenticate": badChallengeHeader,
						},
					},
				)
				script.handle("/token", oauthScriptResponse{
					Status: http.StatusBadRequest,
					JSON:   map[string]any{"error": "invalid_grant"},
				})

				seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)
				client := transportNewClient(t, store, server.Client, endpoint, cfg)

				firstResp, err := client.Get(endpoint)
				if err != nil || firstResp.StatusCode != http.StatusOK {
					t.Fatalf("first GET = (%v, %v), want 200 OK", firstResp, err)
				}
				transportReadAllAndClose(t, firstResp)

				secondResp, secondErr := client.Get(endpoint)
				if secondResp != nil {
					closeResponse(secondResp)
				}
				transportRequireAuthError(t, secondErr, "second GET with invalid resource_metadata")

				stored, found, loadErr := store.LoadChallenge(endpoint)
				if loadErr != nil || !found {
					t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want preserved challenge", stored, found, loadErr)
				}
				if stored.ResourceMetadataURL != validMetaURL {
					t.Fatalf("stored ResourceMetadataURL = %q, want preserved %q", stored.ResourceMetadataURL, validMetaURL)
				}
			})
		}
	})

	t.Run("oversized resource_metadata does not create an unreadable store", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		transportScriptMetadata(script, server, endpoint, server.URL)
		oversizedURL := "https://oversized.example.test/" + strings.Repeat("a", maxRecordFileBytes)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			oauthScriptResponse{
				Status: http.StatusForbidden,
				Headers: map[string]string{
					"WWW-Authenticate": fmt.Sprintf(`Bearer error="insufficient_scope", resource_metadata=%q, scope="files:admin"`, oversizedURL),
				},
			},
		)

		seedTransportToken(t, store, server.URL, endpoint, transportTestAccessToken, transportTestRefreshToken)
		client := transportNewClient(t, store, server.Client, endpoint, cfg)

		firstResp, err := client.Get(endpoint)
		if err != nil || firstResp.StatusCode != http.StatusOK {
			t.Fatalf("first GET = (%v, %v), want 200 OK", firstResp, err)
		}
		transportReadAllAndClose(t, firstResp)

		secondResp, secondErr := client.Get(endpoint)
		if secondResp != nil {
			closeResponse(secondResp)
		}
		requireAuthErrorKind(t, secondErr, ErrKindInsufficientScope)

		stored, found, loadErr := store.LoadChallenge(endpoint)
		if loadErr != nil || !found {
			t.Fatalf("LoadChallenge after oversized resource_metadata = (%+v, found=%v, err=%v), want readable challenge", stored, found, loadErr)
		}
		if stored.ResourceMetadataURL != server.URL+"/prm" {
			t.Fatalf("stored ResourceMetadataURL = %q (len=%d), want preserved %q", stored.ResourceMetadataURL, len(stored.ResourceMetadataURL), server.URL+"/prm")
		}
		if _, fpErr := store.CredentialFingerprint(endpoint); fpErr != nil {
			t.Fatalf("CredentialFingerprint after oversized resource_metadata: %v", fpErr)
		}
	})
}

func TestAuthenticator_StoredTokenIssuerTransientMetadataFailure(t *testing.T) {
	t.Parallel()

	t.Run("usable stored token issuer transient AS metadata returns transient not other issuer needs_auth", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()

		issuerA := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(issuerA.Close)

		var issuerBURL string
		issuerB := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           issuerBURL,
				"authorization_endpoint":           issuerBURL + "/authorize",
				"token_endpoint":                   issuerBURL + "/token",
				"code_challenge_methods_supported": []string{"S256"},
			})
		}))
		t.Cleanup(issuerB.Close)
		issuerBURL = issuerB.URL

		var srvURL, endpoint string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              endpoint,
					"authorization_servers": []string{issuerA.URL, issuerBURL},
					"scopes_supported":      []string{"files:read"},
				})
			case "/mcp":
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, srvURL+"/prm"))
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		seedTransportToken(t, store, issuerA.URL, endpoint, "usable-token-a", "refresh-a")
		tlsClient := newMultiTLSClient(t, srv.Client(), issuerA, issuerB)
		client := transportNewClient(t, store, tlsClient, endpoint, cfg)

		resp, err := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := transportRequireAuthError(t, err, "stored-token issuer transient metadata")
		if authErr.Kind != ErrKindTransient {
			t.Fatalf("error kind = %q (issuer=%q), want %q (issuer=%q)", authErr.Kind, authErr.Issuer, ErrKindTransient, issuerA.URL)
		}
		if authErr.Issuer != issuerA.URL {
			t.Fatalf("error issuer = %q, want %q", authErr.Issuer, issuerA.URL)
		}
		rec, found, loadErr := store.LoadToken(issuerA.URL, endpoint)
		if loadErr != nil || !found || rec.State != TokenStateOK {
			t.Fatalf("stored token A = (%+v, %v, %v), want intact TokenStateOK", rec, found, loadErr)
		}
	})

	t.Run("later usable stored issuer succeeds when earlier stored issuer metadata fails transiently", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()

		issuerA := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(issuerA.Close)

		var issuerBURL string
		issuerB := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           issuerBURL,
				"authorization_endpoint":           issuerBURL + "/authorize",
				"token_endpoint":                   issuerBURL + "/token",
				"code_challenge_methods_supported": []string{"S256"},
			})
		}))
		t.Cleanup(issuerB.Close)
		issuerBURL = issuerB.URL

		var srvURL, endpoint string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              endpoint,
					"authorization_servers": []string{issuerA.URL, issuerBURL},
					"scopes_supported":      []string{"files:read"},
				})
			case "/mcp":
				if r.Header.Get("Authorization") == "Bearer usable-token-b" {
					w.WriteHeader(http.StatusOK)
					return
				}
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, srvURL+"/prm"))
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		seedTransportToken(t, store, issuerA.URL, endpoint, "usable-token-a", "refresh-a")
		seedTransportToken(t, store, issuerBURL, endpoint, "usable-token-b", "refresh-b")
		tlsClient := newMultiTLSClient(t, srv.Client(), issuerA, issuerB)
		client := transportNewClient(t, store, tlsClient, endpoint, cfg)

		resp, err := client.Get(endpoint)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET with usable issuer B = (%v, %v), want 200 OK", resp, err)
		}
		transportReadAllAndClose(t, resp)
	})

	t.Run("terminal config error on stored issuer metadata still falls back to healthy issuer needs_auth", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()

		var issuerAURL, issuerBURL string
		issuerA := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           issuerAURL,
				"authorization_endpoint":           issuerAURL + "/authorize",
				"token_endpoint":                   issuerAURL + "/token",
				"code_challenge_methods_supported": []string{"plain"},
			})
		}))
		t.Cleanup(issuerA.Close)
		issuerAURL = issuerA.URL

		issuerB := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           issuerBURL,
				"authorization_endpoint":           issuerBURL + "/authorize",
				"token_endpoint":                   issuerBURL + "/token",
				"code_challenge_methods_supported": []string{"S256"},
			})
		}))
		t.Cleanup(issuerB.Close)
		issuerBURL = issuerB.URL

		var srvURL, endpoint string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              endpoint,
					"authorization_servers": []string{issuerAURL, issuerBURL},
				})
			case "/mcp":
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q`, srvURL+"/prm"))
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		seedTransportToken(t, store, issuerAURL, endpoint, "usable-token-a", "refresh-a")
		tlsClient := newMultiTLSClient(t, srv.Client(), issuerA, issuerB)
		client := transportNewClient(t, store, tlsClient, endpoint, cfg)

		resp, err := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := transportRequireAuthError(t, err, "terminal metadata error on stored issuer")
		if authErr.Kind != ErrKindNeedsAuth || authErr.Issuer != issuerBURL {
			t.Fatalf("error = (%q, issuer=%q), want (%q, issuer=%q)", authErr.Kind, authErr.Issuer, ErrKindNeedsAuth, issuerBURL)
		}
	})
}

func TestAuthenticator_WarmRoundTripProactiveExpiryHandling(t *testing.T) {
	t.Parallel()

	t.Run("warm non-replayable POST proactively refreshes expired token before dispatch", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		script.handle("/mcp",
			transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportOKResponse(),
		)
		script.handleJSON("/token", flowTestTokenSuccess("proactive-fresh-token", "proactive-rotated-refresh", "files:read"))

		now := transportTestNow
		rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "proactive-old-token", "proactive-refresh")
		rec.SignInID = "signin-proactive-1"
		rec.SignInGeneration = 1
		exp := now.Add(time.Hour)
		rec.Expiry = &exp
		saveStoreTestToken(t, store, rec)

		var clockMu sync.Mutex
		currentNow := now
		auth := NewAuthenticator(store, oauthServer.Client)
		auth.Now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return currentNow
		}
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET = (%v, %v), want 200 OK", warm, err)
		}
		transportReadAllAndClose(t, warm)

		// Advance past expiry and send a non-replayable body (> 4 MiB, no GetBody).
		clockMu.Lock()
		currentNow = now.Add(2 * time.Hour)
		clockMu.Unlock()
		oauthServer.ResetRequests()

		largePayload := bytes.Repeat([]byte("a"), maxReplayRequestBodyBytes+32)
		req, err := http.NewRequest(http.MethodPost, endpoint, io.NopCloser(bytes.NewReader(largePayload)))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.GetBody = nil
		resp, err := client.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("non-replayable POST after expiry = (%v, %v), want 200 OK via proactive refresh", resp, err)
		}
		transportReadAllAndClose(t, resp)

		mcpReqs := transportRequestsForPath(oauthServer.Requests(), "/mcp")
		if len(mcpReqs) != 1 {
			t.Fatalf("/mcp request count = %d, want 1", len(mcpReqs))
		}
		if got := mcpReqs[0].Header.Get("Authorization"); got != "Bearer proactive-fresh-token" {
			t.Fatalf("/mcp POST Authorization = %q, want Bearer proactive-fresh-token (expired token must not be transmitted)", got)
		}
		if got := len(transportRequestsForPath(oauthServer.Requests(), "/token")); got != 1 {
			t.Fatalf("/token refresh count = %d, want 1", got)
		}
	})

	t.Run("warm RoundTrip refuses expired non-refreshable token without transmitting it", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		script.handle("/mcp",
			transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportOKResponse(),
		)

		now := transportTestNow
		rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "nonrefreshable-expired-token", "")
		rec.SignInID = "signin-nonref-1"
		rec.SignInGeneration = 1
		exp := now.Add(time.Hour)
		rec.Expiry = &exp
		saveStoreTestToken(t, store, rec)

		var clockMu sync.Mutex
		currentNow := now
		auth := NewAuthenticator(store, oauthServer.Client)
		auth.Now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return currentNow
		}
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET = (%v, %v), want 200 OK", warm, err)
		}
		transportReadAllAndClose(t, warm)

		clockMu.Lock()
		currentNow = now.Add(2 * time.Hour)
		clockMu.Unlock()
		oauthServer.ResetRequests()

		resp, err := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := transportRequireAuthError(t, err, "expired non-refreshable warm GET")
		if authErr.Kind != ErrKindReauthRequired {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindReauthRequired)
		}
		if mcpReqs := transportRequestsForPath(oauthServer.Requests(), "/mcp"); len(mcpReqs) != 0 {
			t.Fatalf("warm GET transmitted expired non-refreshable token %d time(s) (auth=%q), want 0", len(mcpReqs), mcpReqs[0].Header.Get("Authorization"))
		}
		updated, found, loadErr := store.LoadToken(oauthServer.URL, endpoint)
		if loadErr != nil || !found || updated.State != TokenStateReauthRequired {
			t.Fatalf("stored record after expired non-refreshable refusal = (%+v, %v, %v), want TokenStateReauthRequired", updated, found, loadErr)
		}
	})
}

func TestAuthenticator_ColdSelectionTriesLaterUsableIssuerOnRefreshPendingReconcileError(t *testing.T) {
	t.Parallel()

	t.Run("tries later usable issuer B when issuer A refresh_pending lock times out", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()

		var issuerAURL, issuerBURL string
		issuerA := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           issuerAURL,
				"authorization_endpoint":           issuerAURL + "/authorize",
				"token_endpoint":                   issuerAURL + "/token",
				"code_challenge_methods_supported": []string{"S256"},
			})
		}))
		t.Cleanup(issuerA.Close)
		issuerAURL = issuerA.URL

		issuerB := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           issuerBURL,
				"authorization_endpoint":           issuerBURL + "/authorize",
				"token_endpoint":                   issuerBURL + "/token",
				"code_challenge_methods_supported": []string{"S256"},
			})
		}))
		t.Cleanup(issuerB.Close)
		issuerBURL = issuerB.URL

		var srvURL, endpoint string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/prm":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              endpoint,
					"authorization_servers": []string{issuerAURL, issuerBURL},
					"scopes_supported":      []string{"files:read"},
				})
			case "/mcp":
				if r.Header.Get("Authorization") == "Bearer usable-issuer-b" {
					w.WriteHeader(http.StatusOK)
					return
				}
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q`, srvURL+"/prm"))
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		recA := seedTransportToken(t, store, issuerAURL, endpoint, "pending-a", "refresh-a")
		recA.State = TokenStateRefreshPending
		saveStoreTestToken(t, store, recA)
		seedTransportToken(t, store, issuerBURL, endpoint, "usable-issuer-b", "refresh-b")

		// Hold issuer A's token lock so reconcileColdRefreshPending hits LockWaitTimeout.
		holder, err := store.AcquireTokenLock(context.Background(), issuerAURL, endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock(issuerA): %v", err)
		}
		t.Cleanup(holder.Unlock)

		tlsClient := newMultiTLSClient(t, srv.Client(), issuerA, issuerB)
		auth := NewAuthenticator(store, tlsClient)
		auth.Now = func() time.Time { return transportTestNow }
		auth.Manager = NewTokenManager(store, ManagerOptions{
			HTTPClient:      tlsClient,
			Now:             auth.Now,
			LockWaitTimeout: 40 * time.Millisecond,
		})
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		resp, err := client.Get(endpoint)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET with issuer A lock contention and usable issuer B = (%v, %v), want 200 OK via issuer B", resp, err)
		}
		transportReadAllAndClose(t, resp)
	})
}

func TestAuthenticator_LateCold401DoesNotResurrectClearedChallenge(t *testing.T) {
	t.Parallel()

	t.Run("late cold 401 blocked on challenge lock does not resurrect challenge after concurrent login", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		script.handle("/mcp",
			transportChallengeResponse(oauthServer.URL+"/prm", "", "stale:login"),
		)

		waitingForLock := make(chan struct{})
		var waitOnce sync.Once
		store.onLockContention = func() {
			waitOnce.Do(func() { close(waitingForLock) })
		}
		holder, err := store.AcquireChallengeLock(context.Background(), endpoint)
		if err != nil {
			t.Fatalf("AcquireChallengeLock: %v", err)
		}
		released := false
		t.Cleanup(func() {
			if !released {
				holder.Unlock()
			}
		})

		client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
		errCh := make(chan error, 1)
		go func() {
			resp, callErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			errCh <- callErr
		}()

		select {
		case <-waitingForLock:
		case <-time.After(5 * time.Second):
			t.Fatal("late cold 401 never reached ChallengeLock contention")
		}

		// Concurrent login persists a new token record and clears the challenge
		// while the late cold 401 is already past its unlocked pre-check.
		rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "new-login-token", "new-login-refresh")
		rec.SignInID = "signin-concurrent-login"
		rec.SignInGeneration = 1
		saveStoreTestToken(t, store, rec)
		if err := holder.Delete(); err != nil {
			t.Fatalf("holder.Delete: %v", err)
		}
		released = true
		holder.Unlock()

		callErr := <-errCh
		authErr := transportRequireAuthError(t, callErr, "late cold 401")
		if authErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindNeedsAuth)
		}
		if ch, found, loadErr := store.LoadChallenge(endpoint); loadErr != nil || found {
			t.Fatalf("late cold 401 resurrected challenge after login: ch=%+v found=%v err=%v", ch, found, loadErr)
		}
	})

	t.Run("late cold 401 during empty-token logout does not resurrect deleted challenge", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()

		asHeld := make(chan struct{})
		releaseAS := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		unblockAS := func() { releaseOnce.Do(func() { close(releaseAS) }) }
		t.Cleanup(unblockAS)

		var srvURL, endpoint string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/prm":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"resource":              endpoint,
					"authorization_servers": []string{srvURL},
				})
			case "/.well-known/oauth-authorization-server":
				heldOnce.Do(func() { close(asHeld) })
				<-releaseAS
				_ = json.NewEncoder(w).Encode(map[string]any{
					"issuer":                           srvURL,
					"authorization_endpoint":           srvURL + "/authorize",
					"token_endpoint":                   srvURL + "/token",
					"code_challenge_methods_supported": []string{"S256"},
				})
			case "/mcp":
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="stale:logout"`, srvURL+"/prm"))
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		// Seed an existing challenge with no tokens on disk.
		if err := store.SaveChallenge(ChallengeRecord{
			Version:             recordVersion,
			Endpoint:            endpoint,
			ConfigFingerprint:   EndpointFingerprint(endpoint, &cfg),
			ResourceMetadataURL: srvURL + "/prm",
			Scopes:              []string{"before:logout"},
			ObservedAt:          transportTestNow,
		}); err != nil {
			t.Fatalf("SaveChallenge: %v", err)
		}

		client := transportNewClient(t, store, srv.Client(), endpoint, cfg)
		errCh := make(chan error, 1)
		go func() {
			resp, callErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			errCh <- callErr
		}()

		select {
		case <-asHeld:
		case <-time.After(5 * time.Second):
			t.Fatal("cold 401 never reached AS metadata fetch")
		}

		// Logout clears the endpoint challenge while tokens directory stays empty.
		tokenMgr := NewTokenManager(store, ManagerOptions{HTTPClient: srv.Client()})
		if res, err := tokenMgr.Logout(context.Background(), endpoint); err != nil || !res.Removed {
			t.Fatalf("Logout = (%+v, %v), want Removed=true", res, err)
		}
		unblockAS()

		callErr := <-errCh
		authErr := transportRequireAuthError(t, callErr, "late cold 401 after empty-token logout")
		if authErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindNeedsAuth)
		}
		if ch, found, loadErr := store.LoadChallenge(endpoint); loadErr != nil || found {
			t.Fatalf("late cold 401 resurrected challenge cleared by logout: ch=%+v found=%v err=%v", ch, found, loadErr)
		}
	})

	t.Run("late cold 401 with usable token blocked on challenge lock does not resurrect after logout", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		script.handle("/mcp",
			transportChallengeResponse(oauthServer.URL+"/prm", "", "stale:usable"),
			transportOKResponse(),
		)
		seedTransportToken(t, store, oauthServer.URL, endpoint, "usable-before-logout", "refresh-before-logout")

		waitingForLock := make(chan struct{})
		var waitOnce sync.Once
		store.onLockContention = func() {
			waitOnce.Do(func() { close(waitingForLock) })
		}
		holder, err := store.AcquireChallengeLock(context.Background(), endpoint)
		if err != nil {
			t.Fatalf("AcquireChallengeLock: %v", err)
		}
		released := false
		t.Cleanup(func() {
			if !released {
				holder.Unlock()
			}
		})

		client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
		errCh := make(chan error, 1)
		go func() {
			resp, callErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			errCh <- callErr
		}()

		select {
		case <-waitingForLock:
		case <-time.After(5 * time.Second):
			t.Fatal("cold 401 with usable token never reached ChallengeLock contention")
		}

		// Concurrent logout removes token and challenge while cold 401 waits on ChallengeLock.
		tokLock, err := store.AcquireTokenLock(context.Background(), oauthServer.URL, endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		_ = tokLock.Delete()
		tokLock.Unlock()
		_ = holder.Delete()
		released = true
		holder.Unlock()

		<-errCh
		if ch, found, loadErr := store.LoadChallenge(endpoint); loadErr != nil || found {
			t.Fatalf("late cold 401 resurrected challenge after logout: ch=%+v found=%v err=%v", ch, found, loadErr)
		}
	})
}

func newMultiTLSClient(t *testing.T, baseClient *http.Client, extra ...*httptest.Server) *http.Client {
	t.Helper()
	base := baseClient.Transport.(*http.Transport).Clone()
	pool := base.TLSClientConfig.RootCAs.Clone()
	base.TLSClientConfig.RootCAs = pool
	for _, srv := range extra {
		pool.AddCert(srv.Certificate())
	}
	t.Cleanup(base.CloseIdleConnections)
	return &http.Client{Transport: base}
}

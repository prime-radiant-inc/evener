package mcpauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	tokenManagerTestIssuer   = "https://issuer.example.test/tenant"
	tokenManagerTestEndpoint = "https://mcp.example.test/mcp"
	tokenManagerTestRedirect = "http://127.0.0.1:18901/mcp-oauth/callback"
)

var tokenManagerTestNow = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

type tokenManagerRefreshResult struct {
	record TokenRecord
	err    error
}

type tokenManagerObservedPending struct {
	state     TokenState
	syncCalls int32
	err       error
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func tokenManagerTestRecord(tokenEndpoint, issuer, endpoint string) TokenRecord {
	expiry := tokenManagerTestNow.Add(-time.Hour)
	return TokenRecord{
		Version:                 recordVersion,
		Issuer:                  issuer,
		Endpoint:                endpoint,
		Resource:                endpoint,
		TokenEndpoint:           tokenEndpoint,
		TokenEndpointAuthMethod: authMethodNone,
		RevocationAuthMethod:    authMethodNone,
		ClientID:                "client-1",
		ClientSource:            ClientSourceConfig,
		RedirectURI:             tokenManagerTestRedirect,
		RequestedScopes:         []string{"files:read", "files:write"},
		GrantedScopes:           []string{"files:read", "files:write"},
		SignInGeneration:        1,
		AccessToken:             "old-access-token",
		RefreshToken:            "old-refresh-token",
		TokenType:               "Bearer",
		Expiry:                  &expiry,
		State:                   TokenStateOK,
	}
}

func tokenManagerSuccessJSON(accessToken, refreshToken string) map[string]any {
	body := map[string]any{
		"access_token": accessToken,
		"token_type":   "Bearer",
		"expires_in":   3600,
	}
	if refreshToken != "" {
		body["refresh_token"] = refreshToken
	}
	return body
}

func saveTokenManagerRecord(t *testing.T, store *Store, record TokenRecord) {
	t.Helper()
	lock, err := store.AcquireTokenLock(context.Background(), record.Issuer, record.Endpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock: %v", err)
	}
	defer lock.Unlock()
	if err := lock.Save(record); err != nil {
		t.Fatalf("TokenLock.Save: %v", err)
	}
}

func startTokenManagerTLSServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *http.Client) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	client := server.Client()
	return server, client
}

func awaitManagerSignal(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func awaitRefreshResult(t *testing.T, results <-chan tokenManagerRefreshResult) tokenManagerRefreshResult {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for token refresh")
		return tokenManagerRefreshResult{}
	}
}

func writeTokenManagerJSON(w http.ResponseWriter, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func TestTokenManager_RefreshRotationConcurrent(t *testing.T) {
	t.Parallel()

	t.Run("second manager reuses rotated token", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().handleJSON("/token", tokenManagerSuccessJSON("rotated-access-token", "rotated-refresh-token"))
		server := startTLSOAuthTestServer(t, script)
		store, root := newStoreTestRoot(t)
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveTokenManagerRecord(t, store, record)
		secondStore, err := OpenStore(root)
		if err != nil {
			t.Fatalf("open second store: %v", err)
		}

		baseTransport := server.Client.Transport
		entered := make(chan struct{})
		release := make(chan struct{})
		var enterOnce sync.Once
		blockingClient := *server.Client
		blockingClient.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			enterOnce.Do(func() { close(entered) })
			<-release
			return baseTransport.RoundTrip(request)
		})
		firstManager := NewTokenManager(store, ManagerOptions{
			HTTPClient: &blockingClient,
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		contended := make(chan struct{})
		var contendOnce sync.Once
		secondStore.onLockContention = func() {
			contendOnce.Do(func() { close(contended) })
		}
		secondManager := NewTokenManager(secondStore, ManagerOptions{
			HTTPClient: server.Client,
			Now:        func() time.Time { return tokenManagerTestNow },
		})

		firstResults := make(chan tokenManagerRefreshResult, 1)
		go func() {
			updated, err := firstManager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
			firstResults <- tokenManagerRefreshResult{record: updated, err: err}
		}()
		awaitManagerSignal(t, entered, "first refresh request")
		secondResults := make(chan tokenManagerRefreshResult, 1)
		go func() {
			updated, err := secondManager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
			secondResults <- tokenManagerRefreshResult{record: updated, err: err}
		}()
		awaitManagerSignal(t, contended, "second refresh lock contention")
		close(release)

		first := awaitRefreshResult(t, firstResults)
		if first.err != nil {
			t.Fatalf("first Refresh: %v", first.err)
		}
		second := awaitRefreshResult(t, secondResults)
		if second.err != nil {
			t.Fatalf("second Refresh: %v", second.err)
		}
		if first.record.AccessToken != "rotated-access-token" || first.record.RefreshToken != "rotated-refresh-token" {
			t.Fatalf("first refreshed record = %+v, want rotated tokens", first.record)
		}
		if second.record.AccessToken != "rotated-access-token" || second.record.RefreshToken != "rotated-refresh-token" {
			t.Fatalf("second reused record = %+v, want rotated tokens", second.record)
		}
		if second.record.State != TokenStateOK {
			t.Fatalf("second record state = %q, want %q", second.record.State, TokenStateOK)
		}
		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("token endpoint received %d requests, want 1", len(requests))
		}
		form, err := url.ParseQuery(string(requests[0].Body))
		if err != nil {
			t.Fatalf("parse token request form: %v", err)
		}
		if form.Get("grant_type") != grantTypeRefreshToken {
			t.Fatalf("grant_type = %q, want %q", form.Get("grant_type"), grantTypeRefreshToken)
		}
		if form.Get("refresh_token") != "old-refresh-token" {
			t.Fatalf("refresh_token = %q, want old refresh token", form.Get("refresh_token"))
		}
		if form.Get("resource") != tokenManagerTestEndpoint {
			t.Fatalf("resource = %q, want %q", form.Get("resource"), tokenManagerTestEndpoint)
		}
		stored, found, err := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, err)
		}
		if stored.State != TokenStateOK || stored.AccessToken != "rotated-access-token" || stored.RefreshToken != "rotated-refresh-token" {
			t.Fatalf("stored record = %+v, want rotated ok record", stored)
		}
	})

	t.Run("refresh timeout bounds request independent of caller context", func(t *testing.T) {
		t.Parallel()
		seen := make(chan struct{})
		release := make(chan struct{})
		var seenOnce sync.Once
		var releaseOnce sync.Once
		releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseHandler)
		server, client := startTokenManagerTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/warmup" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			seenOnce.Do(func() { close(seen) })
			<-release
			writeTokenManagerJSON(w, tokenManagerSuccessJSON("late-access-token", "late-refresh-token"))
		})
		// Warm the pooled TLS connection before starting the 50ms RefreshTimeout
		// so cold TLS handshakes under -race load cannot expire before dispatch.
		warmResp, err := client.Get(server.URL + "/warmup")
		if err != nil {
			t.Fatalf("warmup TLS connection: %v", err)
		}
		_, _ = io.Copy(io.Discard, warmResp.Body)
		_ = warmResp.Body.Close()
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveTokenManagerRecord(t, store, record)
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient:     client,
			Now:            func() time.Time { return tokenManagerTestNow },
			RefreshTimeout: 50 * time.Millisecond,
		})
		results := make(chan tokenManagerRefreshResult, 1)
		go func() {
			updated, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
			results <- tokenManagerRefreshResult{record: updated, err: err}
		}()
		select {
		case <-seen:
		case early := <-results:
			t.Fatalf("Refresh returned before token endpoint saw request: record=%+v err=%v", early.record, early.err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for token request")
		}
		result := awaitRefreshResult(t, results)
		releaseHandler()
		if result.err == nil {
			t.Fatal("Refresh succeeded despite a hung token endpoint")
		}
		requireAuthErrorKind(t, result.err, ErrKindReauthRequired)
		stored, found, err := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, err)
		}
		if stored.State != TokenStateReauthRequired {
			t.Fatalf("stored state = %q, want %q after ambiguous timeout", stored.State, TokenStateReauthRequired)
		}
	})

	t.Run("caller cancellation does not abort in-flight refresh", func(t *testing.T) {
		t.Parallel()
		seen := make(chan struct{})
		release := make(chan struct{})
		var seenOnce sync.Once
		var releaseOnce sync.Once
		releaseHandler := func() { releaseOnce.Do(func() { close(release) }) }
		t.Cleanup(releaseHandler)
		server, client := startTokenManagerTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
			seenOnce.Do(func() { close(seen) })
			<-release
			writeTokenManagerJSON(w, tokenManagerSuccessJSON("detached-access-token", "detached-refresh-token"))
		})
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveTokenManagerRecord(t, store, record)
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: client,
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		callerCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		results := make(chan tokenManagerRefreshResult, 1)
		go func() {
			updated, err := manager.Refresh(callerCtx, tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
			results <- tokenManagerRefreshResult{record: updated, err: err}
		}()
		awaitManagerSignal(t, seen, "token request")
		cancel()
		releaseHandler()
		result := awaitRefreshResult(t, results)
		if result.err != nil {
			t.Fatalf("Refresh after caller cancellation: %v", result.err)
		}
		if result.record.AccessToken != "detached-access-token" || result.record.RefreshToken != "detached-refresh-token" {
			t.Fatalf("refreshed record = %+v, want rotated tokens", result.record)
		}
		stored, found, err := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, err)
		}
		if stored.State != TokenStateOK || stored.AccessToken != "detached-access-token" {
			t.Fatalf("stored record = %+v, want ok with detached access token", stored)
		}
	})
}

func TestTokenManager_PublicRefreshValidatesSignInAcrossLock(t *testing.T) {
	t.Parallel()

	futureExpiry := tokenManagerTestNow.Add(time.Hour)
	pastExpiry := tokenManagerTestNow.Add(-time.Minute)

	cases := []struct {
		name              string
		failedAccessToken string
		preSignInID       string
		preGen            int64
		postSignInID      string
		postGen           int64
		postAccessToken   string
		postExpiry        *time.Time
		wantNeedsAuth     bool
	}{
		{
			name:              "empty failedAccessToken rejects unexpired account B with different SignInID",
			failedAccessToken: "",
			preSignInID:       "signin-account-a",
			preGen:            1,
			postSignInID:      "signin-account-b",
			postGen:           1,
			postAccessToken:   "account-b-access",
			postExpiry:        &futureExpiry,
			wantNeedsAuth:     true,
		},
		{
			name:              "empty failedAccessToken rejects expired account B without refreshing B",
			failedAccessToken: "",
			preSignInID:       "signin-account-a",
			preGen:            1,
			postSignInID:      "signin-account-b",
			postGen:           2,
			postAccessToken:   "account-b-expired-access",
			postExpiry:        &pastExpiry,
			wantNeedsAuth:     true,
		},
		{
			name:              "empty failedAccessToken rejects different SignInGeneration",
			failedAccessToken: "",
			preSignInID:       "",
			preGen:            1,
			postSignInID:      "",
			postGen:           2,
			postAccessToken:   "account-b-gen2-access",
			postExpiry:        &futureExpiry,
			wantNeedsAuth:     true,
		},
		{
			name:              "matching failedAccessToken rejects unexpired account B",
			failedAccessToken: "account-a-access",
			preSignInID:       "signin-account-a",
			preGen:            1,
			postSignInID:      "signin-account-b",
			postGen:           2,
			postAccessToken:   "account-b-access",
			postExpiry:        &futureExpiry,
			wantNeedsAuth:     true,
		},
		{
			name:              "matching failedAccessToken rejects expired account B without refreshing B",
			failedAccessToken: "account-a-access",
			preSignInID:       "signin-account-a",
			preGen:            1,
			postSignInID:      "signin-account-b",
			postGen:           2,
			postAccessToken:   "account-b-expired-access",
			postExpiry:        &pastExpiry,
			wantNeedsAuth:     true,
		},
		{
			name:              "empty failedAccessToken preserves same-sign-in rotation reuse",
			failedAccessToken: "",
			preSignInID:       "signin-account-a",
			preGen:            1,
			postSignInID:      "signin-account-a",
			postGen:           1,
			postAccessToken:   "account-a-rotated-access",
			postExpiry:        &futureExpiry,
			wantNeedsAuth:     false,
		},
		{
			name:              "matching failedAccessToken preserves same-sign-in rotation reuse",
			failedAccessToken: "account-a-access",
			preSignInID:       "signin-account-a",
			preGen:            1,
			postSignInID:      "signin-account-a",
			postGen:           1,
			postAccessToken:   "account-a-rotated-access",
			postExpiry:        &futureExpiry,
			wantNeedsAuth:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", tokenManagerSuccessJSON("network-refreshed-access", "network-refreshed-refresh")))
			store, root := newStoreTestRoot(t)
			waiterStore, err := OpenStore(root)
			if err != nil {
				t.Fatalf("OpenStore waiter: %v", err)
			}
			accountA := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
			accountA.SignInID = tc.preSignInID
			accountA.SignInGeneration = tc.preGen
			accountA.AccessToken = "account-a-access"
			accountA.RefreshToken = "account-a-refresh"
			saveTokenManagerRecord(t, store, accountA)

			holder, err := store.AcquireTokenLock(context.Background(), tokenManagerTestIssuer, tokenManagerTestEndpoint)
			if err != nil {
				t.Fatalf("AcquireTokenLock: %v", err)
			}
			defer holder.Unlock()

			contended := make(chan struct{})
			var contendOnce sync.Once
			waiterStore.onLockContention = func() {
				contendOnce.Do(func() { close(contended) })
			}
			manager := NewTokenManager(waiterStore, ManagerOptions{
				HTTPClient: server.Client,
				Now:        func() time.Time { return tokenManagerTestNow },
			})

			results := make(chan tokenManagerRefreshResult, 1)
			go func() {
				rec, refreshErr := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, tc.failedAccessToken, Config{})
				results <- tokenManagerRefreshResult{record: rec, err: refreshErr}
			}()
			awaitManagerSignal(t, contended, "public Refresh lock contention")

			replacement := accountA
			replacement.SignInID = tc.postSignInID
			replacement.SignInGeneration = tc.postGen
			replacement.AccessToken = tc.postAccessToken
			replacement.RefreshToken = "post-lock-refresh"
			replacement.Expiry = tc.postExpiry
			if err := holder.Save(replacement); err != nil {
				t.Fatalf("holder.Save replacement: %v", err)
			}
			holder.Unlock()

			res := awaitRefreshResult(t, results)
			if gotReqs := len(server.Requests()); gotReqs != 0 {
				t.Fatalf("token endpoint received %d requests, want 0", gotReqs)
			}
			if tc.wantNeedsAuth {
				requireAuthErrorKind(t, res.err, ErrKindNeedsAuth)
				stored, found, loadErr := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
				if loadErr != nil || !found || stored.AccessToken != tc.postAccessToken || stored.State != TokenStateOK {
					t.Fatalf("post-lock record mutated = (%+v, found=%v, err=%v), want untouched %q", stored, found, loadErr, tc.postAccessToken)
				}
				return
			}
			if res.err != nil {
				t.Fatalf("Refresh same-sign-in rotation: %v", res.err)
			}
			if res.record.AccessToken != tc.postAccessToken {
				t.Fatalf("returned AccessToken = %q, want %q", res.record.AccessToken, tc.postAccessToken)
			}
		})
	}
}

func TestTokenManager_RefreshEvictsDeadCachedClientOnInvalidClient(t *testing.T) {
	t.Parallel()

	t.Run("cached DCR client rejected with invalid_client is evicted under lock and next BeginLogin re-registers", func(t *testing.T) {
		t.Parallel()
		const (
			deadClientID     = "dead-dcr-client"
			deadClientSecret = "dead-dcr-secret-marker"
			deadRegToken     = "dead-reg-token-marker"
			freshClientID    = "fresh-dcr-client"
			rawSecretDesc    = "raw-as-secret-description-marker"
		)
		var (
			registerCalls atomic.Int32
			store         *Store
			clientLockMu  sync.Mutex
			heldLock      *ClientLock
			lockHeldCh    = make(chan struct{})
		)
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
					"registration_endpoint":                          srv.URL + "/register",
					"code_challenge_methods_supported":               []string{"S256"},
					"authorization_response_iss_parameter_supported": true,
				})
			case "/token":
				// Acquire ClientLock before responding so eviction must contend on it.
				l, lockErr := store.AcquireClientLock(context.Background(), srv.URL, DefaultRedirectURI)
				if lockErr == nil {
					clientLockMu.Lock()
					heldLock = l
					clientLockMu.Unlock()
					close(lockHeldCh)
				}
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":             "invalid_client",
					"error_description": rawSecretDesc,
				})
			case "/register":
				registerCalls.Add(1)
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"client_id":                  freshClientID,
					"redirect_uris":              []string{DefaultRedirectURI},
					"grant_types":                []string{grantTypeAuthorizationCode, grantTypeRefreshToken},
					"response_types":             []string{responseTypeCode},
					"token_endpoint_auth_method": authMethodNone,
				})
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(func() {
			clientLockMu.Lock()
			if heldLock != nil {
				heldLock.Unlock()
			}
			clientLockMu.Unlock()
		})

		store, _ = newStoreTestRoot(t)
		endpoint := srv.URL + "/mcp"
		secretExpiry := tokenManagerTestNow.Add(2 * time.Hour)
		deadClient := ClientRecord{
			Version:                 recordVersion,
			Issuer:                  srv.URL,
			Source:                  ClientSourceDCR,
			ClientID:                deadClientID,
			ClientSecret:            deadClientSecret,
			ClientSecretExpiresAt:   &secretExpiry,
			RegistrationAccessToken: deadRegToken,
			RegistrationClientURI:   srv.URL + "/clients/" + deadClientID,
			RedirectURI:             DefaultRedirectURI,
			GrantTypes:              []string{grantTypeAuthorizationCode, grantTypeRefreshToken},
			ResponseTypes:           []string{responseTypeCode},
			TokenEndpointAuthMethod: authMethodClientSecretBasic,
			RevocationAuthMethod:    authMethodClientSecretBasic,
		}
		if err := store.SaveClient(deadClient); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		record := tokenManagerTestRecord(srv.URL+"/token", srv.URL, endpoint)
		record.ClientID = deadClientID
		record.ClientSource = ClientSourceDCR
		record.RedirectURI = DefaultRedirectURI
		record.TokenEndpointAuthMethod = authMethodClientSecretBasic
		saveTokenManagerRecord(t, store, record)

		contended := make(chan struct{})
		var contendOnce sync.Once
		store.onLockContention = func() {
			select {
			case <-lockHeldCh:
				contendOnce.Do(func() { close(contended) })
			default:
			}
		}

		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: srv.Client(),
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		done := make(chan error, 1)
		go func() {
			_, err := manager.Refresh(context.Background(), endpoint, srv.URL, record.AccessToken, Config{})
			done <- err
		}()

		select {
		case <-contended:
		case err := <-done:
			t.Fatalf("Refresh finished without contending on ClientLock during eviction: err=%v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("Refresh neither contended on ClientLock nor returned")
		}

		clientLockMu.Lock()
		if heldLock != nil {
			heldLock.Unlock()
		}
		clientLockMu.Unlock()

		err := <-done
		authErr := requireAuthErrorKind(t, err, ErrKindReauthRequired)
		for _, secret := range []string{deadClientSecret, deadRegToken, rawSecretDesc} {
			if strings.Contains(authErr.Error(), secret) {
				t.Fatalf("refresh error leaked secret %q: %v", secret, authErr)
			}
		}
		if got := registerCalls.Load(); got != 0 {
			t.Fatalf("/register called %d times during refresh, want 0", got)
		}
		storedToken, found, loadErr := store.LoadToken(srv.URL, endpoint)
		if loadErr != nil || !found || storedToken.State != TokenStateReauthRequired {
			t.Fatalf("stored token = (%+v, found=%v, err=%v), want reauth_required", storedToken, found, loadErr)
		}
		if cached, clientFound, clientErr := store.LoadClient(srv.URL, DefaultRedirectURI); clientErr != nil || clientFound {
			t.Fatalf("cached DCR client after refresh invalid_client = (%+v, found=%v, err=%v), want evicted", cached, clientFound, clientErr)
		}

		svc := NewService(store, srv.Client(), func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return ResolvedServer{
				Name:        name,
				Endpoint:    endpoint,
				Transport:   "http",
				Fingerprint: EndpointFingerprint(endpoint, nil),
			}, nil
		})
		loginResp, loginErr := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "dcr-recover"})
		if loginErr != nil {
			t.Fatalf("BeginLogin after DCR eviction: %v", loginErr)
		}
		if got := registerCalls.Load(); got != 1 {
			t.Fatalf("/register calls after BeginLogin = %d, want 1", got)
		}
		parsed, parseErr := url.Parse(loginResp.AuthURL)
		if parseErr != nil {
			t.Fatalf("parse AuthURL: %v", parseErr)
		}
		if got := parsed.Query().Get("client_id"); got != freshClientID {
			t.Fatalf("BeginLogin authorize client_id = %q, want %q", got, freshClientID)
		}
	})

	t.Run("cached manual client rejected with invalid_client is evicted and next BeginLogin prompts for client", func(t *testing.T) {
		t.Parallel()
		const (
			deadClientID     = "dead-manual-client"
			deadClientSecret = "dead-manual-secret-marker"
		)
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
					"issuer":                           srv.URL,
					"authorization_endpoint":           srv.URL + "/authorize",
					"token_endpoint":                   srv.URL + "/token",
					"code_challenge_methods_supported": []string{"S256"},
					"authorization_response_iss_parameter_supported": true,
				})
			case "/token":
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": "invalid_client",
				})
			default:
				http.NotFound(w, r)
			}
		}))

		store, _ := newStoreTestRoot(t)
		endpoint := srv.URL + "/mcp"
		deadClient := ClientRecord{
			Version:                 recordVersion,
			Issuer:                  srv.URL,
			Source:                  ClientSourceManual,
			ClientID:                deadClientID,
			ClientSecret:            deadClientSecret,
			RedirectURI:             DefaultRedirectURI,
			TokenEndpointAuthMethod: authMethodClientSecretBasic,
			RevocationAuthMethod:    authMethodClientSecretBasic,
		}
		if err := store.SaveClient(deadClient); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		record := tokenManagerTestRecord(srv.URL+"/token", srv.URL, endpoint)
		record.ClientID = deadClientID
		record.ClientSource = ClientSourceManual
		record.RedirectURI = DefaultRedirectURI
		record.TokenEndpointAuthMethod = authMethodClientSecretBasic
		saveTokenManagerRecord(t, store, record)

		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: srv.Client(),
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		_, err := manager.Refresh(context.Background(), endpoint, srv.URL, record.AccessToken, Config{})
		authErr := requireAuthErrorKind(t, err, ErrKindReauthRequired)
		if strings.Contains(authErr.Error(), deadClientSecret) {
			t.Fatalf("refresh error leaked manual secret: %v", authErr)
		}
		storedToken, found, loadErr := store.LoadToken(srv.URL, endpoint)
		if loadErr != nil || !found || storedToken.State != TokenStateReauthRequired {
			t.Fatalf("stored token = (%+v, found=%v, err=%v), want reauth_required", storedToken, found, loadErr)
		}
		if cached, clientFound, clientErr := store.LoadClient(srv.URL, DefaultRedirectURI); clientErr != nil || clientFound {
			t.Fatalf("cached manual client after refresh invalid_client = (%+v, found=%v, err=%v), want evicted", cached, clientFound, clientErr)
		}

		svc := NewService(store, srv.Client(), func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return ResolvedServer{
				Name:        name,
				Endpoint:    endpoint,
				Transport:   "http",
				Fingerprint: EndpointFingerprint(endpoint, nil),
			}, nil
		})
		loginResp, loginErr := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "manual-recover"})
		if loginErr != nil {
			t.Fatalf("BeginLogin after manual eviction: %v", loginErr)
		}
		if !loginResp.ClientRequired || loginResp.Continuation == "" {
			t.Fatalf("BeginLogin after manual eviction = %+v, want ClientRequired=true with Continuation", loginResp)
		}
	})

	t.Run("concurrently replaced cached client is preserved on refresh invalid_client", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		const (
			oldClientID = "old-dcr-client"
			newClientID = "replacement-dcr-client"
		)
		var srv *httptest.Server
		srv = newQuietTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/token" {
				http.NotFound(w, r)
				return
			}
			// Simulate a concurrent login replacing the cached client while refresh is in flight.
			lock, err := store.AcquireClientLock(context.Background(), srv.URL, DefaultRedirectURI)
			if err != nil {
				http.Error(w, "lock", http.StatusInternalServerError)
				return
			}
			replacement := ClientRecord{
				Version:                 recordVersion,
				Issuer:                  srv.URL,
				Source:                  ClientSourceDCR,
				ClientID:                newClientID,
				ClientSecret:            "replacement-secret",
				RedirectURI:             DefaultRedirectURI,
				GrantTypes:              []string{grantTypeAuthorizationCode, grantTypeRefreshToken},
				ResponseTypes:           []string{responseTypeCode},
				TokenEndpointAuthMethod: authMethodClientSecretBasic,
				RevocationAuthMethod:    authMethodClientSecretBasic,
			}
			_ = lock.Save(replacement)
			lock.Unlock()

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_client"})
		}))

		endpoint := srv.URL + "/mcp"
		oldClient := ClientRecord{
			Version:                 recordVersion,
			Issuer:                  srv.URL,
			Source:                  ClientSourceDCR,
			ClientID:                oldClientID,
			ClientSecret:            "old-secret",
			RedirectURI:             DefaultRedirectURI,
			GrantTypes:              []string{grantTypeAuthorizationCode, grantTypeRefreshToken},
			ResponseTypes:           []string{responseTypeCode},
			TokenEndpointAuthMethod: authMethodClientSecretBasic,
			RevocationAuthMethod:    authMethodClientSecretBasic,
		}
		if err := store.SaveClient(oldClient); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		record := tokenManagerTestRecord(srv.URL+"/token", srv.URL, endpoint)
		record.ClientID = oldClientID
		record.ClientSource = ClientSourceDCR
		record.RedirectURI = DefaultRedirectURI
		record.TokenEndpointAuthMethod = authMethodClientSecretBasic
		saveTokenManagerRecord(t, store, record)

		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: srv.Client(),
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		_, err := manager.Refresh(context.Background(), endpoint, srv.URL, record.AccessToken, Config{})
		requireAuthErrorKind(t, err, ErrKindReauthRequired)
		cached, found, clientErr := store.LoadClient(srv.URL, DefaultRedirectURI)
		if clientErr != nil || !found || cached.ClientID != newClientID {
			t.Fatalf("cached client after concurrent replacement = (%+v, found=%v, err=%v), want %q preserved", cached, found, clientErr, newClientID)
		}
	})
}

func TestTokenManager_RefreshLegacySignInGuard(t *testing.T) {
	t.Parallel()

	futureExpiry := tokenManagerTestNow.Add(time.Hour)
	pastExpiry := tokenManagerTestNow.Add(-time.Minute)

	cases := []struct {
		name              string
		opts              refreshOptions
		failedAccessToken string
		diskSignInID      string
		diskGen           int64
		diskAccessToken   string
		diskExpiry        *time.Time
		wantNeedsAuth     bool
		wantTokenReqs     int
		wantReturnedToken string
	}{
		{
			name:              "legacy zero-gen replaced by nonzero-gen empty-ID unexpired record",
			opts:              refreshOptions{checkSignIn: true, expectedSignInID: "", expectedGen: 0},
			failedAccessToken: "legacy-account-a-token",
			diskSignInID:      "",
			diskGen:           1,
			diskAccessToken:   "account-b-empty-id-token",
			diskExpiry:        &futureExpiry,
			wantNeedsAuth:     true,
			wantTokenReqs:     0,
		},
		{
			name:              "legacy zero-gen replaced by nonzero-gen empty-ID expired record",
			opts:              refreshOptions{checkSignIn: true, expectedSignInID: "", expectedGen: 0},
			failedAccessToken: "legacy-account-a-token",
			diskSignInID:      "",
			diskGen:           2,
			diskAccessToken:   "account-b-expired-token",
			diskExpiry:        &pastExpiry,
			wantNeedsAuth:     true,
			wantTokenReqs:     0,
		},
		{
			name:              "legacy zero-gen replaced by different zero-gen empty-ID unexpired token",
			opts:              refreshOptions{checkSignIn: true, expectedSignInID: "", expectedGen: 0},
			failedAccessToken: "legacy-account-a-token",
			diskSignInID:      "",
			diskGen:           0,
			diskAccessToken:   "legacy-account-b-token",
			diskExpiry:        &futureExpiry,
			wantNeedsAuth:     true,
			wantTokenReqs:     0,
		},
		{
			name:              "legacy zero-gen replaced by different zero-gen empty-ID expired token",
			opts:              refreshOptions{checkSignIn: true, expectedSignInID: "", expectedGen: 0},
			failedAccessToken: "legacy-account-a-token",
			diskSignInID:      "",
			diskGen:           0,
			diskAccessToken:   "legacy-account-b-expired-token",
			diskExpiry:        &pastExpiry,
			wantNeedsAuth:     true,
			wantTokenReqs:     0,
		},
		{
			name:              "legacy zero-gen with exact matching access token refreshes normally",
			opts:              refreshOptions{checkSignIn: true, expectedSignInID: "", expectedGen: 0},
			failedAccessToken: "legacy-account-a-token",
			diskSignInID:      "",
			diskGen:           0,
			diskAccessToken:   "legacy-account-a-token",
			diskExpiry:        &pastExpiry,
			wantNeedsAuth:     false,
			wantTokenReqs:     1,
			wantReturnedToken: "refreshed-access-token",
		},
		{
			name:              "same sign-in rotation with distinct unexpired token reuses without refresh",
			opts:              refreshOptions{checkSignIn: true, expectedSignInID: "signin-1", expectedGen: 1},
			failedAccessToken: "old-rotated-token",
			diskSignInID:      "signin-1",
			diskGen:           1,
			diskAccessToken:   "new-rotated-token",
			diskExpiry:        &futureExpiry,
			wantNeedsAuth:     false,
			wantTokenReqs:     0,
			wantReturnedToken: "new-rotated-token",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", tokenManagerSuccessJSON("refreshed-access-token", "refreshed-refresh-token")))
			store, _ := newStoreTestRoot(t)
			record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
			record.SignInID = tc.diskSignInID
			record.SignInGeneration = tc.diskGen
			record.AccessToken = tc.diskAccessToken
			record.RefreshToken = "disk-refresh-token"
			record.Expiry = tc.diskExpiry
			saveTokenManagerRecord(t, store, record)

			manager := NewTokenManager(store, ManagerOptions{
				HTTPClient: server.Client,
				Now:        func() time.Time { return tokenManagerTestNow },
			})
			got, attempted, err := manager.refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, tc.failedAccessToken, Config{}, tc.opts)
			if tc.wantNeedsAuth {
				requireAuthErrorKind(t, err, ErrKindNeedsAuth)
				if attempted {
					t.Fatal("refresh reported attempted=true on mismatched sign-in")
				}
				if gotReqs := len(server.Requests()); gotReqs != 0 {
					t.Fatalf("token endpoint received %d requests, want 0", gotReqs)
				}
				stored, found, loadErr := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
				if loadErr != nil || !found {
					t.Fatalf("LoadToken = (%+v, found=%v, err=%v)", stored, found, loadErr)
				}
				if stored.AccessToken != tc.diskAccessToken || stored.RefreshToken != "disk-refresh-token" || stored.State != TokenStateOK {
					t.Fatalf("disk record mutated after mismatched sign-in: %+v", stored)
				}
				return
			}
			if err != nil {
				t.Fatalf("refresh: %v", err)
			}
			if got.AccessToken != tc.wantReturnedToken {
				t.Fatalf("returned AccessToken = %q, want %q", got.AccessToken, tc.wantReturnedToken)
			}
			if gotReqs := len(server.Requests()); gotReqs != tc.wantTokenReqs {
				t.Fatalf("token endpoint received %d requests, want %d", gotReqs, tc.wantTokenReqs)
			}
		})
	}
}

func TestTokenManager_RefreshPendingSemantics(t *testing.T) {
	t.Run("writes refresh_pending before dispatch", func(t *testing.T) {
		store, _ := newStoreTestRoot(t)
		observed := make(chan tokenManagerObservedPending, 1)
		var syncCalls atomic.Int32
		server, client := startTokenManagerTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
			data, err := os.ReadFile(store.tokenPath(tokenManagerTestIssuer, tokenManagerTestEndpoint))
			var onDisk TokenRecord
			if err == nil {
				err = json.Unmarshal(data, &onDisk)
			}
			observed <- tokenManagerObservedPending{
				state:     onDisk.State,
				syncCalls: syncCalls.Load(),
				err:       err,
			}
			writeTokenManagerJSON(w, tokenManagerSuccessJSON("pending-rotated-access", "pending-rotated-refresh"))
		})
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveTokenManagerRecord(t, store, record)
		store.syncDir = func(string) error {
			syncCalls.Add(1)
			return nil
		}
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: client,
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		updated, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
		if err != nil {
			t.Fatalf("Refresh: %v", err)
		}
		var obs tokenManagerObservedPending
		select {
		case obs = <-observed:
		case <-time.After(5 * time.Second):
			t.Fatal("token endpoint did not observe the refresh")
		}
		if obs.err != nil {
			t.Fatalf("observe pending record: %v", obs.err)
		}
		if obs.state != TokenStateRefreshPending {
			t.Fatalf("record state at request time = %q, want %q", obs.state, TokenStateRefreshPending)
		}
		if obs.syncCalls < 1 {
			t.Fatalf("directory sync calls before dispatch = %d, want at least 1", obs.syncCalls)
		}
		if updated.State != TokenStateOK || updated.AccessToken != "pending-rotated-access" {
			t.Fatalf("updated record = %+v, want ok rotated record", updated)
		}
		stored, found, err := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, err)
		}
		if stored.State != TokenStateOK || stored.RefreshToken != "pending-rotated-refresh" {
			t.Fatalf("stored record = %+v, want ok with rotated refresh token", stored)
		}
	})

	t.Run("restores ok after definitely unsent network failure", func(t *testing.T) {
		store, _ := newStoreTestRoot(t)
		tokenEndpoint := "https://" + closedLoopbackAddress(t) + "/token"
		record := tokenManagerTestRecord(tokenEndpoint, tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveTokenManagerRecord(t, store, record)
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: &http.Client{Timeout: 2 * time.Second},
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		_, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
		if err == nil {
			t.Fatal("Refresh succeeded against a closed port")
		}
		requireAuthErrorKind(t, err, ErrKindTransient)
		stored, found, err := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, err)
		}
		if stored.State != TokenStateOK {
			t.Fatalf("stored state = %q, want %q after an unsent request", stored.State, TokenStateOK)
		}
		if stored.AccessToken != record.AccessToken || stored.RefreshToken != record.RefreshToken {
			t.Fatalf("stored tokens changed after an unsent request: %+v", stored)
		}
	})

	t.Run("retains old refresh token when response omits replacement", func(t *testing.T) {
		script := newOAuthScript().handleJSON("/token", map[string]any{
			"access_token": "omit-new-access",
			"token_type":   "Bearer",
			"expires_in":   120,
		})
		server := startTLSOAuthTestServer(t, script)
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.RefreshToken = "retained-refresh-token"
		record.GrantedScopes = []string{"files:read"}
		saveTokenManagerRecord(t, store, record)
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: server.Client,
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		updated, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
		if err != nil {
			t.Fatalf("Refresh: %v", err)
		}
		if updated.RefreshToken != "retained-refresh-token" {
			t.Fatalf("refresh token = %q, want retained token", updated.RefreshToken)
		}
		if updated.AccessToken != "omit-new-access" {
			t.Fatalf("access token = %q, want omit-new-access", updated.AccessToken)
		}
		if updated.Expiry == nil || !updated.Expiry.Equal(tokenManagerTestNow.Add(120*time.Second)) {
			t.Fatalf("expiry = %v, want %v", updated.Expiry, tokenManagerTestNow.Add(120*time.Second))
		}
		if len(updated.GrantedScopes) != 1 || updated.GrantedScopes[0] != "files:read" {
			t.Fatalf("granted scopes = %v, want retained files:read", updated.GrantedScopes)
		}
		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("token endpoint received %d requests, want 1", len(requests))
		}
		form, err := url.ParseQuery(string(requests[0].Body))
		if err != nil {
			t.Fatalf("parse refresh request form: %v", err)
		}
		if form.Has("scope") {
			t.Fatalf("scope = %q, want omitted when no challenge, config, or PRM scopes exist", form.Get("scope"))
		}
		if form.Get("resource") != tokenManagerTestEndpoint {
			t.Fatalf("resource = %q, want %q", form.Get("resource"), tokenManagerTestEndpoint)
		}
	})

	t.Run("invalid_grant marks reauth_required", func(t *testing.T) {
		script := newOAuthScript().handle("/token", oauthScriptResponse{
			Status: http.StatusBadRequest,
			JSON: map[string]any{
				"error":             "invalid_grant",
				"error_description": "secret-error-description-marker",
			},
		})
		server := startTLSOAuthTestServer(t, script)
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveTokenManagerRecord(t, store, record)
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: server.Client,
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		_, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
		if err == nil {
			t.Fatal("Refresh succeeded on invalid_grant")
		}
		requireAuthErrorKind(t, err, ErrKindReauthRequired)
		if strings.Contains(err.Error(), "secret-error-description-marker") {
			t.Fatalf("error leaked authorization server description: %v", err)
		}
		stored, found, err := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, err)
		}
		if stored.State != TokenStateReauthRequired {
			t.Fatalf("stored state = %q, want %q", stored.State, TokenStateReauthRequired)
		}
	})

	t.Run("invalid_client marks reauth_required", func(t *testing.T) {
		script := newOAuthScript().handle("/token", oauthScriptResponse{
			Status: http.StatusBadRequest,
			JSON: map[string]any{
				"error":             "invalid_client",
				"error_description": "secret-client-error-marker",
			},
		})
		server := startTLSOAuthTestServer(t, script)
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveTokenManagerRecord(t, store, record)
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: server.Client,
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		_, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
		if err == nil {
			t.Fatal("Refresh succeeded on invalid_client")
		}
		requireAuthErrorKind(t, err, ErrKindReauthRequired)
		stored, found, err := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, err)
		}
		if stored.State != TokenStateReauthRequired {
			t.Fatalf("stored state = %q, want %q", stored.State, TokenStateReauthRequired)
		}
	})

	t.Run("malformed success response marks reauth_required", func(t *testing.T) {
		script := newOAuthScript().handle("/token", oauthScriptResponse{
			Status: http.StatusOK,
			Body:   `{"access_token":`,
		})
		server := startTLSOAuthTestServer(t, script)
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveTokenManagerRecord(t, store, record)
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: server.Client,
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		_, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
		if err == nil {
			t.Fatal("Refresh succeeded on a malformed response")
		}
		requireAuthErrorKind(t, err, ErrKindReauthRequired)
		stored, found, err := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, err)
		}
		if stored.State != TokenStateReauthRequired {
			t.Fatalf("stored state = %q, want %q after an ambiguous response", stored.State, TokenStateReauthRequired)
		}
	})

	t.Run("published write without directory sync is live with warning", func(t *testing.T) {
		script := newOAuthScript().handleJSON("/token", tokenManagerSuccessJSON("published-access-token", "published-refresh-token"))
		server := startTLSOAuthTestServer(t, script)
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveTokenManagerRecord(t, store, record)
		var syncCalls atomic.Int32
		store.syncDir = func(string) error {
			if syncCalls.Add(1) == 2 {
				return errors.New("injected directory sync failure")
			}
			return nil
		}
		previousLog := slog.Default()
		var logBuf bytes.Buffer
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
		t.Cleanup(func() { slog.SetDefault(previousLog) })

		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: server.Client,
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		updated, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{
			ClientID:     "client-1",
			ClientSecret: "durability-client-secret-marker",
		})
		if err != nil {
			t.Fatalf("Refresh after ErrPublished: %v", err)
		}
		if updated.State != TokenStateOK || updated.AccessToken != "published-access-token" {
			t.Fatalf("updated record = %+v, want live ok rotated record", updated)
		}
		stored, found, err := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, err)
		}
		if stored.State != TokenStateOK || stored.AccessToken != "published-access-token" || stored.RefreshToken != "published-refresh-token" {
			t.Fatalf("stored record = %+v, want live rotated record, never reauth_required", stored)
		}
		logText := logBuf.String()
		sawWarning := false
		for line := range strings.SplitSeq(strings.TrimSpace(logText), "\n") {
			if line == "" {
				continue
			}
			var entry struct {
				Level string `json:"level"`
			}
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatalf("decode warning log entry: %v", err)
			}
			if entry.Level == "WARN" {
				sawWarning = true
			}
		}
		if !sawWarning {
			t.Fatalf("logs = %q, want a WARN entry for the durability warning", logText)
		}
		for _, secret := range []string{"published-access-token", "published-refresh-token", "old-refresh-token", "durability-client-secret-marker"} {
			if strings.Contains(logText, secret) {
				t.Fatalf("warning log leaked credential marker %q: %s", secret, logText)
			}
		}
	})

	t.Run("refresh_pending write without directory sync continues refresh with warning", func(t *testing.T) {
		script := newOAuthScript().handleJSON("/token", tokenManagerSuccessJSON("pending-published-access", "pending-published-refresh"))
		server := startTLSOAuthTestServer(t, script)
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveTokenManagerRecord(t, store, record)
		var syncCalls atomic.Int32
		store.syncDir = func(string) error {
			if syncCalls.Add(1) == 1 {
				return errors.New("injected pending directory sync failure")
			}
			return nil
		}
		previousLog := slog.Default()
		var logBuf bytes.Buffer
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
		t.Cleanup(func() { slog.SetDefault(previousLog) })

		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: server.Client,
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		updated, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{
			ClientID:     "client-1",
			ClientSecret: "pending-sync-secret-marker",
		})
		if err != nil {
			t.Fatalf("Refresh after refresh_pending ErrPublished: %v", err)
		}
		if updated.State != TokenStateOK || updated.AccessToken != "pending-published-access" {
			t.Fatalf("updated record = %+v, want live ok rotated record", updated)
		}
		stored, found, err := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, err)
		}
		if stored.State != TokenStateOK || stored.AccessToken != "pending-published-access" || stored.RefreshToken != "pending-published-refresh" {
			t.Fatalf("stored record = %+v, want live rotated record", stored)
		}
		logText := logBuf.String()
		sawWarning := false
		for line := range strings.SplitSeq(strings.TrimSpace(logText), "\n") {
			if line == "" {
				continue
			}
			var entry struct {
				Level string `json:"level"`
			}
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatalf("decode warning log entry: %v", err)
			}
			if entry.Level == "WARN" {
				sawWarning = true
			}
		}
		if !sawWarning {
			t.Fatalf("logs = %q, want a WARN entry for refresh_pending durability warning", logText)
		}
		for _, secret := range []string{"pending-published-access", "pending-published-refresh", "old-refresh-token", "pending-sync-secret-marker"} {
			if strings.Contains(logText, secret) {
				t.Fatalf("warning log leaked credential marker %q: %s", secret, logText)
			}
		}
	})

	t.Run("expired cached DCR secret marks reauth_required without request", func(t *testing.T) {
		script := newOAuthScript().handleJSON("/token", tokenManagerSuccessJSON("never-access", "never-refresh"))
		server := startTLSOAuthTestServer(t, script)
		store, _ := newStoreTestRoot(t)
		expiredAt := tokenManagerTestNow.Add(-time.Minute)
		clientRecord := ClientRecord{
			Version:                 recordVersion,
			Issuer:                  tokenManagerTestIssuer,
			Source:                  ClientSourceDCR,
			ClientID:                "dcr-client",
			ClientSecret:            "expired-client-secret-marker",
			RedirectURI:             tokenManagerTestRedirect,
			TokenEndpointAuthMethod: authMethodClientSecretBasic,
			RevocationAuthMethod:    authMethodClientSecretBasic,
			ClientSecretExpiresAt:   &expiredAt,
		}
		if err := store.SaveClient(clientRecord); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.ClientID = "dcr-client"
		record.ClientSource = ClientSourceDCR
		record.TokenEndpointAuthMethod = authMethodClientSecretBasic
		saveTokenManagerRecord(t, store, record)
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: server.Client,
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		_, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
		if err == nil {
			t.Fatal("Refresh succeeded with an expired cached client secret")
		}
		requireAuthErrorKind(t, err, ErrKindReauthRequired)
		if strings.Contains(err.Error(), "expired-client-secret-marker") {
			t.Fatalf("error leaked expired client secret: %v", err)
		}
		if requests := server.Requests(); len(requests) != 0 {
			t.Fatalf("token endpoint received %d requests, want 0", len(requests))
		}
		stored, found, err := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, err)
		}
		if stored.State != TokenStateReauthRequired {
			t.Fatalf("stored state = %q, want %q", stored.State, TokenStateReauthRequired)
		}
	})
}

func TestTokenManager_AddPendingScopesLocking(t *testing.T) {
	t.Parallel()

	t.Run("pending update preserves rotated tokens and existing pending scopes", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.RequestedScopes = []string{"files:read"}
		record.GrantedScopes = []string{"files:read"}
		record.PendingRequiredScopes = []string{"files:read"}
		saveTokenManagerRecord(t, store, record)
		rotatedExpiry := tokenManagerTestNow.Add(3 * time.Hour)
		rotated := record
		rotated.AccessToken = "concurrent-rotated-access"
		rotated.RefreshToken = "concurrent-rotated-refresh"
		rotated.Expiry = &rotatedExpiry

		lock, err := store.AcquireTokenLock(context.Background(), record.Issuer, record.Endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		contended := make(chan struct{})
		var contendOnce sync.Once
		store.onLockContention = func() {
			contendOnce.Do(func() { close(contended) })
		}
		manager := NewTokenManager(store, ManagerOptions{Now: func() time.Time { return tokenManagerTestNow }})
		type pendingResult struct {
			record TokenRecord
			err    error
		}
		results := make(chan pendingResult, 1)
		go func() {
			updated, err := manager.AddPendingScopes(context.Background(), record.Endpoint, record.Issuer, []string{"files:write"})
			results <- pendingResult{record: updated, err: err}
		}()
		awaitManagerSignal(t, contended, "pending scope update lock contention")
		if err := lock.Save(rotated); err != nil {
			lock.Unlock()
			t.Fatalf("save rotated record: %v", err)
		}
		lock.Unlock()

		var result pendingResult
		select {
		case result = <-results:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for AddPendingScopes")
		}
		if result.err != nil {
			t.Fatalf("AddPendingScopes: %v", result.err)
		}
		if result.record.AccessToken != "concurrent-rotated-access" || result.record.RefreshToken != "concurrent-rotated-refresh" {
			t.Fatalf("updated record overwrote rotated tokens: %+v", result.record)
		}
		if result.record.State != TokenStateOK {
			t.Fatalf("state = %q, want %q", result.record.State, TokenStateOK)
		}
		wantPending := []string{"files:read", "files:write"}
		if !slices.Equal(result.record.PendingRequiredScopes, wantPending) {
			t.Fatalf("pending scopes = %v, want %v", result.record.PendingRequiredScopes, wantPending)
		}
		if len(result.record.DeniedScopeSets) != 0 {
			t.Fatalf("denied scope sets = %v, want none before the scope is requested", result.record.DeniedScopeSets)
		}
		stored, found, err := store.LoadToken(record.Issuer, record.Endpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, err)
		}
		if stored.AccessToken != "concurrent-rotated-access" || stored.RefreshToken != "concurrent-rotated-refresh" {
			t.Fatalf("persisted tokens = %+v, want rotated tokens", stored)
		}
		if !slices.Equal(stored.PendingRequiredScopes, wantPending) {
			t.Fatalf("persisted pending scopes = %v, want %v", stored.PendingRequiredScopes, wantPending)
		}
	})

	t.Run("pending scopes survive refresh", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().handleJSON("/token", tokenManagerSuccessJSON("scope-fresh-access", "scope-fresh-refresh"))
		server := startTLSOAuthTestServer(t, script)
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.PendingRequiredScopes = []string{"files:write"}
		record.DeniedScopeSets = [][]string{{"files:write"}}
		saveTokenManagerRecord(t, store, record)
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: server.Client,
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		updated, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
		if err != nil {
			t.Fatalf("Refresh: %v", err)
		}
		if !slices.Equal(updated.PendingRequiredScopes, []string{"files:write"}) {
			t.Fatalf("refreshed pending scopes = %v, want preserved", updated.PendingRequiredScopes)
		}
		if len(updated.DeniedScopeSets) != 1 || !slices.Equal(updated.DeniedScopeSets[0], []string{"files:write"}) {
			t.Fatalf("refreshed denied scope sets = %v, want preserved", updated.DeniedScopeSets)
		}
		if updated.AccessToken != "scope-fresh-access" || updated.State != TokenStateOK {
			t.Fatalf("refreshed record = %+v, want rotated ok record", updated)
		}
		stored, found, err := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, err)
		}
		if !slices.Equal(stored.PendingRequiredScopes, []string{"files:write"}) {
			t.Fatalf("persisted pending scopes = %v, want preserved", stored.PendingRequiredScopes)
		}
	})

	t.Run("repeated 403 for requested scopes records denied set and new generation clears it", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.RequestedScopes = []string{"files:read"}
		record.GrantedScopes = []string{"files:read"}
		record.PendingRequiredScopes = nil
		record.DeniedScopeSets = nil
		record.SignInGeneration = 1
		saveTokenManagerRecord(t, store, record)
		manager := NewTokenManager(store, ManagerOptions{Now: func() time.Time { return tokenManagerTestNow }})

		for range 2 {
			updated, err := manager.AddPendingScopes(context.Background(), record.Endpoint, record.Issuer, []string{"files:write"})
			if err != nil {
				t.Fatalf("AddPendingScopes before scope is requested: %v", err)
			}
			if !slices.Equal(updated.PendingRequiredScopes, []string{"files:write"}) {
				t.Fatalf("pending scopes = %v, want files:write", updated.PendingRequiredScopes)
			}
			if len(updated.DeniedScopeSets) != 0 {
				t.Fatalf("denied scope sets = %v, want none before scope is requested", updated.DeniedScopeSets)
			}
		}

		lock, err := store.AcquireTokenLock(context.Background(), record.Issuer, record.Endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		latest, found, err := lock.Load()
		if err != nil || !found {
			lock.Unlock()
			t.Fatalf("lock.Load = %+v, found=%v, err=%v", latest, found, err)
		}
		signIn := latest
		signIn.SignInGeneration = 2
		signIn.RequestedScopes = []string{"files:read", "files:write", "files:admin"}
		signIn.GrantedScopes = []string{"files:read", "files:write", "files:admin"}
		signIn.PendingRequiredScopes = nil
		signIn.DeniedScopeSets = nil
		if err := lock.Save(signIn); err != nil {
			lock.Unlock()
			t.Fatalf("save sign-in generation 2: %v", err)
		}
		lock.Unlock()

		required := []string{"files:write", "files:admin"}
		updated, err := manager.AddPendingScopes(context.Background(), record.Endpoint, record.Issuer, required)
		if err != nil {
			t.Fatalf("AddPendingScopes after step-up: %v", err)
		}
		if len(updated.DeniedScopeSets) != 1 || !slices.Equal(updated.DeniedScopeSets[0], []string{"files:admin", "files:write"}) {
			t.Fatalf("denied scope sets = %v, want canonical refused set", updated.DeniedScopeSets)
		}
		repeated, err := manager.AddPendingScopes(context.Background(), record.Endpoint, record.Issuer, []string{"files:admin", "files:write"})
		if err != nil {
			t.Fatalf("repeated AddPendingScopes: %v", err)
		}
		if len(repeated.DeniedScopeSets) != 1 {
			t.Fatalf("denied scope sets after repeated 403 = %v, want one set", repeated.DeniedScopeSets)
		}
		if !slices.Equal(repeated.PendingRequiredScopes, []string{"files:write", "files:admin"}) {
			t.Fatalf("pending scopes after repeated 403 = %v, want deduplicated union", repeated.PendingRequiredScopes)
		}

		lock, err = store.AcquireTokenLock(context.Background(), record.Issuer, record.Endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock for new sign-in: %v", err)
		}
		latest, found, err = lock.Load()
		if err != nil || !found {
			lock.Unlock()
			t.Fatalf("lock.Load = %+v, found=%v, err=%v", latest, found, err)
		}
		newSignIn := latest
		newSignIn.SignInGeneration = 3
		newSignIn.PendingRequiredScopes = nil
		newSignIn.DeniedScopeSets = nil
		if err := lock.Save(newSignIn); err != nil {
			lock.Unlock()
			t.Fatalf("save new sign-in generation: %v", err)
		}
		lock.Unlock()
		cleared, found, err := store.LoadToken(record.Issuer, record.Endpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken after new sign-in = %+v, found=%v, err=%v", cleared, found, err)
		}
		if cleared.SignInGeneration != 3 || len(cleared.DeniedScopeSets) != 0 {
			t.Fatalf("new sign-in record = %+v, want generation 3 with denied state cleared", cleared)
		}
		fresh, err := manager.AddPendingScopes(context.Background(), record.Endpoint, record.Issuer, []string{"files:delete"})
		if err != nil {
			t.Fatalf("AddPendingScopes after new sign-in: %v", err)
		}
		if len(fresh.DeniedScopeSets) != 0 {
			t.Fatalf("denied scope sets after new sign-in = %v, want none", fresh.DeniedScopeSets)
		}
		if !slices.Equal(fresh.PendingRequiredScopes, []string{"files:delete"}) {
			t.Fatalf("pending scopes after new sign-in = %v, want files:delete", fresh.PendingRequiredScopes)
		}
	})
}

func TestTokenManager_MarkReauthRequired(t *testing.T) {
	t.Parallel()
	store, _ := newStoreTestRoot(t)
	record := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
	record.PendingRequiredScopes = []string{"files:write"}
	saveTokenManagerRecord(t, store, record)
	manager := NewTokenManager(store, ManagerOptions{})
	if err := manager.MarkReauthRequired(context.Background(), record.Endpoint, record.Issuer, "", 0); err != nil {
		t.Fatalf("MarkReauthRequired: %v", err)
	}
	stored, found, err := store.LoadToken(record.Issuer, record.Endpoint)
	if err != nil || !found {
		t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, err)
	}
	if stored.State != TokenStateReauthRequired {
		t.Fatalf("state = %q, want %q", stored.State, TokenStateReauthRequired)
	}
	if stored.AccessToken != record.AccessToken || stored.RefreshToken != record.RefreshToken {
		t.Fatalf("MarkReauthRequired altered tokens: %+v", stored)
	}
	if !slices.Equal(stored.PendingRequiredScopes, record.PendingRequiredScopes) {
		t.Fatalf("MarkReauthRequired altered pending scopes: %v", stored.PendingRequiredScopes)
	}
	if err := manager.MarkReauthRequired(context.Background(), record.Endpoint, record.Issuer, "", 0); err != nil {
		t.Fatalf("second MarkReauthRequired: %v", err)
	}
	if err := manager.MarkReauthRequired(context.Background(), "https://other.example.test/mcp", record.Issuer, "", 0); err != nil {
		t.Fatalf("MarkReauthRequired for absent record: %v", err)
	}
}

func TestTokenManager_RefreshDispatchClassification(t *testing.T) {
	t.Parallel()

	newManager := func(t *testing.T, client *http.Client) (*TokenManager, *Store) {
		t.Helper()
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveTokenManagerRecord(t, store, record)
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: client,
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		return manager, store
	}

	t.Run("non-nil response without httptrace callbacks is ambiguous", func(t *testing.T) {
		t.Parallel()
		client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadGateway,
				Status:     "502 Bad Gateway",
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("gateway failure body marker")),
				Request:    request,
			}, nil
		})}
		manager, store := newManager(t, client)
		_, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
		if err == nil {
			t.Fatal("Refresh succeeded on an HTTP error response")
		}
		requireAuthErrorKind(t, err, ErrKindReauthRequired)
		if strings.Contains(err.Error(), "gateway failure body marker") {
			t.Fatalf("error leaked response body: %v", err)
		}
		stored, found, loadErr := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if loadErr != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, loadErr)
		}
		if stored.State != TokenStateReauthRequired {
			t.Fatalf("stored state = %q, want %q", stored.State, TokenStateReauthRequired)
		}
	})

	t.Run("partial write trace callbacks are ambiguous", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			notify func(*httptrace.ClientTrace)
		}{
			{
				name: "header field",
				notify: func(trace *httptrace.ClientTrace) {
					if trace.WroteHeaderField != nil {
						trace.WroteHeaderField("Content-Type", []string{"application/x-www-form-urlencoded"})
					}
				},
			},
			{
				name: "wrote headers",
				notify: func(trace *httptrace.ClientTrace) {
					if trace.WroteHeaders != nil {
						trace.WroteHeaders()
					}
				},
			},
			{
				name: "wrote request",
				notify: func(trace *httptrace.ClientTrace) {
					if trace.WroteRequest != nil {
						trace.WroteRequest(httptrace.WroteRequestInfo{})
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
					if trace := httptrace.ContextClientTrace(request.Context()); trace != nil {
						tc.notify(trace)
					}
					return nil, errors.New("connection failed after partial write")
				})}
				manager, store := newManager(t, client)
				_, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
				if err == nil {
					t.Fatal("Refresh succeeded after a partial write failure")
				}
				requireAuthErrorKind(t, err, ErrKindReauthRequired)
				stored, found, loadErr := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
				if loadErr != nil || !found {
					t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, loadErr)
				}
				if stored.State != TokenStateReauthRequired {
					t.Fatalf("stored state = %q, want %q", stored.State, TokenStateReauthRequired)
				}
			})
		}
	})
}

func TestTokenManager_RefreshConfiguredClientMismatch(t *testing.T) {
	t.Parallel()

	newScriptServer := func(t *testing.T) *oauthTestServer {
		t.Helper()
		script := newOAuthScript().handleJSON("/token", tokenManagerSuccessJSON("mismatch-access-token", "mismatch-refresh-token"))
		return startTLSOAuthTestServer(t, script)
	}
	assertMismatch := func(t *testing.T, err error, record TokenRecord) {
		t.Helper()
		if err == nil {
			t.Fatal("Refresh succeeded with a mismatched configured client")
		}
		authErr, ok := errors.AsType[*AuthError](err)
		if !ok {
			t.Fatalf("Refresh mismatch error = %T %v, want *AuthError", err, err)
		}
		if authErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("Refresh mismatch error kind = %q, want %q", authErr.Kind, ErrKindNeedsAuth)
		}
		if authErr.Issuer != record.Issuer || authErr.Resource != record.Resource {
			t.Fatalf("Refresh mismatch error issuer/resource = %q/%q, want %q/%q", authErr.Issuer, authErr.Resource, record.Issuer, record.Resource)
		}
	}

	configs := []struct {
		name string
		cfg  Config
	}{
		{name: "client id mismatch", cfg: Config{ClientID: "different-client"}},
		{name: "client metadata url mismatch", cfg: Config{ClientMetadataURL: "https://client.example.test/metadata.json"}},
	}
	for _, tc := range configs {
		t.Run(tc.name+" on refresh path", func(t *testing.T) {
			t.Parallel()
			server := newScriptServer(t)
			store, _ := newStoreTestRoot(t)
			record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
			saveTokenManagerRecord(t, store, record)
			manager := NewTokenManager(store, ManagerOptions{
				HTTPClient: server.Client,
				Now:        func() time.Time { return tokenManagerTestNow },
			})
			_, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", tc.cfg)
			assertMismatch(t, err, record)
			if requests := server.Requests(); len(requests) != 0 {
				t.Fatalf("token endpoint received %d requests, want 0 on configured client mismatch", len(requests))
			}
			stored, found, loadErr := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
			if loadErr != nil || !found {
				t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, loadErr)
			}
			if stored.State != TokenStateOK || stored.AccessToken != record.AccessToken || stored.RefreshToken != record.RefreshToken {
				t.Fatalf("record mutated on configured client mismatch: %+v", stored)
			}
		})
	}
	for _, tc := range configs {
		t.Run(tc.name+" on reuse path", func(t *testing.T) {
			t.Parallel()
			server := newScriptServer(t)
			store, _ := newStoreTestRoot(t)
			record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
			saveTokenManagerRecord(t, store, record)
			holder, err := store.AcquireTokenLock(context.Background(), record.Issuer, record.Endpoint)
			if err != nil {
				t.Fatalf("AcquireTokenLock: %v", err)
			}
			contended := make(chan struct{})
			var contendOnce sync.Once
			store.onLockContention = func() {
				contendOnce.Do(func() { close(contended) })
			}
			manager := NewTokenManager(store, ManagerOptions{
				HTTPClient: server.Client,
				Now:        func() time.Time { return tokenManagerTestNow },
			})
			results := make(chan tokenManagerRefreshResult, 1)
			go func() {
				updated, refreshErr := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", tc.cfg)
				results <- tokenManagerRefreshResult{record: updated, err: refreshErr}
			}()
			awaitManagerSignal(t, contended, "mismatch refresh lock contention")
			rotatedExpiry := tokenManagerTestNow.Add(time.Hour)
			rotated := record
			rotated.AccessToken = "rotated-access-token"
			rotated.RefreshToken = "rotated-refresh-token"
			rotated.Expiry = &rotatedExpiry
			if err := holder.Save(rotated); err != nil {
				holder.Unlock()
				t.Fatalf("save rotated record: %v", err)
			}
			holder.Unlock()
			result := awaitRefreshResult(t, results)
			assertMismatch(t, result.err, record)
			if requests := server.Requests(); len(requests) != 0 {
				t.Fatalf("token endpoint received %d requests, want 0 on configured client mismatch", len(requests))
			}
			stored, found, loadErr := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
			if loadErr != nil || !found {
				t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, loadErr)
			}
			if stored.State != TokenStateOK || stored.AccessToken != "rotated-access-token" || stored.RefreshToken != "rotated-refresh-token" {
				t.Fatalf("record mutated on reuse mismatch: %+v", stored)
			}
		})
	}

	t.Run("invalid config is rejected before waiting for the lock", func(t *testing.T) {
		t.Parallel()
		server := newScriptServer(t)
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveTokenManagerRecord(t, store, record)
		holder, err := store.AcquireTokenLock(context.Background(), record.Issuer, record.Endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		defer holder.Unlock()
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient:      server.Client,
			Now:             func() time.Time { return tokenManagerTestNow },
			LockWaitTimeout: 50 * time.Millisecond,
		})
		_, err = manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{ClientSecret: "secret-without-client-id"})
		if err == nil {
			t.Fatal("Refresh succeeded with invalid OAuth configuration")
		}
		authErr, ok := errors.AsType[*AuthError](err)
		if !ok || authErr.Kind != ErrKindConfiguration {
			t.Fatalf("invalid config error = %T %v, want configuration *AuthError", err, err)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Refresh waited for the lock before validating config: %v", err)
		}
		if requests := server.Requests(); len(requests) != 0 {
			t.Fatalf("token endpoint received %d requests, want 0 for invalid config", len(requests))
		}
	})
}

func TestTokenManager_ManualCredentialCompatibleWithConfiguredCIMD(t *testing.T) {
	t.Parallel()

	t.Run("cached manual token stays usable for status and refresh when CIMD is configured", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().
			handleJSON("/token", tokenManagerSuccessJSON("manual-refreshed-access", "manual-refreshed-refresh")))
		store, _ := newStoreTestRoot(t)
		manualClient := ClientRecord{
			Version:                 recordVersion,
			Issuer:                  tokenManagerTestIssuer,
			Source:                  ClientSourceManual,
			ClientID:                "manual-client-1",
			ClientSecret:            "manual-secret-1",
			RedirectURI:             tokenManagerTestRedirect,
			TokenEndpointAuthMethod: authMethodClientSecretBasic,
			RevocationAuthMethod:    authMethodClientSecretBasic,
		}
		if err := store.SaveClient(manualClient); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.ClientID = manualClient.ClientID
		record.ClientSource = ClientSourceManual
		record.TokenEndpointAuthMethod = authMethodClientSecretBasic
		saveTokenManagerRecord(t, store, record)

		cimdCfg := Config{ClientMetadataURL: "https://client.example.test/metadata.json"}
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: server.Client,
			Now:        func() time.Time { return tokenManagerTestNow },
		})

		status, err := manager.StatusForConfig(context.Background(), tokenManagerTestEndpoint, cimdCfg)
		if err != nil {
			t.Fatalf("StatusForConfig: %v", err)
		}
		if status.State != AuthStateSignedIn || status.Issuer != tokenManagerTestIssuer {
			t.Fatalf("StatusForConfig = %+v, want signed_in for %q", status, tokenManagerTestIssuer)
		}

		refreshed, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", cimdCfg)
		if err != nil {
			t.Fatalf("Refresh with configured CIMD and manual token: %v", err)
		}
		if refreshed.AccessToken != "manual-refreshed-access" || refreshed.ClientID != manualClient.ClientID || refreshed.ClientSource != ClientSourceManual {
			t.Fatalf("refreshed record = %+v", refreshed)
		}
		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("token requests = %d, want 1", len(requests))
		}
		if id, secret, ok := (&http.Request{Header: requests[0].Header}).BasicAuth(); !ok || id != manualClient.ClientID || secret != manualClient.ClientSecret {
			t.Fatalf("token request BasicAuth = (%q, %q, %v), want manual client credentials", id, secret, ok)
		}
	})

	t.Run("explicit clientId conflicts with manual token and CIMD conflicts with DCR token", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name   string
			source ClientSource
			cfg    Config
		}{
			{name: "explicit clientId vs manual", source: ClientSourceManual, cfg: Config{ClientID: "explicit-client"}},
			{name: "CIMD vs DCR", source: ClientSourceDCR, cfg: Config{ClientMetadataURL: "https://client.example.test/metadata.json"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				server := startTLSOAuthTestServer(t, newOAuthScript().
					handleJSON("/token", tokenManagerSuccessJSON("unexpected-access", "unexpected-refresh")))
				store, _ := newStoreTestRoot(t)
				record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
				record.ClientSource = tc.source
				saveTokenManagerRecord(t, store, record)
				manager := NewTokenManager(store, ManagerOptions{
					HTTPClient: server.Client,
					Now:        func() time.Time { return tokenManagerTestNow },
				})
				status, err := manager.StatusForConfig(context.Background(), tokenManagerTestEndpoint, tc.cfg)
				if err != nil {
					t.Fatalf("StatusForConfig: %v", err)
				}
				if status.State != AuthStateUnsigned {
					t.Fatalf("StatusForConfig = %+v, want unsigned on mismatch", status)
				}
				_, err = manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", tc.cfg)
				requireAuthErrorKind(t, err, ErrKindNeedsAuth)
				if len(server.Requests()) != 0 {
					t.Fatalf("token requests = %d, want 0 on mismatch", len(server.Requests()))
				}
			})
		}
	})
}

func TestTokenManager_RefreshRecoveryAndLockTimeout(t *testing.T) {
	t.Parallel()

	t.Run("crashed refresh_pending marks reauth_required without request", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", tokenManagerSuccessJSON("crashed-access-token", "crashed-refresh-token")))
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.State = TokenStateRefreshPending
		saveTokenManagerRecord(t, store, record)
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: server.Client,
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		_, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
		if err == nil {
			t.Fatal("Refresh succeeded on a crashed refresh_pending record")
		}
		requireAuthErrorKind(t, err, ErrKindReauthRequired)
		if requests := server.Requests(); len(requests) != 0 {
			t.Fatalf("token endpoint received %d requests, want 0 for crashed refresh_pending", len(requests))
		}
		stored, found, loadErr := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if loadErr != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, loadErr)
		}
		if stored.State != TokenStateReauthRequired {
			t.Fatalf("stored state = %q, want %q", stored.State, TokenStateReauthRequired)
		}
		if stored.AccessToken != record.AccessToken || stored.RefreshToken != record.RefreshToken {
			t.Fatalf("crashed pending record tokens changed: %+v", stored)
		}
	})

	t.Run("lock wait timeout is a transient AuthError preserving deadline", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", tokenManagerSuccessJSON("timeout-access-token", "timeout-refresh-token")))
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveTokenManagerRecord(t, store, record)
		holder, err := store.AcquireTokenLock(context.Background(), record.Issuer, record.Endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		defer holder.Unlock()
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient:      server.Client,
			Now:             func() time.Time { return tokenManagerTestNow },
			LockWaitTimeout: 50 * time.Millisecond,
		})
		_, err = manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", Config{})
		if err == nil {
			t.Fatal("Refresh succeeded while the record lock was held")
		}
		authErr, ok := errors.AsType[*AuthError](err)
		if !ok {
			t.Fatalf("lock wait error = %T %v, want *AuthError", err, err)
		}
		if authErr.Kind != ErrKindTransient {
			t.Fatalf("lock wait error kind = %q, want %q", authErr.Kind, ErrKindTransient)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("lock wait error does not preserve context deadline: %v", err)
		}
		if requests := server.Requests(); len(requests) != 0 {
			t.Fatalf("token endpoint received %d requests, want 0 on lock timeout", len(requests))
		}
		stored, found, loadErr := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if loadErr != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, loadErr)
		}
		if stored.State != TokenStateOK || stored.AccessToken != record.AccessToken {
			t.Fatalf("record mutated on lock timeout: %+v", stored)
		}
	})
}

func TestTokenManager_RefreshDedupWithFailedAccessToken(t *testing.T) {
	t.Parallel()
	script := newOAuthScript().handleJSON("/token", tokenManagerSuccessJSON("double-rotated-token", "double-rotated-refresh"))
	server := startTLSOAuthTestServer(t, script)
	store, _ := newStoreTestRoot(t)
	futureExpiry := tokenManagerTestNow.Add(time.Hour)
	record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
	record.AccessToken = "already-rotated-access-token"
	record.RefreshToken = "already-rotated-refresh-token"
	record.Expiry = &futureExpiry
	saveTokenManagerRecord(t, store, record)

	manager := NewTokenManager(store, ManagerOptions{
		HTTPClient: server.Client,
		Now:        func() time.Time { return tokenManagerTestNow },
	})
	// Another caller already completed T1 -> T2 before Refresh was even called.
	reused, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "stale-presented-token", Config{})
	if err != nil {
		t.Fatalf("Refresh with stale failedAccessToken: %v", err)
	}
	if reused.AccessToken != "already-rotated-access-token" || reused.RefreshToken != "already-rotated-refresh-token" {
		t.Fatalf("Refresh returned %+v, want reused already-rotated record", reused)
	}
	if requests := server.Requests(); len(requests) != 0 {
		t.Fatalf("token endpoint received %d requests, want 0 when disk already rotated", len(requests))
	}

	// Calling Refresh with the current on-disk access token still rotates once.
	rotated, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "already-rotated-access-token", Config{})
	if err != nil {
		t.Fatalf("Refresh with current failedAccessToken: %v", err)
	}
	if rotated.AccessToken != "double-rotated-token" {
		t.Fatalf("rotated AccessToken = %q, want double-rotated-token", rotated.AccessToken)
	}
	if requests := server.Requests(); len(requests) != 1 {
		t.Fatalf("token endpoint received %d requests, want 1", len(requests))
	}
}

func TestTokenManager_RefreshExpiredNewerCredentialRefreshesInsteadOfReusing(t *testing.T) {
	t.Parallel()
	script := newOAuthScript().handleJSON("/token", tokenManagerSuccessJSON("fresh-t3-access", "fresh-t3-refresh"))
	server := startTLSOAuthTestServer(t, script)
	store, _ := newStoreTestRoot(t)
	expiredAt := tokenManagerTestNow.Add(-time.Minute)
	record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
	record.AccessToken = "expired-t2-access"
	record.RefreshToken = "valid-r2-refresh"
	record.Expiry = &expiredAt
	saveTokenManagerRecord(t, store, record)

	manager := NewTokenManager(store, ManagerOptions{
		HTTPClient: server.Client,
		Now:        func() time.Time { return tokenManagerTestNow },
	})
	// Stale caller failed with T1 while disk already holds expired T2.
	updated, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "stale-t1-access", Config{})
	if err != nil {
		t.Fatalf("Refresh with stale failedAccessToken and expired T2: %v", err)
	}
	if updated.AccessToken != "fresh-t3-access" || updated.RefreshToken != "fresh-t3-refresh" {
		t.Fatalf("updated record = %+v, want refreshed T3", updated)
	}
	requests := server.Requests()
	if len(requests) != 1 {
		t.Fatalf("token endpoint received %d requests, want 1", len(requests))
	}
	form, err := url.ParseQuery(string(requests[0].Body))
	if err != nil {
		t.Fatalf("parse refresh form: %v", err)
	}
	if form.Get("refresh_token") != "valid-r2-refresh" {
		t.Fatalf("refresh_token = %q, want valid-r2-refresh", form.Get("refresh_token"))
	}
	stored, found, err := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
	if err != nil || !found {
		t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, err)
	}
	if stored.State != TokenStateOK || stored.AccessToken != "fresh-t3-access" {
		t.Fatalf("stored record = %+v, want ok with fresh-t3-access", stored)
	}
}

func TestTokenManager_RefreshMissingClientSecretMarksReauthRequired(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		setup func(t *testing.T, store *Store, tokenEndpoint string) (TokenRecord, Config)
	}{
		{
			name: "cached DCR client replaced for shared issuer",
			setup: func(t *testing.T, store *Store, tokenEndpoint string) (TokenRecord, Config) {
				t.Helper()
				replacement := ClientRecord{
					Version:                 recordVersion,
					Issuer:                  tokenManagerTestIssuer,
					Source:                  ClientSourceDCR,
					ClientID:                "replacement-dcr-client",
					ClientSecret:            "replacement-secret-marker",
					RedirectURI:             tokenManagerTestRedirect,
					TokenEndpointAuthMethod: authMethodClientSecretBasic,
					RevocationAuthMethod:    authMethodClientSecretBasic,
				}
				if err := store.SaveClient(replacement); err != nil {
					t.Fatalf("SaveClient: %v", err)
				}
				record := tokenManagerTestRecord(tokenEndpoint, tokenManagerTestIssuer, tokenManagerTestEndpoint)
				record.ClientID = "original-dcr-client"
				record.ClientSource = ClientSourceDCR
				record.TokenEndpointAuthMethod = authMethodClientSecretBasic
				return record, Config{}
			},
		},
		{
			name: "cached manual client deleted for shared issuer",
			setup: func(t *testing.T, _ *Store, tokenEndpoint string) (TokenRecord, Config) {
				t.Helper()
				record := tokenManagerTestRecord(tokenEndpoint, tokenManagerTestIssuer, tokenManagerTestEndpoint)
				record.ClientID = "manual-confidential-client"
				record.ClientSource = ClientSourceManual
				record.TokenEndpointAuthMethod = authMethodClientSecretPost
				return record, Config{}
			},
		},
		{
			name: "configured client secret removed",
			setup: func(t *testing.T, _ *Store, tokenEndpoint string) (TokenRecord, Config) {
				t.Helper()
				record := tokenManagerTestRecord(tokenEndpoint, tokenManagerTestIssuer, tokenManagerTestEndpoint)
				record.ClientID = "config-confidential-client"
				record.ClientSource = ClientSourceConfig
				record.TokenEndpointAuthMethod = authMethodClientSecretBasic
				return record, Config{ClientID: "config-confidential-client"}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			script := newOAuthScript().handleJSON("/token", tokenManagerSuccessJSON("never-access", "never-refresh"))
			server := startTLSOAuthTestServer(t, script)
			store, _ := newStoreTestRoot(t)
			record, cfg := tc.setup(t, store, server.URL+"/token")
			saveTokenManagerRecord(t, store, record)

			manager := NewTokenManager(store, ManagerOptions{
				HTTPClient: server.Client,
				Now:        func() time.Time { return tokenManagerTestNow },
			})
			_, err := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, "", cfg)
			requireAuthErrorKind(t, err, ErrKindReauthRequired)
			if requests := server.Requests(); len(requests) != 0 {
				t.Fatalf("token endpoint received %d requests, want 0", len(requests))
			}
			stored, found, loadErr := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
			if loadErr != nil || !found {
				t.Fatalf("LoadToken = %+v, found=%v, err=%v", stored, found, loadErr)
			}
			if stored.State != TokenStateReauthRequired {
				t.Fatalf("stored state = %q, want %q", stored.State, TokenStateReauthRequired)
			}
		})
	}
}

func TestTokenManager_MarkReauthRequiredConditional(t *testing.T) {
	t.Parallel()
	store, _ := newStoreTestRoot(t)
	record := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
	record.AccessToken = "token-v2"
	record.SignInGeneration = 2
	saveTokenManagerRecord(t, store, record)
	manager := NewTokenManager(store, ManagerOptions{})

	// Different access token is left untouched.
	if err := manager.MarkReauthRequired(context.Background(), record.Endpoint, record.Issuer, "token-v1", 2); err != nil {
		t.Fatalf("MarkReauthRequired(different token): %v", err)
	}
	stored, found, err := store.LoadToken(record.Issuer, record.Endpoint)
	if err != nil || !found || stored.State != TokenStateOK {
		t.Fatalf("after different token: stored=(%+v, found=%v, err=%v), want ok", stored, found, err)
	}

	// Older sign-in generation is left untouched even if token string matched.
	if err := manager.MarkReauthRequired(context.Background(), record.Endpoint, record.Issuer, "token-v2", 1); err != nil {
		t.Fatalf("MarkReauthRequired(older generation): %v", err)
	}
	stored, found, err = store.LoadToken(record.Issuer, record.Endpoint)
	if err != nil || !found || stored.State != TokenStateOK {
		t.Fatalf("after older generation: stored=(%+v, found=%v, err=%v), want ok", stored, found, err)
	}

	// Matching token and generation transitions to reauth_required.
	if err := manager.MarkReauthRequired(context.Background(), record.Endpoint, record.Issuer, "token-v2", 2); err != nil {
		t.Fatalf("MarkReauthRequired(matching): %v", err)
	}
	stored, found, err = store.LoadToken(record.Issuer, record.Endpoint)
	if err != nil || !found || stored.State != TokenStateReauthRequired {
		t.Fatalf("after matching mark: stored=(%+v, found=%v, err=%v), want reauth_required", stored, found, err)
	}
}

func TestTokenManager_AddPendingScopesForCredential(t *testing.T) {
	t.Parallel()
	store, _ := newStoreTestRoot(t)
	record := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
	record.AccessToken = "account-b-access"
	record.SignInGeneration = 2
	record.RequestedScopes = []string{"files:read", "files:write"}
	record.GrantedScopes = []string{"files:read"}
	record.PendingRequiredScopes = nil
	record.DeniedScopeSets = nil
	saveTokenManagerRecord(t, store, record)
	manager := NewTokenManager(store, ManagerOptions{})

	// Stale access token from account A must not add pending or denied scopes to B.
	_, applied, err := manager.AddPendingScopesForCredential(context.Background(), record.Endpoint, record.Issuer, "account-a-access", 2, []string{"files:write"})
	if err != nil {
		t.Fatalf("AddPendingScopesForCredential(stale token): %v", err)
	}
	if applied {
		t.Fatal("stale access token unexpectedly applied pending scopes")
	}
	stored, found, err := store.LoadToken(record.Issuer, record.Endpoint)
	if err != nil || !found {
		t.Fatalf("LoadToken = (%+v, found=%v, err=%v)", stored, found, err)
	}
	if len(stored.PendingRequiredScopes) != 0 || len(stored.DeniedScopeSets) != 0 {
		t.Fatalf("stale access token contaminated B's grant: pending=%v denied=%v", stored.PendingRequiredScopes, stored.DeniedScopeSets)
	}

	// Stale sign-in generation must not add pending or denied scopes to B.
	_, applied, err = manager.AddPendingScopesForCredential(context.Background(), record.Endpoint, record.Issuer, "account-b-access", 1, []string{"files:write"})
	if err != nil {
		t.Fatalf("AddPendingScopesForCredential(stale generation): %v", err)
	}
	if applied {
		t.Fatal("stale sign-in generation unexpectedly applied pending scopes")
	}
	stored, found, err = store.LoadToken(record.Issuer, record.Endpoint)
	if err != nil || !found {
		t.Fatalf("LoadToken = (%+v, found=%v, err=%v)", stored, found, err)
	}
	if len(stored.PendingRequiredScopes) != 0 || len(stored.DeniedScopeSets) != 0 {
		t.Fatalf("stale generation contaminated B's grant: pending=%v denied=%v", stored.PendingRequiredScopes, stored.DeniedScopeSets)
	}

	// Matching token and sign-in generation records both pending and persistent denied scopes.
	updated, applied, err := manager.AddPendingScopesForCredential(context.Background(), record.Endpoint, record.Issuer, "account-b-access", 2, []string{"files:write"})
	if err != nil {
		t.Fatalf("AddPendingScopesForCredential(matching): %v", err)
	}
	if !applied {
		t.Fatal("matching credential did not apply pending scopes")
	}
	if !slices.Equal(updated.PendingRequiredScopes, []string{"files:write"}) {
		t.Fatalf("PendingRequiredScopes = %v, want [files:write]", updated.PendingRequiredScopes)
	}
	if len(updated.DeniedScopeSets) != 1 || !slices.Equal(updated.DeniedScopeSets[0], []string{"files:write"}) {
		t.Fatalf("DeniedScopeSets = %v, want [[files:write]]", updated.DeniedScopeSets)
	}

	// After logout removes the record, stale 403 returns needs_auth and applied=false.
	if _, err := manager.Logout(context.Background(), record.Endpoint); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	_, applied, err = manager.AddPendingScopesForCredential(context.Background(), record.Endpoint, record.Issuer, "account-b-access", 2, []string{"files:write"})
	if applied {
		t.Fatal("logged-out credential unexpectedly applied pending scopes")
	}
	requireAuthErrorKind(t, err, ErrKindNeedsAuth)
}

func TestTokenManager_RefreshWaitsForClientLockDuringSecretRotation(t *testing.T) {
	t.Parallel()

	t.Run("concurrent manual client secret rotation waits for client lock and avoids reauth_required", func(t *testing.T) {
		t.Parallel()
		const (
			clientID     = "manual-rotating-client"
			staleSecret  = "stale-manual-secret-marker"
			newSecret    = "rotated-manual-secret-marker"
			freshAccess  = "rotated-access-token"
			freshRefresh = "rotated-refresh-token"
		)
		var (
			reqMu       sync.Mutex
			seenSecrets []string
		)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/token" {
				http.NotFound(w, r)
				return
			}
			id, secret, ok := r.BasicAuth()
			reqMu.Lock()
			seenSecrets = append(seenSecrets, secret)
			reqMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if !ok || id != clientID || secret != newSecret {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(tokenManagerSuccessJSON(freshAccess, freshRefresh))
		}))
		t.Cleanup(srv.Close)

		store, _ := newStoreTestRoot(t)
		staleClient := ClientRecord{
			Version:                 recordVersion,
			Issuer:                  tokenManagerTestIssuer,
			Source:                  ClientSourceManual,
			ClientID:                clientID,
			ClientSecret:            staleSecret,
			RedirectURI:             tokenManagerTestRedirect,
			TokenEndpointAuthMethod: authMethodClientSecretBasic,
			RevocationAuthMethod:    authMethodClientSecretBasic,
		}
		if err := store.SaveClient(staleClient); err != nil {
			t.Fatalf("SaveClient(stale): %v", err)
		}
		record := tokenManagerTestRecord(srv.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.ClientID = clientID
		record.ClientSource = ClientSourceManual
		record.TokenEndpointAuthMethod = authMethodClientSecretBasic
		saveTokenManagerRecord(t, store, record)

		holder, err := store.AcquireClientLock(context.Background(), tokenManagerTestIssuer, tokenManagerTestRedirect)
		if err != nil {
			t.Fatalf("AcquireClientLock: %v", err)
		}
		defer holder.Unlock()

		contended := make(chan struct{})
		var contendOnce sync.Once
		store.onLockContention = func() { contendOnce.Do(func() { close(contended) }) }

		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: srv.Client(),
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		type refreshRes struct {
			rec TokenRecord
			err error
		}
		done := make(chan refreshRes, 1)
		go func() {
			rec, refreshErr := manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, record.AccessToken, Config{})
			done <- refreshRes{rec: rec, err: refreshErr}
		}()

		select {
		case <-contended:
		case res := <-done:
			t.Fatalf("Refresh completed without contending on per-issuer client lock: rec=%+v err=%v", res.rec, res.err)
		case <-time.After(5 * time.Second):
			t.Fatal("Refresh neither contended on per-issuer client lock nor returned")
		}

		rotatedClient := staleClient
		rotatedClient.ClientSecret = newSecret
		if err := holder.Save(rotatedClient); err != nil {
			t.Fatalf("holder.Save(rotated): %v", err)
		}
		holder.Unlock()

		res := <-done
		if res.err != nil {
			t.Fatalf("Refresh after client secret rotation failed: %v", res.err)
		}
		if res.rec.AccessToken != freshAccess || res.rec.State != TokenStateOK {
			t.Fatalf("refreshed record = %+v, want ok with %q", res.rec, freshAccess)
		}
		reqMu.Lock()
		gotSecrets := slices.Clone(seenSecrets)
		reqMu.Unlock()
		if !slices.Equal(gotSecrets, []string{newSecret}) {
			t.Fatalf("token endpoint saw client secrets %v, want [%s]", gotSecrets, newSecret)
		}
		stored, found, loadErr := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if loadErr != nil || !found || stored.State != TokenStateOK {
			t.Fatalf("stored token = (%+v, found=%v, err=%v), want ok", stored, found, loadErr)
		}
	})

	t.Run("client lock wait timeout returns transient AuthError preserving deadline without marking reauth_required", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", tokenManagerSuccessJSON("unused-access", "unused-refresh")))
		store, _ := newStoreTestRoot(t)
		clientRec := ClientRecord{
			Version:                 recordVersion,
			Issuer:                  tokenManagerTestIssuer,
			Source:                  ClientSourceManual,
			ClientID:                "manual-timeout-client",
			ClientSecret:            "manual-timeout-secret-marker",
			RedirectURI:             tokenManagerTestRedirect,
			TokenEndpointAuthMethod: authMethodClientSecretBasic,
			RevocationAuthMethod:    authMethodClientSecretBasic,
		}
		if err := store.SaveClient(clientRec); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		record := tokenManagerTestRecord(server.URL+"/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.ClientID = clientRec.ClientID
		record.ClientSource = ClientSourceManual
		record.TokenEndpointAuthMethod = authMethodClientSecretBasic
		saveTokenManagerRecord(t, store, record)

		holder, err := store.AcquireClientLock(context.Background(), tokenManagerTestIssuer, tokenManagerTestRedirect)
		if err != nil {
			t.Fatalf("AcquireClientLock: %v", err)
		}
		defer holder.Unlock()

		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient:      server.Client,
			Now:             func() time.Time { return tokenManagerTestNow },
			LockWaitTimeout: 50 * time.Millisecond,
		})
		_, err = manager.Refresh(context.Background(), tokenManagerTestEndpoint, tokenManagerTestIssuer, record.AccessToken, Config{})
		authErr := requireAuthErrorKind(t, err, ErrKindTransient)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("client lock timeout error does not wrap DeadlineExceeded: %v", err)
		}
		if strings.Contains(authErr.Error(), clientRec.ClientSecret) {
			t.Fatalf("client lock timeout error leaked client secret: %v", authErr)
		}
		if got := len(server.Requests()); got != 0 {
			t.Fatalf("token endpoint received %d requests on client lock timeout, want 0", got)
		}
		stored, found, loadErr := store.LoadToken(tokenManagerTestIssuer, tokenManagerTestEndpoint)
		if loadErr != nil || !found || stored.State != TokenStateOK {
			t.Fatalf("stored token mutated on client lock timeout: (%+v, found=%v, err=%v)", stored, found, loadErr)
		}
	})
}

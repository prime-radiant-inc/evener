package mcpauth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAuthenticator_Late401AndRotationGuards(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name            string
		mutateUnderLock func(holderLock *TokenLock, recA TokenRecord) error
	}{
		{
			name: "late 401 refresh ErrKindNeedsAuth after logout does not resurrect challenge or stamp fingerprint",
			mutateUnderLock: func(holderLock *TokenLock, _ TokenRecord) error {
				return holderLock.Delete()
			},
		},
		{
			name: "late 401 refresh ErrKindNeedsAuth after same-issuer switch does not stamp B fingerprint or write challenge",
			mutateUnderLock: func(holderLock *TokenLock, recA TokenRecord) error {
				recB := recA
				recB.AccessToken = "token-b"
				recB.RefreshToken = "refresh-b"
				recB.SignInID = "signin-b"
				recB.SignInGeneration = 1
				return holderLock.Save(recB)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			server, script := newTransportOAuthServer(t)
			endpoint := server.URL + "/mcp"
			transportScriptMetadata(script, server, endpoint, server.URL)
			script.handle("/mcp",
				transportChallengeResponse(server.URL+"/prm", "", "files:read"),
				transportOKResponse(),
				transportChallengeResponse(server.URL+"/prm", "invalid_token", "files:read"),
			)
			cfg := transportTestConfig()
			recA := seedTransportToken(t, store, server.URL, endpoint, "token-a", "refresh-a")
			recA.SignInID = "signin-a"
			saveStoreTestToken(t, store, recA)

			auth := NewAuthenticator(store, server.Client)
			client, err := auth.NewHTTPClient(server.Client, endpoint, cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			transportWarmUp(t, client, endpoint)

			// Hold the token lock so the 401 refresh enters refreshAndRetry with
			// matchedBefore=true, then mutate A and delete the challenge before unlocking.
			holderLock, err := store.AcquireTokenLock(context.Background(), server.URL, endpoint)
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
			if err := tc.mutateUnderLock(holderLock, recA); err != nil {
				holderLock.Unlock()
				t.Fatalf("mutateUnderLock: %v", err)
			}
			if err := store.DeleteChallenge(endpoint); err != nil {
				holderLock.Unlock()
				t.Fatalf("DeleteChallenge: %v", err)
			}
			postMutateFP, err := store.CredentialFingerprint(endpoint)
			if err != nil {
				holderLock.Unlock()
				t.Fatalf("CredentialFingerprint: %v", err)
			}
			holderLock.Unlock()

			requireAuthErrorKind(t, <-errCh, ErrKindNeedsAuth)
			if ch, found, chErr := store.LoadChallenge(endpoint); chErr != nil || found {
				t.Fatalf("late 401 wrote challenge: (%+v, found=%v, err=%v)", ch, found, chErr)
			}
			if clientBoundFingerprint(t, client) == postMutateFP {
				t.Fatalf("late 401 stamped post-mutation fingerprint %q on A's transport", postMutateFP)
			}
		})
	}

	t.Run("same-sign-in cross-process rotation preserves 403 pending and denied scopes and challenge", func(t *testing.T) {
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
		)
		cfg := transportTestConfig()
		rec := seedTransportToken(t, store, server.URL, endpoint, "token-v1", "refresh-v1")
		rec.SignInID = "signin-same"
		rec.SignInGeneration = 1
		rec.RequestedScopes = []string{"files:read", "files:write"}
		rec.GrantedScopes = []string{"files:read"}
		saveStoreTestToken(t, store, rec)

		auth := NewAuthenticator(store, server.Client)
		client, err := auth.NewHTTPClient(server.Client, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		transportWarmUp(t, client, endpoint)

		errCh := make(chan error, 1)
		go func() {
			resp, reqErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			errCh <- reqErr
		}()
		<-held.Held()

		// Another process rotates token within the SAME sign-in before the 403 arrives.
		rotated := rec
		rotated.AccessToken = "token-v2"
		rotated.RefreshToken = "refresh-v2"
		saveStoreTestToken(t, store, rotated)
		held.Release()

		reqErr := <-errCh
		requireAuthErrorKind(t, reqErr, ErrKindInsufficientScope)

		stored, found, err := store.LoadToken(server.URL, endpoint)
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
		lastFP := clientBoundFingerprint(t, client)
		if lastFP != wantFP {
			t.Fatalf("bound fingerprint = %q, want updated %q after same-sign-in rotation + 403", lastFP, wantFP)
		}
	})

	t.Run("non-replayable 401 after logout or switch does not resurrect challenge or stamp fingerprint", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		script := newOAuthScript()
		server, held := newHeldScriptedOAuthServer(t, script, "/mcp", 3)
		endpoint := server.URL + "/mcp"
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportChallengeResponse(server.URL+"/prm", "invalid_token", "files:read"),
		)
		cfg := transportTestConfig()
		recA := seedTransportToken(t, store, server.URL, endpoint, "token-a", "refresh-a")
		recA.SignInID = "signin-nonreplay-a"
		saveStoreTestToken(t, store, recA)

		auth := NewAuthenticator(store, server.Client)
		client, err := auth.NewHTTPClient(server.Client, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		transportWarmUp(t, client, endpoint)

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
		<-held.Held()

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
		held.Release()

		reqErr := <-errCh
		requireAuthErrorKind(t, reqErr, ErrKindNeedsAuth)
		if ch, found, chErr := store.LoadChallenge(endpoint); chErr != nil || found {
			t.Fatalf("non-replayable 401 after switch wrote challenge: (%+v, found=%v, err=%v)", ch, found, chErr)
		}
		lastFP := clientBoundFingerprint(t, client)
		if lastFP == fpB {
			t.Fatalf("non-replayable 401 after switch stamped B's fingerprint %q", fpB)
		}
	})

	t.Run("abandoned refresh failing after logout does not resurrect challenge or stamp fingerprint", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		script := newOAuthScript()
		server, held := newHeldScriptedOAuthServer(t, script, "/token", 1)
		endpoint := server.URL + "/mcp"
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, server.URL))
		script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadata(server.URL))
		script.handle("/token", oauthScriptResponse{
			Status: http.StatusBadRequest,
			JSON:   map[string]any{"error": "invalid_grant"},
		})
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportChallengeResponse(server.URL+"/prm", "invalid_token", "files:read"),
		)
		cfg := transportTestConfig()
		recA := seedTransportToken(t, store, server.URL, endpoint, "token-a", "refresh-a")
		recA.SignInID = "signin-abandoned-a"
		saveStoreTestToken(t, store, recA)

		auth := NewAuthenticator(store, server.Client)
		// The abandoned refresh reads this clock between deciding to record its
		// challenge and taking the challenge lock. The sign-out lands there.
		var refreshFailed, signedOut atomic.Bool
		auth.Now = func() time.Time {
			if refreshFailed.Load() && signedOut.CompareAndSwap(false, true) {
				if _, err := NewTokenManager(store, ManagerOptions{HTTPClient: server.Client}).Logout(context.Background(), endpoint); err != nil {
					t.Errorf("Logout: %v", err)
				}
			}
			return transportTestNow
		}
		t.Cleanup(func() { _ = auth.WaitPendingRefreshes(context.Background()) })
		client, err := auth.NewHTTPClient(server.Client, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		transportWarmUp(t, client, endpoint)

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
		<-held.Held()
		// Cancel the caller request while /token is dispatched so the refresh
		// enters the abandoned branch.
		cancelReq()
		<-errCh

		refreshFailed.Store(true)
		held.Release()
		if err := auth.WaitPendingRefreshes(context.Background()); err != nil {
			t.Fatalf("WaitPendingRefreshes: %v", err)
		}
		if !signedOut.Load() {
			t.Fatal("the abandoned refresh never reached its challenge record")
		}
		if stored, found, err := store.LoadToken(server.URL, endpoint); err != nil || found {
			t.Fatalf("token after logout = (%+v, found=%v, err=%v), want none", stored, found, err)
		}
		if ch, found, err := store.LoadChallenge(endpoint); err != nil || found {
			t.Fatalf("abandoned refresh recorded a challenge after logout: (%+v, found=%v, err=%v)", ch, found, err)
		}
		signedOutFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint: %v", err)
		}
		if got := clientBoundFingerprint(t, client); got == signedOutFP {
			t.Fatalf("abandoned refresh stamped the signed-out fingerprint %q", got)
		}
	})
}

func TestStore_ChallengeLockSerializesConcurrentMergesAndErrPublished(t *testing.T) {
	t.Parallel()

	t.Run("concurrent recordChallenge merges preserve scopes from both writers under challenge lock", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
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
		store := newTestStore(t)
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

func TestAuthenticator_SameSignInRotationAdoptedBeforeSend(t *testing.T) {
	t.Parallel()

	future := transportTestNow.Add(time.Hour)
	cases := []struct {
		name   string
		method string
		expiry *time.Time
	}{
		{name: "DELETE adopts rotated unexpired same-sign-in token", method: http.MethodDelete, expiry: &future},
		{name: "GET adopts rotated unexpired same-sign-in token", method: http.MethodGet, expiry: &future},
		{name: "POST adopts rotated unexpired same-sign-in token", method: http.MethodPost, expiry: &future},
		{name: "GET adopts rotated same-sign-in token with no expiry", method: http.MethodGet},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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

			rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "token-v1", "refresh-v1")
			rec.SignInID = "signin-adopt-1"
			rec.SignInGeneration = 1
			rec.Expiry = tc.expiry
			saveStoreTestToken(t, store, rec)

			auth := NewAuthenticator(store, oauthServer.Client)
			auth.Now = func() time.Time { return transportTestNow }
			client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			transportWarmUp(t, client, endpoint)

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
			if tc.method == http.MethodPost {
				body = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
			}
			req, err := http.NewRequestWithContext(context.Background(), tc.method, endpoint, body)
			if err != nil {
				t.Fatalf("NewRequest(%s): %v", tc.method, err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("%s after same-sign-in rotation failed: %v", tc.method, err)
			}
			if resp.StatusCode != http.StatusOK {
				closeResponse(resp)
				t.Fatalf("%s status = %d, want 200", tc.method, resp.StatusCode)
			}
			transportReadAllAndClose(t, resp)

			mcpReqs := oauthServer.RequestsAt("/mcp")
			if len(mcpReqs) != 1 {
				t.Fatalf("%s /mcp requests = %d, want 1 (adopted rotated token before send)", tc.method, len(mcpReqs))
			}
			if got := mcpReqs[0].Header.Get("Authorization"); got != "Bearer token-v2" {
				t.Fatalf("%s Authorization = %q, want %q", tc.method, got, "Bearer token-v2")
			}
			if lastFP := clientBoundFingerprint(t, client); lastFP != wantFP {
				t.Fatalf("%s bound fingerprint = %q, want rotated %q", tc.method, lastFP, wantFP)
			}
		})
	}
}

func TestAuthenticator_ResolveColdSelectionDoesNotWaitOnSlowLaterIssuer(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	script := newOAuthScript()
	server, _ := newHeldScriptedOAuthServer(t, script, "/.well-known/oauth-authorization-server/issuer-b", 1)
	issuerA := server.URL + "/issuer-a"
	issuerB := server.URL + "/issuer-b"
	endpoint := server.URL + "/mcp"
	script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, issuerA, issuerB))
	script.handleJSON("/.well-known/oauth-authorization-server/issuer-a", flowTestAuthMetadata(issuerA, func(meta map[string]any) {
		meta["authorization_endpoint"] = issuerA + "/authorize"
		meta["token_endpoint"] = issuerA + "/token"
	}))
	script.handle("/.well-known/oauth-authorization-server/issuer-b", oauthScriptResponse{Status: http.StatusGatewayTimeout})
	script.handle("/mcp",
		transportChallengeResponse(server.URL+"/prm", "", "files:read"),
		transportOKResponse(),
	)

	seedTransportToken(t, store, issuerA, endpoint, "token-issuer-a", "refresh-a")
	auth := NewAuthenticator(store, server.Client)
	client, err := auth.NewHTTPClient(server.Client, endpoint, transportTestConfig(), ClientOptions{})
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
	mcpReqs := server.RequestsAt("/mcp")
	if len(mcpReqs) != 2 || mcpReqs[1].Header.Get("Authorization") != "Bearer token-issuer-a" {
		t.Fatalf("/mcp requests = %+v, want anonymous challenge then Bearer token-issuer-a retry", mcpReqs)
	}
	if got := len(server.RequestsAt("/.well-known/oauth-authorization-server/issuer-b")); got != 0 {
		t.Fatalf("slow later issuer metadata requests = %d, want 0", got)
	}
}

func TestAuthenticator_ChallengeScopesValidatedAndBounded(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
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
	authErr := requireAuthErrorKind(t, err, ErrKindNeedsAuth)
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
		store := newTestStore(t)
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
		transportWarmUp(t, client, endpoint)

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
		authErr := requireAuthErrorKind(t, err403, ErrKindInsufficientScope)
		if !slices.Equal(authErr.Scopes, []string{"files:write"}) {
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
		reqs := oauthServer.RequestsAt("/mcp")
		if len(reqs) != 1 || reqs[0].Header.Get("Authorization") != "Bearer token-live" {
			t.Fatalf("granted call /mcp requests = %+v, want 1 with Bearer token-live", reqs)
		}
	})

	t.Run("storage error does not clear live credential for subsequent granted calls", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()
		server, script := newTransportOAuthServer(t)
		endpoint := server.URL + "/mcp"
		transportScriptMetadata(script, server, endpoint, server.URL)
		script.handle("/mcp",
			transportChallengeResponse(server.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportForbiddenResponse(server.URL+"/prm", "insufficient_scope", "files:write"),
			transportOKResponse(),
			oauthScriptResponse{Status: http.StatusInternalServerError},
		)
		tokenPath := store.tokenPath(server.URL, endpoint)
		rec := seedTransportToken(t, store, server.URL, endpoint, "token-live-2", "refresh-live-2")
		rec.SignInID = "signin-live-2"
		saveStoreTestToken(t, store, rec)

		baseTransport := server.Client.Transport
		var mcpCalls atomic.Int32
		wrappedClient := *server.Client
		wrappedClient.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			resp, err := baseTransport.RoundTrip(request)
			if err == nil && request.URL.Path == "/mcp" && mcpCalls.Add(1) == 3 {
				// Inject a storage error specifically while handlePresentedInsufficientScope runs
				// (checked in Go via perm&0o077 regardless of euid).
				if err := os.Chmod(tokenPath, 0o644); err != nil {
					t.Errorf("Chmod(0644): %v", err)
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

		resp403, err403 := client.Get(endpoint)
		if resp403 != nil {
			closeResponse(resp403)
		}
		if err := os.Chmod(tokenPath, 0o600); err != nil {
			t.Fatalf("Chmod(0600): %v", err)
		}
		authErr := requireAuthErrorKind(t, err403, ErrKindInsufficientScope)
		if !slices.Equal(authErr.Scopes, []string{"files:write"}) {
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
		mcpReqs := server.RequestsAt("/mcp")
		lastAuth := ""
		if len(mcpReqs) > 0 {
			lastAuth = mcpReqs[len(mcpReqs)-1].Header.Get("Authorization")
		}
		if got := lastAuth; got != "Bearer token-live-2" || mcpCalls.Load() != 4 {
			t.Fatalf("granted call lastAuth = %q calls = %d, want Bearer token-live-2 and 4 calls", got, mcpCalls.Load())
		}
	})
}

func TestAuthenticator_ColdSelectionExpiredNonRefreshable(t *testing.T) {
	t.Parallel()

	t.Run("multi-issuer skips expired non-refreshable and refreshes next advertised issuer", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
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
		mcpReqs := oauthServer.RequestsAt("/mcp")
		if len(mcpReqs) != 2 || mcpReqs[1].Header.Get("Authorization") != "Bearer token-b-refreshed" {
			t.Fatalf("/mcp requests = %+v, want retry with Bearer token-b-refreshed", mcpReqs)
		}
		if gotA := oauthServer.RequestsAt("/issuer-a/token"); len(gotA) != 0 {
			t.Fatalf("issuer-a token requests = %d, want 0", len(gotA))
		}
	})

	t.Run("non-replayable cold request with expired non-refreshable token reports reauth_required", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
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
		authErr := requireAuthErrorKind(t, err, ErrKindReauthRequired)
		if authErr.Issuer != issuer {
			t.Fatalf("error issuer = %q, want %q", authErr.Issuer, issuer)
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
				store := newTestStore(t)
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
				requireAuthErrorKind(t, secondErr)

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
		store := newTestStore(t)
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

	for _, tc := range []struct {
		name           string
		issuerAPlain   bool
		seedB          bool
		wantOK         bool
		wantErrKind    AuthErrorKind
		wantErrIssuerB bool
		wantAuth       string
	}{
		{
			name:        "usable stored token issuer transient AS metadata returns transient not other issuer needs_auth",
			wantErrKind: ErrKindTransient,
		},
		{
			name:     "later usable stored issuer succeeds when earlier stored issuer metadata fails transiently",
			seedB:    true,
			wantOK:   true,
			wantAuth: "Bearer usable-token-b",
		},
		{
			name:           "terminal config error on stored issuer metadata still falls back to healthy issuer needs_auth",
			issuerAPlain:   true,
			wantErrKind:    ErrKindNeedsAuth,
			wantErrIssuerB: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			cfg := transportTestConfig()
			server, script := newTransportOAuthServer(t)
			issuerA := server.URL + "/issuer-a"
			issuerB := server.URL + "/issuer-b"
			endpoint := server.URL + "/mcp"
			if tc.issuerAPlain {
				meta := oauthAuthServerMetadataAt(issuerA, issuerA)
				meta["code_challenge_methods_supported"] = []string{"plain"}
				script.handleJSON("/.well-known/oauth-authorization-server/issuer-a", meta)
			} else {
				script.handle("/.well-known/oauth-authorization-server/issuer-a", oauthScriptResponse{Status: http.StatusServiceUnavailable})
			}
			script.handleJSON("/.well-known/oauth-authorization-server/issuer-b", oauthAuthServerMetadataAt(issuerB, issuerB))
			script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, issuerA, issuerB))
			script.handle("/mcp",
				transportChallengeResponse(server.URL+"/prm", "", "files:read"),
				transportOKResponse(),
			)

			seedTransportToken(t, store, issuerA, endpoint, "usable-token-a", "refresh-a")
			if tc.seedB {
				seedTransportToken(t, store, issuerB, endpoint, "usable-token-b", "refresh-b")
			}
			client := transportNewClient(t, store, server.Client, endpoint, cfg)

			resp, err := client.Get(endpoint)
			if tc.wantOK {
				if err != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("GET with usable issuer B = (%v, %v), want 200 OK", resp, err)
				}
				transportReadAllAndClose(t, resp)
				mcpReqs := server.RequestsAt("/mcp")
				if len(mcpReqs) != 2 || mcpReqs[1].Header.Get("Authorization") != tc.wantAuth {
					t.Fatalf("/mcp requests = %+v, want challenge then %q", mcpReqs, tc.wantAuth)
				}
				return
			}
			if resp != nil {
				closeResponse(resp)
			}
			authErr := requireAuthErrorKind(t, err, tc.wantErrKind)
			if mcpReqs := server.RequestsAt("/mcp"); len(mcpReqs) > 1 && mcpReqs[1].Header.Get("Authorization") != tc.wantAuth {
				t.Fatalf("/mcp retry Authorization = %q, want %q", mcpReqs[1].Header.Get("Authorization"), tc.wantAuth)
			}
			wantIss := issuerA
			if tc.wantErrIssuerB {
				wantIss = issuerB
			}
			if authErr.Issuer != wantIss {
				t.Fatalf("error issuer = %q, want %q", authErr.Issuer, wantIss)
			}
			if tc.wantErrKind == ErrKindTransient {
				if rec := loadStoredTokenRecord(t, store, issuerA, endpoint); rec.State != TokenStateOK {
					t.Fatalf("stored token A = %+v, want intact TokenStateOK", rec)
				}
			}
		})
	}
}

func TestAuthenticator_WarmRoundTripProactiveExpiryHandling(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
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
	transportWarmUp(t, client, endpoint)

	clockMu.Lock()
	currentNow = now.Add(2 * time.Hour)
	clockMu.Unlock()
	oauthServer.ResetRequests()

	resp, err := client.Get(endpoint)
	if resp != nil {
		closeResponse(resp)
	}
	requireAuthErrorKind(t, err, ErrKindReauthRequired)
	if mcpReqs := oauthServer.RequestsAt("/mcp"); len(mcpReqs) != 0 {
		t.Fatalf("warm GET transmitted expired non-refreshable token %d time(s) (auth=%q), want 0", len(mcpReqs), mcpReqs[0].Header.Get("Authorization"))
	}
	updated, found, loadErr := store.LoadToken(oauthServer.URL, endpoint)
	if loadErr != nil || !found || updated.State != TokenStateReauthRequired {
		t.Fatalf("stored record after expired non-refreshable refusal = (%+v, %v, %v), want TokenStateReauthRequired", updated, found, loadErr)
	}
}

func TestAuthenticator_ColdSelectionTriesLaterUsableIssuerOnRefreshPendingReconcileError(t *testing.T) {
	t.Parallel()

	store := newTestStore(t)
	cfg := transportTestConfig()
	server, script := newTransportOAuthServer(t)
	issuerA := server.URL + "/issuer-a"
	issuerB := server.URL + "/issuer-b"
	endpoint := server.URL + "/mcp"
	script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, issuerA, issuerB))
	script.handleJSON("/.well-known/oauth-authorization-server/issuer-a", flowTestAuthMetadata(issuerA, func(meta map[string]any) {
		meta["authorization_endpoint"] = issuerA + "/authorize"
		meta["token_endpoint"] = issuerA + "/token"
	}))
	script.handleJSON("/.well-known/oauth-authorization-server/issuer-b", flowTestAuthMetadata(issuerB, func(meta map[string]any) {
		meta["authorization_endpoint"] = issuerB + "/authorize"
		meta["token_endpoint"] = issuerB + "/token"
	}))
	script.handle("/mcp",
		transportChallengeResponse(server.URL+"/prm", "", ""),
		transportOKResponse(),
	)

	recA := seedTransportToken(t, store, issuerA, endpoint, "pending-a", "refresh-a")
	recA.State = TokenStateRefreshPending
	saveStoreTestToken(t, store, recA)
	seedTransportToken(t, store, issuerB, endpoint, "usable-issuer-b", "refresh-b")

	// Hold issuer A's token lock so reconcileColdRefreshPending hits LockWaitTimeout.
	holder, err := store.AcquireTokenLock(context.Background(), issuerA, endpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock(issuerA): %v", err)
	}
	t.Cleanup(holder.Unlock)

	auth := NewAuthenticator(store, server.Client)
	auth.Now = func() time.Time { return transportTestNow }
	auth.Manager = NewTokenManager(store, ManagerOptions{
		HTTPClient:      server.Client,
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
	mcpReqs := server.RequestsAt("/mcp")
	if len(mcpReqs) != 2 || mcpReqs[1].Header.Get("Authorization") != "Bearer usable-issuer-b" {
		t.Fatalf("/mcp requests = %+v, want anonymous challenge then Bearer usable-issuer-b retry", mcpReqs)
	}
}

func TestAuthenticator_WarmRequestTokenStorageErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		sabotage   func(t *testing.T, tokenPath string)
		wantUnsafe bool
	}{
		{
			name: "corrupt JSON token file",
			sabotage: func(t *testing.T, tokenPath string) {
				if err := os.WriteFile(tokenPath, []byte("{corrupt-json"), 0o600); err != nil {
					t.Fatalf("WriteFile corrupt token: %v", err)
				}
			},
			wantUnsafe: false,
		},
		{
			name: "loose-mode 0644 token file",
			sabotage: func(t *testing.T, tokenPath string) {
				if err := os.Chmod(tokenPath, 0o644); err != nil {
					t.Fatalf("Chmod 0644 token: %v", err)
				}
				assertStoreTestPerm(t, tokenPath, 0o644)
			},
			wantUnsafe: true,
		},
	} {
		t.Run("warm RoundTrip "+tc.name, func(t *testing.T) {
			t.Parallel()
			store, root := newStoreTestRoot(t)
			cfg := transportTestConfig()
			oauthServer, script := newTransportOAuthServer(t)
			endpoint := oauthServer.URL + "/mcp"
			transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
			script.handle("/mcp",
				transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
				transportOKResponse(),
			)
			seedTransportToken(t, store, oauthServer.URL, endpoint, "tok-warm", "ref-warm")

			client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
			// First request binds the transport with a warm credential.
			resp, err := client.Get(endpoint)
			if err != nil {
				t.Fatalf("initial warm bind GET: %v", err)
			}
			transportReadAllAndClose(t, resp)
			beforeReqs := len(oauthServer.Requests())

			tokenPath := storeTestTokenPath(root, oauthServer.URL, endpoint)
			tc.sabotage(t, tokenPath)

			resp2, err2 := client.Get(endpoint)
			if resp2 != nil {
				closeResponse(resp2)
			}
			authErr := requireAuthErrorKind(t, err2, ErrKindConfiguration)
			if tc.wantUnsafe && !isUnsafeStoreFileError(err2) {
				t.Fatalf("warm RoundTrip (%s) err = %v, want wrapped unsafeStoreFileError", tc.name, err2)
			}
			if authErr.Err == nil {
				t.Fatalf("warm RoundTrip (%s) dropped storage diagnostic cause", tc.name)
			}
			if got := len(oauthServer.Requests()); got != beforeReqs {
				t.Fatalf("warm RoundTrip (%s) sent %d extra HTTP requests, want 0", tc.name, got-beforeReqs)
			}
			// Subsequent request on the cleared transport stays configuration error without sending HTTP.
			resp3, err3 := client.Get(endpoint)
			if resp3 != nil {
				closeResponse(resp3)
			}
			requireAuthErrorKind(t, err3, ErrKindConfiguration)
		})

		t.Run("handleColdAfterBind and reconcileColdTarget "+tc.name, func(t *testing.T) {
			t.Parallel()
			store, root := newStoreTestRoot(t)
			cfg := transportTestConfig()
			oauthServer, script := newTransportOAuthServer(t)
			endpoint := oauthServer.URL + "/mcp"
			transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
			rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "tok-cold-bind", "ref-cold-bind")
			cred := credentialFromRecord(rec)
			snap, err := store.endpointSnapshotWithOptions(endpoint, EndpointKey(endpoint), false)
			if err != nil {
				t.Fatalf("endpointSnapshotWithOptions: %v", err)
			}
			otherFP := snap.otherTokensFP(cred.issuer)

			client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
			rt := client.Transport.(*authenticatingTransport)
			rt.setCredential(cred, otherFP)

			tokenPath := storeTestTokenPath(root, oauthServer.URL, endpoint)
			tc.sabotage(t, tokenPath)

			// Direct reconcileColdTarget check.
			_, _, recErr := rt.reconcileColdTarget(cred, endpoint, otherFP, []string{"files:read"})
			if recErr == nil || recErr.Kind != ErrKindConfiguration || recErr.Err == nil || (tc.wantUnsafe && !isUnsafeStoreFileError(recErr)) {
				t.Fatalf("reconcileColdTarget (%s) = %#v, want configuration error (unsafe=%v) with cause", tc.name, recErr, tc.wantUnsafe)
			}

			// Direct handleColdAfterBind check on a fresh bound transport.
			client2 := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
			rt2 := client2.Transport.(*authenticatingTransport)
			rt2.setCredential(cred, otherFP)
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, endpoint, nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			attempt, err := prepareRequestAttempt(req)
			if err != nil {
				t.Fatalf("prepareRequestAttempt: %v", err)
			}
			defer attempt.closeUnsent()
			challengeResp := &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{"Www-Authenticate": []string{`Bearer resource_metadata="` + oauthServer.URL + `/prm", scope="files:read"`}},
				Body:       http.NoBody,
			}
			gotResp, bindErr := rt2.handleColdAfterBind(context.Background(), challengeResp, attempt, cred, "", nil, challengeClearGen{})
			if gotResp != nil {
				closeResponse(gotResp)
			}
			bindAuthErr := requireAuthErrorKind(t, bindErr, ErrKindConfiguration)
			if bindAuthErr.Err == nil || (tc.wantUnsafe && !isUnsafeStoreFileError(bindErr)) {
				t.Fatalf("handleColdAfterBind (%s) = %#v, want configuration error (unsafe=%v) with cause", tc.name, bindAuthErr, tc.wantUnsafe)
			}
		})
	}
}

func requireStoreUnreadablePathEnforced(t *testing.T) {
	t.Helper()
	probe := filepath.Join(t.TempDir(), "unreadable")
	if err := os.WriteFile(probe, []byte("probe"), 0o600); err != nil {
		t.Fatalf("WriteFile probe: %v", err)
	}
	if err := os.Chmod(probe, 0o000); err != nil {
		t.Fatalf("Chmod probe: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(probe, 0o600) })
	if f, err := os.Open(probe); err == nil {
		_ = f.Close()
		t.Skipf("POSIX mode-0000 read denial is not enforced on this host (euid=%d)", os.Geteuid())
	}
}

func requireStoreUnwritableDirEnforced(t *testing.T) {
	t.Helper()
	probeDir := filepath.Join(t.TempDir(), "unwritable")
	if err := os.MkdirAll(probeDir, 0o700); err != nil {
		t.Fatalf("MkdirAll probeDir: %v", err)
	}
	if err := os.Chmod(probeDir, 0o500); err != nil {
		t.Fatalf("Chmod probeDir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(probeDir, 0o700) })
	probeFile := filepath.Join(probeDir, "probe")
	if err := os.WriteFile(probeFile, []byte("probe"), 0o600); err == nil {
		_ = os.Remove(probeFile)
		t.Skipf("POSIX mode-0500 dir write denial is not enforced on this host (euid=%d)", os.Geteuid())
	}
}

func TestStore_ChallengeGenerationErrorsSurfaceInsteadOfDropping(t *testing.T) {
	t.Parallel()

	t.Run("unbounded context hitting global challenge lock timeout surfaces transient error", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		store.lockWaitTimeout = 40 * time.Millisecond
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
		script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))
		script.handle("/mcp", transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"))

		releaseGlobal, err := store.acquireGlobalChallengeLock(context.Background())
		if err != nil {
			t.Fatalf("acquireGlobalChallengeLock: %v", err)
		}
		defer releaseGlobal()

		if gen, genErr := store.challengeClearGeneration(context.Background(), endpoint); genErr == nil || !gen.unusable || !errors.Is(genErr, context.DeadlineExceeded) {
			t.Fatalf("challengeClearGeneration under contended global lock = (%+v, %v), want unusable DeadlineExceeded error", gen, genErr)
		}

		client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
		resp, reqErr := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		requireAuthErrorKind(t, reqErr, ErrKindTransient)
		if !errors.Is(reqErr, context.DeadlineExceeded) {
			t.Fatalf("RoundTrip global lock timeout = %v, want DeadlineExceeded", reqErr)
		}

		svc := NewService(store, oauthServer.Client, func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		})
		if _, loginErr := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "locked-login"}); loginErr == nil {
			t.Fatal("BeginLogin succeeded while global challenge lock timed out")
		} else {
			loginAuthErr := requireAuthErrorKind(t, loginErr, ErrKindTransient)
			if !errors.Is(loginAuthErr, context.DeadlineExceeded) {
				t.Fatalf("BeginLogin global lock timeout err = %v, want wrapped DeadlineExceeded", loginAuthErr)
			}
		}
	})

	t.Run("unsafe locks directory surfaces configuration unsafeStoreFileError on request and login", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, locksDir string)
		}{
			{
				name: "regular file instead of directory",
				setup: func(t *testing.T, locksDir string) {
					if err := os.RemoveAll(locksDir); err != nil {
						t.Fatalf("RemoveAll locksDir: %v", err)
					}
					if err := os.WriteFile(locksDir, []byte("not-a-dir"), 0o600); err != nil {
						t.Fatalf("WriteFile locksDir: %v", err)
					}
				},
			},
			{
				name: "symlink to external directory",
				setup: func(t *testing.T, locksDir string) {
					target := t.TempDir()
					if err := os.Chmod(target, 0o700); err != nil {
						t.Fatalf("Chmod target: %v", err)
					}
					if err := os.RemoveAll(locksDir); err != nil {
						t.Fatalf("RemoveAll locksDir: %v", err)
					}
					if err := os.Symlink(target, locksDir); err != nil {
						t.Fatalf("Symlink locksDir: %v", err)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				store, root := newStoreTestRoot(t)
				cfg := transportTestConfig()
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
				script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))
				script.handle("/mcp", transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"))

				locksDir := filepath.Join(root, "locks")
				tc.setup(t, locksDir)

				if gen, genErr := store.challengeClearGeneration(context.Background(), endpoint); genErr == nil || !gen.unusable || !isUnsafeStoreFileError(genErr) {
					t.Fatalf("challengeClearGeneration(unsafe locks/) = (%+v, %v), want unusable unsafeStoreFileError", gen, genErr)
				}

				client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
				resp, reqErr := client.Get(endpoint)
				if resp != nil {
					closeResponse(resp)
				}
				reqAuthErr := requireAuthErrorKind(t, reqErr, ErrKindConfiguration)
				if !isUnsafeStoreFileError(reqErr) {
					t.Fatalf("RoundTrip unsafe locks/ = %v, want unsafeStoreFileError", reqErr)
				}
				if strings.Contains(reqAuthErr.Error(), root) {
					t.Fatalf("RoundTrip unsafe locks/ leaked store root: %v", reqAuthErr)
				}

				svc := NewService(store, oauthServer.Client, func(_ context.Context, name, _ string) (ResolvedServer, error) {
					return flowTestResolved(t, name, endpoint, cfg), nil
				})
				_, loginErr := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "unsafe-locks"})
				loginAuthErr := requireAuthErrorKind(t, loginErr, ErrKindConfiguration)
				if !isUnsafeStoreFileError(loginErr) {
					t.Fatalf("BeginLogin unsafe locks/ = %v, want wrapped unsafeStoreFileError", loginErr)
				}
				if strings.Contains(loginAuthErr.Error(), root) {
					t.Fatalf("BeginLogin unsafe locks/ leaked store root: %v", loginAuthErr)
				}
			})
		}
	})

	t.Run("unwritable locks directory open error surfaces configuration error", func(t *testing.T) {
		t.Parallel()
		requireStoreUnwritableDirEnforced(t)
		store, root := newStoreTestRoot(t)
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		script.handle("/mcp", transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"))

		locksDir := filepath.Join(root, "locks")
		if err := os.Chmod(locksDir, 0o500); err != nil {
			t.Fatalf("Chmod locksDir 0500: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(locksDir, 0o700) })

		if gen, genErr := store.challengeClearGeneration(context.Background(), endpoint); genErr == nil || !gen.unusable {
			t.Fatalf("challengeClearGeneration(0500 locks/) = (%+v, %v), want error", gen, genErr)
		}
		client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
		resp, reqErr := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		requireAuthErrorKind(t, reqErr, ErrKindConfiguration)
	})

	t.Run("ChallengeLock clearGeneration read and safety errors surface instead of silently dropping challenge", func(t *testing.T) {
		t.Parallel()
		requireStoreUnreadablePathEnforced(t)
		store, _ := newStoreTestRoot(t)
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
		script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))

		preGen, err := store.challengeClearGeneration(context.Background(), endpoint)
		if err != nil || preGen.unusable {
			t.Fatalf("initial challengeClearGeneration = (%+v, %v)", preGen, err)
		}

		epGenPath := store.challengeGenPathForKey(EndpointKey(endpoint))
		if err := os.WriteFile(epGenPath, []byte("0"), 0o600); err != nil {
			t.Fatalf("WriteFile epGenPath: %v", err)
		}
		if err := os.Chmod(epGenPath, 0o644); err != nil {
			t.Fatalf("Chmod epGenPath 0644: %v", err)
		}

		client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
		rt := client.Transport.(*authenticatingTransport)
		ch := Challenge{Scheme: "bearer", Params: map[string]string{"resource_metadata": oauthServer.URL + "/prm", "scope": "files:read"}}
		if saveErr := rt.recordChallenge(context.Background(), ch, true, http.StatusUnauthorized, nil, preGen, nil); saveErr == nil {
			t.Fatal("recordChallenge silently dropped challenge on loose-mode generation file")
		} else {
			authErr := requireAuthErrorKind(t, saveErr, ErrKindConfiguration)
			if !isUnsafeStoreFileError(authErr) {
				t.Fatalf("recordChallenge loose-mode gen err = %v, want wrapped unsafeStoreFileError", authErr)
			}
		}

		svc := NewService(store, oauthServer.Client, func(_ context.Context, name, _ string) (ResolvedServer, error) {
			return flowTestResolved(t, name, endpoint, cfg), nil
		})
		probed := ChallengeRecord{
			Version:             recordVersion,
			Endpoint:            endpoint,
			ConfigFingerprint:   EndpointFingerprint(endpoint, &cfg),
			ResourceMetadataURL: oauthServer.URL + "/prm",
			Scopes:              []string{"files:read"},
			ObservedAt:          time.Now(),
		}
		if saveErr := svc.saveProbedChallenge(context.Background(), store, probed, preGen); saveErr == nil {
			t.Fatal("saveProbedChallenge silently dropped challenge on loose-mode generation file")
		} else {
			authErr := requireAuthErrorKind(t, saveErr, ErrKindConfiguration)
			if !isUnsafeStoreFileError(authErr) {
				t.Fatalf("saveProbedChallenge loose-mode gen err = %v, want wrapped unsafeStoreFileError", authErr)
			}
		}

		// Unreadable 0000 generation file must also surface a configuration error.
		if err := os.Chmod(epGenPath, 0o000); err != nil {
			t.Fatalf("Chmod epGenPath 0000: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(epGenPath, 0o600) })
		if saveErr := rt.recordChallenge(context.Background(), ch, true, http.StatusUnauthorized, nil, preGen, nil); saveErr == nil {
			t.Fatal("recordChallenge silently dropped challenge on unreadable generation file")
		} else {
			requireAuthErrorKind(t, saveErr, ErrKindConfiguration)
		}
		if saveErr := svc.saveProbedChallenge(context.Background(), store, probed, preGen); saveErr == nil {
			t.Fatal("saveProbedChallenge silently dropped challenge on unreadable generation file")
		} else {
			requireAuthErrorKind(t, saveErr, ErrKindConfiguration)
		}

		// Restore a valid generation file and verify a benign concurrent clear
		// (generation mismatch) still returns nil without saving the stale challenge.
		if err := os.Chmod(epGenPath, 0o600); err != nil {
			t.Fatalf("Chmod epGenPath 0600: %v", err)
		}
		if err := os.WriteFile(epGenPath, []byte("99"), 0o600); err != nil {
			t.Fatalf("WriteFile bumped epGenPath: %v", err)
		}
		if saveErr := rt.recordChallenge(context.Background(), ch, true, http.StatusUnauthorized, nil, preGen, nil); saveErr != nil {
			t.Fatalf("recordChallenge(benign concurrent gen mismatch) = %v, want nil", saveErr)
		}
		if saveErr := svc.saveProbedChallenge(context.Background(), store, probed, preGen); saveErr != nil {
			t.Fatalf("saveProbedChallenge(benign concurrent gen mismatch) = %v, want nil", saveErr)
		}
		if loaded, found, loadErr := store.LoadChallenge(endpoint); loadErr != nil || found {
			t.Fatalf("stale challenge persisted after benign concurrent gen bump: loaded=%+v found=%v err=%v", loaded, found, loadErr)
		}
	})

	t.Run("authErrorKind prefers joined configuration over leading auth errors while preserving transient and wrapped causes", func(t *testing.T) {
		t.Parallel()
		needsErr := &AuthError{Kind: ErrKindNeedsAuth, Message: "needs auth"}
		scopeErr := &AuthError{Kind: ErrKindInsufficientScope, Message: "scope"}
		cfgErr := &AuthError{Kind: ErrKindConfiguration, Message: "unsafe store"}
		transientErr := &AuthError{Kind: ErrKindTransient, Message: "lock wait"}
		wrappedReauth := &AuthError{Kind: ErrKindReauthRequired, Message: "reauth", Err: cfgErr}

		if got := authErrorKind(errors.Join(needsErr, cfgErr)); got != ErrKindConfiguration {
			t.Fatalf("authErrorKind(needs+cfg) = %q, want %q", got, ErrKindConfiguration)
		}
		if got := authErrorKind(errors.Join(scopeErr, cfgErr)); got != ErrKindConfiguration {
			t.Fatalf("authErrorKind(scope+cfg) = %q, want %q", got, ErrKindConfiguration)
		}
		if got := authErrorKind(errors.Join(needsErr, transientErr)); got != ErrKindNeedsAuth {
			t.Fatalf("authErrorKind(needs+transient) = %q, want %q", got, ErrKindNeedsAuth)
		}
		if got := authErrorKind(errors.Join(scopeErr, transientErr)); got != ErrKindInsufficientScope {
			t.Fatalf("authErrorKind(scope+transient) = %q, want %q", got, ErrKindInsufficientScope)
		}
		if got := authErrorKind(wrappedReauth); got != ErrKindReauthRequired {
			t.Fatalf("authErrorKind(wrappedReauth) = %q, want %q", got, ErrKindReauthRequired)
		}
	})

	t.Run("cold attach with usable token still succeeds under benign transient challenge lock contention", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
		script.handle("/mcp",
			transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
			transportOKResponse(),
		)
		rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "usable-tok-contended", "ref-contended")
		rec.SignInID = "signin-cold-contended"
		saveStoreTestToken(t, store, rec)

		holder, err := store.AcquireChallengeLock(context.Background(), endpoint)
		if err != nil {
			t.Fatalf("AcquireChallengeLock: %v", err)
		}
		defer holder.Unlock()

		auth := NewAuthenticator(store, oauthServer.Client)
		auth.Now = func() time.Time { return transportTestNow }
		auth.Manager = NewTokenManager(store, ManagerOptions{
			HTTPClient:      oauthServer.Client,
			Now:             auth.Now,
			LockWaitTimeout: 40 * time.Millisecond,
		})
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		resp, reqErr := client.Get(endpoint)
		if reqErr != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("cold attach under benign lock contention = (%v, %v), want 200 OK", resp, reqErr)
		}
		transportReadAllAndClose(t, resp)
	})

}

func TestStore_CorruptChallengeGenerationSelfHealsWithoutResurrection(t *testing.T) {
	t.Parallel()

	corruptPayloads := []struct {
		name    string
		content []byte
	}{
		{name: "non-numeric", content: []byte("not-a-number\n")},
		{name: "empty", content: []byte("")},
		{name: "oversized", content: []byte(strings.Repeat("x", 200))},
	}

	for _, tc := range corruptPayloads {
		t.Run("endpoint and global corrupt "+tc.name+" self-heal across request, login, and logout without resurrection", func(t *testing.T) {
			t.Parallel()
			store, _ := newStoreTestRoot(t)
			cfg := transportTestConfig()
			oauthServer, script := newTransportOAuthServer(t)
			endpoint := oauthServer.URL + "/mcp"
			script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
			script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))
			script.handle("/mcp",
				transportOKResponse(),
			)

			// Capture a pre-corruption generation representing an in-flight late writer.
			lock, err := store.AcquireChallengeLock(context.Background(), endpoint)
			if err != nil {
				t.Fatalf("AcquireChallengeLock: %v", err)
			}
			if err := lock.bumpClearGeneration(); err != nil {
				t.Fatalf("bumpClearGeneration: %v", err)
			}
			lock.Unlock()
			staleGen, err := store.challengeClearGeneration(context.Background(), endpoint)
			if err != nil || staleGen.unusable || staleGen.endpoint == 0 {
				t.Fatalf("initial challengeClearGeneration = (%+v, %v)", staleGen, err)
			}

			// Corrupt both endpoint and global generation files as regular owner-only 0600 files.
			epGenPath := store.challengeGenPathForKey(EndpointKey(endpoint))
			globalGenPath := store.globalChallengeGenPath()
			if err := os.WriteFile(epGenPath, tc.content, 0o600); err != nil {
				t.Fatalf("WriteFile corrupt epGenPath: %v", err)
			}
			if err := os.WriteFile(globalGenPath, tc.content, 0o600); err != nil {
				t.Fatalf("WriteFile corrupt globalGenPath: %v", err)
			}

			// OAuth transport request must recover without manual file deletion.
			client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
			resp, reqErr := client.Get(endpoint)
			if reqErr != nil {
				t.Fatalf("RoundTrip failed on corrupt generation file: %v", reqErr)
			}
			transportReadAllAndClose(t, resp)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("RoundTrip status = %d, want 200", resp.StatusCode)
			}

			// Stale late writer holding pre-corruption generation must NOT resurrect a cleared challenge.
			repairedGen, err := store.challengeClearGeneration(context.Background(), endpoint)
			if err != nil || repairedGen.unusable {
				t.Fatalf("repaired challengeClearGeneration = (%+v, %v)", repairedGen, err)
			}
			if repairedGen == staleGen || repairedGen.endpoint == staleGen.endpoint || repairedGen.global == staleGen.global {
				t.Fatalf("repaired generation %+v collided with stale %+v", repairedGen, staleGen)
			}
			rt := client.Transport.(*authenticatingTransport)
			staleChallenge := Challenge{
				Scheme: "bearer",
				Params: map[string]string{
					"resource_metadata": oauthServer.URL + "/prm",
					"scope":             "stale:resurrected",
				},
			}
			if saveErr := rt.recordChallenge(context.Background(), staleChallenge, true, http.StatusUnauthorized, nil, staleGen, nil); saveErr != nil {
				t.Fatalf("recordChallenge(staleGen): %v", saveErr)
			}
			if ch, found, loadErr := store.LoadChallenge(endpoint); loadErr != nil || found {
				t.Fatalf("stale writer resurrected challenge after corrupt-gen self-heal: ch=%+v found=%v err=%v", ch, found, loadErr)
			}

			// Corrupt again and verify BeginLogin recovers without manual deletion.
			if err := os.WriteFile(epGenPath, tc.content, 0o600); err != nil {
				t.Fatalf("WriteFile corrupt epGenPath before login: %v", err)
			}
			if err := os.WriteFile(globalGenPath, tc.content, 0o600); err != nil {
				t.Fatalf("WriteFile corrupt globalGenPath before login: %v", err)
			}
			script.handleJSON("/.well-known/oauth-protected-resource/mcp", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
			svc := NewService(store, oauthServer.Client, func(_ context.Context, name, _ string) (ResolvedServer, error) {
				return flowTestResolved(t, name, endpoint, cfg), nil
			})
			login, loginErr := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "recover-login"})
			if loginErr != nil {
				t.Fatalf("BeginLogin failed on corrupt generation file: %v", loginErr)
			}
			if login.AuthURL == "" || !slices.Contains(login.Scopes, "files:read") {
				t.Fatalf("BeginLogin = %+v, want valid authorize flow", login)
			}

			// Corrupt again and verify Logout and LogoutAll repair the files.
			if err := os.WriteFile(epGenPath, tc.content, 0o600); err != nil {
				t.Fatalf("WriteFile corrupt epGenPath before logout: %v", err)
			}
			mgr := NewTokenManager(store, ManagerOptions{HTTPClient: oauthServer.Client})
			if _, logoutErr := mgr.Logout(context.Background(), endpoint); logoutErr != nil {
				t.Fatalf("Logout failed on corrupt endpoint generation file: %v", logoutErr)
			}
			if val, readErr := readGenerationFile(epGenPath); readErr != nil || val == 0 {
				t.Fatalf("endpoint gen after Logout = (%d, %v), want repaired non-zero value", val, readErr)
			}

			if err := os.WriteFile(globalGenPath, tc.content, 0o600); err != nil {
				t.Fatalf("WriteFile corrupt globalGenPath before logout-all: %v", err)
			}
			if _, logoutAllErr := mgr.LogoutAll(context.Background()); logoutAllErr != nil {
				t.Fatalf("LogoutAll failed on corrupt global generation file: %v", logoutAllErr)
			}
			if val, readErr := readGenerationFile(globalGenPath); readErr != nil || val == 0 {
				t.Fatalf("global gen after LogoutAll = (%d, %v), want repaired non-zero value", val, readErr)
			}
		})
	}

	t.Run("unsafe symlink or loose-mode generation file still fails closed on login and request with sanitized error", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name  string
			setup func(t *testing.T, genPath string)
		}{
			{
				name: "symlink",
				setup: func(t *testing.T, genPath string) {
					outside := filepath.Join(t.TempDir(), "outside.gen")
					if err := os.WriteFile(outside, []byte("5"), 0o600); err != nil {
						t.Fatalf("WriteFile outside: %v", err)
					}
					if err := os.Symlink(outside, genPath); err != nil {
						t.Fatalf("Symlink: %v", err)
					}
				},
			},
			{
				name: "loose mode 0644",
				setup: func(t *testing.T, genPath string) {
					if err := os.WriteFile(genPath, []byte("5"), 0o600); err != nil {
						t.Fatalf("WriteFile genPath: %v", err)
					}
					if err := os.Chmod(genPath, 0o644); err != nil {
						t.Fatalf("Chmod genPath: %v", err)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				store, root := newStoreTestRoot(t)
				cfg := transportTestConfig()
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				script.handle("/mcp", transportOKResponse())
				genPath := store.challengeGenPathForKey(EndpointKey(endpoint))
				tc.setup(t, genPath)

				client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
				resp, reqErr := client.Get(endpoint)
				if resp != nil {
					closeResponse(resp)
				}
				reqAuthErr := requireAuthErrorKind(t, reqErr, ErrKindConfiguration)
				if !isUnsafeStoreFileError(reqErr) {
					t.Fatalf("RoundTrip unsafe gen err = %v, want wrapped unsafeStoreFileError", reqErr)
				}
				if strings.Contains(reqAuthErr.Error(), root) {
					t.Fatalf("RoundTrip unsafe gen error leaked store root: %v", reqAuthErr)
				}

				svc := NewService(store, oauthServer.Client, func(_ context.Context, name, _ string) (ResolvedServer, error) {
					return flowTestResolved(t, name, endpoint, cfg), nil
				})
				_, loginErr := svc.BeginLogin(context.Background(), BeginLoginRequest{Name: "unsafe-gen"})
				loginAuthErr := requireAuthErrorKind(t, loginErr, ErrKindConfiguration)
				if !isUnsafeStoreFileError(loginErr) {
					t.Fatalf("BeginLogin unsafe gen err = %v, want wrapped unsafeStoreFileError", loginErr)
				}
				if strings.Contains(loginAuthErr.Error(), root) {
					t.Fatalf("BeginLogin unsafe gen error leaked store root: %v", loginAuthErr)
				}
			})
		}
	})
}

func writeLooseChallengeGenerationFile(t *testing.T, store *Store, endpoint string) {
	t.Helper()
	epGenPath := store.challengeGenPathForKey(EndpointKey(endpoint))
	if err := os.WriteFile(epGenPath, []byte("0"), 0o600); err != nil {
		t.Errorf("WriteFile epGenPath: %v", err)
	}
	if err := os.Chmod(epGenPath, 0o644); err != nil {
		t.Errorf("Chmod epGenPath: %v", err)
	}
}

func TestAuthenticator_MidRequestChallengeGenerationErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		setup      func(t *testing.T) (*http.Client, string)
		beforeGet  func(t *testing.T, client *http.Client, endpoint string)
		wantKind   AuthErrorKind
		wantUnsafe bool
	}{
		{
			name: "cold 401 with loose generation file surfaces unsafeStoreFileError",
			setup: func(t *testing.T) (*http.Client, string) {
				store, _ := newStoreTestRoot(t)
				cfg := transportTestConfig()
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
				script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))
				script.handle("/mcp", oauthScriptResponse{
					Status:  http.StatusUnauthorized,
					Headers: map[string]string{"WWW-Authenticate": transportChallengeHeader(oauthServer.URL+"/prm", "", "files:read")},
					Before: func(_ http.ResponseWriter, _ *http.Request) bool {
						writeLooseChallengeGenerationFile(t, store, endpoint)
						return false
					},
				})
				return transportNewClient(t, store, oauthServer.Client, endpoint, cfg), endpoint
			},
			wantKind:   ErrKindConfiguration,
			wantUnsafe: true,
		},
		{
			name: "cold 403 with loose generation file keeps configuration primary",
			setup: func(t *testing.T) (*http.Client, string) {
				store, _ := newStoreTestRoot(t)
				cfg := transportTestConfig()
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				script.handle("/mcp", oauthScriptResponse{
					Status:  http.StatusForbidden,
					Headers: map[string]string{"WWW-Authenticate": `Bearer error="insufficient_scope", scope="files:write"`},
					Before: func(_ http.ResponseWriter, _ *http.Request) bool {
						writeLooseChallengeGenerationFile(t, store, endpoint)
						return false
					},
				})
				return transportNewClient(t, store, oauthServer.Client, endpoint, cfg), endpoint
			},
			wantKind:   ErrKindConfiguration,
			wantUnsafe: true,
		},
		{
			name: "cold 401 transient generation lock contention preserves needs_auth",
			setup: func(t *testing.T) (*http.Client, string) {
				store, _ := newStoreTestRoot(t)
				store.lockWaitTimeout = 40 * time.Millisecond
				cfg := transportTestConfig()
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
				script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))
				var (
					releaseMu     sync.Mutex
					releaseGlobal func()
				)
				t.Cleanup(func() {
					releaseMu.Lock()
					release := releaseGlobal
					releaseGlobal = nil
					releaseMu.Unlock()
					if release != nil {
						release()
					}
				})
				script.handle("/mcp", oauthScriptResponse{
					Status:  http.StatusUnauthorized,
					Headers: map[string]string{"WWW-Authenticate": transportChallengeHeader(oauthServer.URL+"/prm", "", "files:read")},
					Before: func(_ http.ResponseWriter, _ *http.Request) bool {
						release, lockErr := store.acquireGlobalChallengeLock(context.Background())
						if lockErr != nil {
							t.Errorf("acquireGlobalChallengeLock: %v", lockErr)
							return false
						}
						releaseMu.Lock()
						releaseGlobal = release
						releaseMu.Unlock()
						return false
					},
				})
				return transportNewClient(t, store, oauthServer.Client, endpoint, cfg), endpoint
			},
			wantKind: ErrKindNeedsAuth,
		},
		{
			name: "cold attach with usable token surfaces loose generation file",
			setup: func(t *testing.T) (*http.Client, string) {
				store, _ := newStoreTestRoot(t)
				cfg := transportTestConfig()
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				headerPRM := oauthServer.URL + "/header-only-prm"
				script.handleJSON("/header-only-prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
				script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))
				script.handle("/mcp",
					oauthScriptResponse{
						Status:  http.StatusUnauthorized,
						Headers: map[string]string{"WWW-Authenticate": transportChallengeHeader(headerPRM, "", "files:read")},
						Before: func(_ http.ResponseWriter, _ *http.Request) bool {
							writeLooseChallengeGenerationFile(t, store, endpoint)
							return false
						},
					},
					oauthScriptResponse{
						Before: func(_ http.ResponseWriter, r *http.Request) bool {
							if got := r.Header.Get("Authorization"); got != "Bearer usable-tok-cold" {
								t.Errorf("cold attach /mcp Authorization = %q, want %q", got, "Bearer usable-tok-cold")
							}
							return false
						},
					},
				)
				rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "usable-tok-cold", "ref-cold")
				rec.SignInID = "signin-cold-unsafe-gen"
				saveStoreTestToken(t, store, rec)
				return transportNewClient(t, store, oauthServer.Client, endpoint, cfg), endpoint
			},
			wantKind:   ErrKindConfiguration,
			wantUnsafe: true,
		},
		{
			name: "refreshAndRetry surfaces loose generation file",
			setup: func(t *testing.T) (*http.Client, string) {
				store, _ := newStoreTestRoot(t)
				cfg := transportTestConfig()
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				headerPRM := oauthServer.URL + "/header-only-prm"
				script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
				script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(oauthServer.URL, oauthServer.URL))
				script.handle("/mcp",
					transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
					transportOKResponse(),
					transportChallengeResponse(headerPRM, "invalid_token", "audit:refresh"),
					transportOKResponse(),
				)
				script.handle("/token", oauthScriptResponse{
					JSON: flowTestTokenSuccess("refreshed-tok-v2", "refreshed-ref-v2", "files:read"),
					Before: func(_ http.ResponseWriter, _ *http.Request) bool {
						writeLooseChallengeGenerationFile(t, store, endpoint)
						return false
					},
				})
				rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "warm-tok-v1", "warm-ref-v1")
				rec.SignInID = "signin-refresh-unsafe-gen"
				saveStoreTestToken(t, store, rec)
				return transportNewClient(t, store, oauthServer.Client, endpoint, cfg), endpoint
			},
			beforeGet: func(t *testing.T, client *http.Client, endpoint string) {
				warm, err := client.Get(endpoint)
				if err != nil || warm.StatusCode != http.StatusOK {
					t.Fatalf("warm GET = (%v, %v), want 200 OK", warm, err)
				}
				transportReadAllAndClose(t, warm)
			},
			wantKind:   ErrKindConfiguration,
			wantUnsafe: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, endpoint := tc.setup(t)
			if tc.beforeGet != nil {
				tc.beforeGet(t, client, endpoint)
			}
			resp, reqErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			requireAuthErrorKind(t, reqErr, tc.wantKind)
			if got := authErrorKind(reqErr); got != tc.wantKind {
				t.Fatalf("authErrorKind(%v) = %q, want %q", reqErr, got, tc.wantKind)
			}
			if tc.wantUnsafe && !isUnsafeStoreFileError(reqErr) {
				t.Fatalf("err = %v, want wrapped unsafeStoreFileError", reqErr)
			}
		})
	}
}

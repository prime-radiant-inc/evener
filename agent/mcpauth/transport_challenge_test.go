package mcpauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/internal/testwait"
)

func TestAuthenticator_Warm401RecoveryPersistsChallenge(t *testing.T) {
	t.Parallel()

	t.Run("refresh and retry success persists header-only PRM and scope absent from scopes_supported", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		headerPRM := oauthServer.URL + "/header-only-prm"
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
		script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadata(oauthServer.URL))
		script.handle("/mcp",
			transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportChallengeResponse(headerPRM, "invalid_token", "audit:special"),
			transportOKResponse(),
		)
		script.handleJSON("/token", flowTestTokenSuccess("refreshed-token-v2", "rotated-refresh-v2", "files:read"))

		rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "warm-token-v1", "warm-refresh-v1")
		rec.SignInID = "signin-warm-refresh"
		saveStoreTestToken(t, store, rec)

		auth := NewAuthenticator(store, oauthServer.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}

		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET = (%v, %v), want 200 OK", warm, err)
		}
		transportReadAllAndClose(t, warm)
		if err := store.DeleteChallenge(endpoint); err != nil {
			t.Fatalf("DeleteChallenge: %v", err)
		}

		resp, err := client.Get(endpoint)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("recovered GET = (%v, %v), want 200 OK", resp, err)
		}
		transportReadAllAndClose(t, resp)

		ch, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want persisted challenge", ch, found, err)
		}
		if ch.ResourceMetadataURL != headerPRM {
			t.Fatalf("ResourceMetadataURL = %q, want %q", ch.ResourceMetadataURL, headerPRM)
		}
		if !slices.Contains(ch.Scopes, "audit:special") {
			t.Fatalf("Scopes = %v, want audit:special preserved", ch.Scopes)
		}
		currentFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint: %v", err)
		}
		gotFP := clientBoundFingerprint(t, client)
		if gotFP != currentFP {
			t.Fatalf("bound fingerprint = %q, want current store fingerprint %q", gotFP, currentFP)
		}
	})

}

func TestAuthenticator_Warm401AdoptsSameSignInRotation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		realLogin       bool
		seedAccess      string
		seedRefresh     string
		seedSignIn      string
		headerPRMPath   string
		challengeScope  string
		wantRetryAuth   string
		deleteChallenge bool
	}{
		{
			name:            "newer credential adoption after in-flight 401 persists header-only PRM and scope",
			seedAccess:      "warm-v1",
			seedRefresh:     "refresh-v1",
			seedSignIn:      "signin-warm-adopt",
			headerPRMPath:   "/header-only-prm-adopted",
			challengeScope:  "audit:adopted",
			wantRetryAuth:   "Bearer rotated-v2",
			deleteChallenge: true,
		},
		{
			name:           "cross-process refresh rotation within same sign-in reuses newer token after in-flight 401",
			realLogin:      true,
			headerPRMPath:  "/prm",
			challengeScope: "files:read",
			wantRetryAuth:  "Bearer account-a-rotated",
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
			headerPRM := server.URL + tc.headerPRMPath
			script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, server.URL))
			script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(server.URL, server.URL))
			if tc.realLogin {
				script.handle("/token",
					oauthScriptResponse{JSON: flowTestTokenSuccess("account-a-token", "account-a-refresh", "files:read")},
					oauthScriptResponse{JSON: flowTestTokenSuccess("account-a-rotated", "account-a-refresh-2", "files:read")},
				)
			}
			script.handle("/mcp",
				transportChallengeResponse(server.URL+"/prm", "", "files:read"),
				transportOKResponse(),
				transportChallengeResponse(headerPRM, "invalid_token", tc.challengeScope),
				transportOKResponse(),
			)

			var rec TokenRecord
			if tc.realLogin {
				resolver := &flowFakeResolver{resolve: func(_ context.Context, name, _ string) (ResolvedServer, error) {
					return flowTestResolved(t, name, endpoint, cfg), nil
				}}
				svc := NewService(store, server.Client, resolver.Resolve)
				saveFlowTestChallenge(t, store, flowTestChallenge(endpoint, EndpointFingerprint(endpoint, &cfg), server.URL+"/prm", []string{"files:read"}, nil, time.Now()))
				rec = doRealLogin(t, svc, endpoint, server.URL, "code-account-a")
				if rec.SignInID == "" {
					t.Fatalf("account A record missing SignInID: %+v", rec)
				}
			} else {
				rec = seedTransportToken(t, store, server.URL, endpoint, tc.seedAccess, tc.seedRefresh)
				rec.SignInID = tc.seedSignIn
				saveStoreTestToken(t, store, rec)
			}

			auth := NewAuthenticator(store, server.Client)
			auth.Now = func() time.Time { return transportTestNow }
			client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			transportWarmUp(t, client, endpoint)
			if tc.deleteChallenge {
				if err := store.DeleteChallenge(endpoint); err != nil {
					t.Fatalf("DeleteChallenge: %v", err)
				}
			}

			type getOutcome struct {
				status int
				err    error
			}
			done := make(chan getOutcome, 1)
			go func() {
				resp, callErr := client.Get(endpoint)
				status := 0
				if resp != nil {
					status = resp.StatusCode
					closeResponse(resp)
				}
				done <- getOutcome{status: status, err: callErr}
			}()

			testwait.Receive(t, "the in-flight request to reach /mcp", held.Held())

			tokenRequestsBeforeRecovery := 0
			if tc.realLogin {
				otherManager := NewTokenManager(store, ManagerOptions{HTTPClient: server.Client})
				rotated, err := refreshTestToken(context.Background(), otherManager, rec, "account-a-token", cfg)
				if err != nil {
					t.Fatalf("other process Refresh: %v", err)
				}
				if rotated.SignInID != rec.SignInID {
					t.Fatalf("rotated SignInID = %q, want preserved %q", rotated.SignInID, rec.SignInID)
				}
				if rotated.AccessToken != "account-a-rotated" {
					t.Fatalf("rotated AccessToken = %q, want account-a-rotated", rotated.AccessToken)
				}
				tokenRequestsBeforeRecovery = len(server.RequestsAt("/token"))
			} else {
				rotated := rec
				rotated.AccessToken = "rotated-v2"
				rotated.RefreshToken = "refresh-v2"
				saveStoreTestToken(t, store, rotated)
			}
			held.Release()

			out := <-done
			if out.err != nil || out.status != http.StatusOK {
				t.Fatalf("in-flight request after same-sign-in rotation = (status=%d, err=%v), want 200 OK", out.status, out.err)
			}
			mcpRequests := server.RequestsAt("/mcp")
			authHeaders := make([]http.Header, len(mcpRequests))
			for i, request := range mcpRequests {
				authHeaders[i] = request.Header
			}
			if len(authHeaders) != 4 || authHeaders[3].Get("Authorization") != tc.wantRetryAuth {
				t.Fatalf("seen Authorizations = %v, want 4th request with %q", authHeaders, tc.wantRetryAuth)
			}
			if tc.realLogin {
				if tokenReqs := len(server.RequestsAt("/token")) - tokenRequestsBeforeRecovery; tokenReqs != 0 {
					t.Fatalf("/token requests = %d, want 0 (reused rotated token)", tokenReqs)
				}
			} else {
				ch, found, err := store.LoadChallenge(endpoint)
				if err != nil || !found {
					t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want persisted challenge", ch, found, err)
				}
				if ch.ResourceMetadataURL != headerPRM {
					t.Fatalf("ResourceMetadataURL = %q, want %q", ch.ResourceMetadataURL, headerPRM)
				}
				if !slices.Contains(ch.Scopes, tc.challengeScope) {
					t.Fatalf("Scopes = %v, want %s preserved", ch.Scopes, tc.challengeScope)
				}
				currentFP, err := store.CredentialFingerprint(endpoint)
				if err != nil {
					t.Fatalf("CredentialFingerprint: %v", err)
				}
				gotFP := clientBoundFingerprint(t, client)
				if gotFP != currentFP {
					t.Fatalf("bound fingerprint = %q, want current store fingerprint %q", gotFP, currentFP)
				}
			}
		})
	}
}

func TestAuthenticator_ColdAfterBindPersistsChallenge(t *testing.T) {
	t.Parallel()

	t.Run("sibling cold request receiving header-only PRM and scope after bind persists challenge on retry success", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()

		req2Held := make(chan struct{})
		releaseReq2 := make(chan struct{})
		var releaseOnce sync.Once
		unblockReq2 := func() { releaseOnce.Do(func() { close(releaseReq2) }) }

		var srvURL, endpoint, headerPRM string
		var anonCount atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource/mcp":
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(srvURL, srvURL))
			case "/mcp":
				if r.Header.Get("Authorization") == "Bearer stored-cold-token" {
					w.WriteHeader(http.StatusOK)
					return
				}
				if anonCount.Add(1) == 1 {
					// First cold request receives bare 401 and binds via well-known PRM.
					// Its 401 waits for the second request: once a token is bound, a
					// request that has not been sent yet carries it.
					select {
					case <-req2Held:
					case <-releaseReq2:
					}
					w.Header().Set("WWW-Authenticate", "Bearer")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				// Second cold request pauses until request 1 has bound the stored token.
				close(req2Held)
				<-releaseReq2
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="cold:afterbind"`, headerPRM))
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(unblockReq2) // runs before Close, which waits for held requests
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"
		headerPRM = srvURL + "/header-only-cold-after-bind-prm"

		rec := seedTransportToken(t, store, srvURL, endpoint, "stored-cold-token", "stored-cold-refresh")
		rec.SignInID = "signin-cold-after-bind"
		saveStoreTestToken(t, store, rec)

		auth := NewAuthenticator(store, srv.Client())
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}

		type callOutcome struct {
			status int
			err    error
		}
		results := make(chan callOutcome, 2)
		run := func() {
			resp, callErr := client.Get(endpoint)
			status := 0
			if resp != nil {
				status = resp.StatusCode
				closeResponse(resp)
			}
			results <- callOutcome{status: status, err: callErr}
		}
		go run()
		go run()

		testwait.Receive(t, "the second cold request to reach anonymous /mcp", req2Held)
		first := <-results
		if first.err != nil || first.status != http.StatusOK {
			t.Fatalf("first cold request = (%d, %v), want (200, nil)", first.status, first.err)
		}
		if _, found, err := store.LoadChallenge(endpoint); err != nil || found {
			t.Fatalf("expected no challenge after bare-401 bind, got found=%v err=%v", found, err)
		}

		unblockReq2()
		second := <-results
		if second.err != nil || second.status != http.StatusOK {
			t.Fatalf("second cold request after bind = (%d, %v), want (200, nil)", second.status, second.err)
		}

		ch, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want persisted challenge from cold-after-bind", ch, found, err)
		}
		if ch.ResourceMetadataURL != headerPRM {
			t.Fatalf("ResourceMetadataURL = %q, want %q", ch.ResourceMetadataURL, headerPRM)
		}
		if !slices.Contains(ch.Scopes, "cold:afterbind") {
			t.Fatalf("Scopes = %v, want cold:afterbind", ch.Scopes)
		}
		currentFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint: %v", err)
		}
		gotFP := clientBoundFingerprint(t, client)
		if gotFP != currentFP {
			t.Fatalf("bound fingerprint = %q, want current store fingerprint %q", gotFP, currentFP)
		}
	})

	t.Run("non-replayable cold-after-bind POST persists challenge before returning needs_auth", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()

		postHeld := make(chan struct{})
		releasePost := make(chan struct{})
		var releaseOnce sync.Once
		unblockPost := func() { releaseOnce.Do(func() { close(releasePost) }) }
		t.Cleanup(unblockPost)

		var srvURL, endpoint, headerPRM string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource/mcp":
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(srvURL, srvURL))
			case "/mcp":
				if r.Header.Get("Authorization") == "Bearer stored-cold-post-token" {
					w.WriteHeader(http.StatusOK)
					return
				}
				if r.Method == http.MethodGet {
					w.Header().Set("WWW-Authenticate", "Bearer")
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = io.Copy(io.Discard, r.Body)
				close(postHeld)
				<-releasePost
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="cold:nonreplay"`, headerPRM))
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"
		headerPRM = srvURL + "/header-only-nonreplay-prm"

		rec := seedTransportToken(t, store, srvURL, endpoint, "stored-cold-post-token", "stored-cold-post-refresh")
		rec.SignInID = "signin-cold-nonreplay"
		saveStoreTestToken(t, store, rec)

		auth := NewAuthenticator(store, srv.Client())
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}

		postErrCh := make(chan error, 1)
		go func() {
			large := bytes.Repeat([]byte("x"), maxReplayRequestBodyBytes+32)
			req, reqErr := http.NewRequest(http.MethodPost, endpoint, io.NopCloser(bytes.NewReader(large)))
			if reqErr != nil {
				postErrCh <- reqErr
				return
			}
			req.GetBody = nil
			resp, callErr := client.Do(req)
			if resp != nil {
				closeResponse(resp)
			}
			postErrCh <- callErr
		}()

		testwait.Receive(t, "the cold non-replayable POST to reach /mcp", postHeld)

		// Sibling cold GET binds the stored token while POST is in flight.
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("sibling GET = (%v, %v), want 200 OK", warm, err)
		}
		transportReadAllAndClose(t, warm)

		unblockPost()
		requireAuthErrorKind(t, <-postErrCh, ErrKindNeedsAuth)
		ch, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want persisted challenge", ch, found, err)
		}
		if ch.ResourceMetadataURL != headerPRM {
			t.Fatalf("ResourceMetadataURL = %q, want %q", ch.ResourceMetadataURL, headerPRM)
		}
		if !slices.Contains(ch.Scopes, "cold:nonreplay") {
			t.Fatalf("Scopes = %v, want cold:nonreplay", ch.Scopes)
		}
		currentFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint: %v", err)
		}
		gotFP := clientBoundFingerprint(t, client)
		if gotFP != currentFP {
			t.Fatalf("bound fingerprint = %q, want current store fingerprint %q", gotFP, currentFP)
		}
	})
}

func TestAuthenticator_ProactiveRefreshRotatedTokenRejectedPreservesChallenge(t *testing.T) {
	t.Parallel()
	store := newTestStore(t)
	cfg := transportTestConfig()
	oauthServer, script := newTransportOAuthServer(t)
	endpoint := oauthServer.URL + "/mcp"
	headerPRM := oauthServer.URL + "/proactive-rejected-prm"
	script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
	script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadata(oauthServer.URL))
	script.handle("/mcp",
		transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
		transportOKResponse(),
		transportChallengeResponse(headerPRM, "invalid_token", "fallback:scope"),
	)
	script.handle("/token", oauthScriptResponse{
		Status: http.StatusBadRequest,
		Body:   `{"error":"invalid_grant","error_description":"refresh token revoked"}`,
	})

	now := transportTestNow
	exp1 := now.Add(time.Hour)
	rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "tok-v1", "ref-v1")
	rec.SignInID = "signin-proactive-fallback"
	rec.SignInGeneration = 1
	rec.Expiry = &exp1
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
	if err := store.DeleteChallenge(endpoint); err != nil {
		t.Fatalf("DeleteChallenge: %v", err)
	}

	// Advance past tok-v1 expiry so warm RoundTrip enters proactive refresh
	// (status == 0). Hold TokenLock so another process finishes rotating
	// tok-v1 -> tok-v2 while this caller is waiting on TokenLock; attempt 0
	// reuses tok-v2 (attemptedRefresh == false), gets 401 with headerPRM +
	// fallback:scope, and attempt 1's fallback refresh fails invalid_grant.
	clockMu.Lock()
	currentNow = now.Add(2 * time.Hour)
	clockMu.Unlock()

	holder, err := store.AcquireTokenLock(context.Background(), oauthServer.URL, endpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock: %v", err)
	}
	released := false
	t.Cleanup(func() {
		if !released {
			holder.Unlock()
		}
	})
	waitingForLock := make(chan struct{})
	var contendOnce sync.Once
	store.onLockContention = func() {
		contendOnce.Do(func() { close(waitingForLock) })
	}

	errCh := make(chan error, 1)
	go func() {
		resp, callErr := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		errCh <- callErr
	}()

	testwait.Receive(t, "the proactive refresh to reach TokenLock contention", waitingForLock)

	exp2 := now.Add(4 * time.Hour)
	rotated := rec
	rotated.AccessToken = "tok-v2-rotated"
	rotated.RefreshToken = "ref-v2-revoked"
	rotated.Expiry = &exp2
	if err := holder.Save(rotated); err != nil {
		t.Fatalf("holder.Save: %v", err)
	}
	released = true
	holder.Unlock()

	requireAuthErrorKind(t, <-errCh, ErrKindReauthRequired)

	ch, found, err := store.LoadChallenge(endpoint)
	if err != nil || !found {
		t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want 401 challenge preserved after failed fallback refresh", ch, found, err)
	}
	if ch.ResourceMetadataURL != headerPRM {
		t.Fatalf("ResourceMetadataURL = %q, want %q", ch.ResourceMetadataURL, headerPRM)
	}
	if !slices.Contains(ch.Scopes, "fallback:scope") {
		t.Fatalf("Scopes = %v, want fallback:scope", ch.Scopes)
	}
}

func TestAuthenticator_ColdChallengeHandlesConcurrentSameSignInRotation(t *testing.T) {
	t.Parallel()

	expiredAt := transportTestNow.Add(-time.Minute)
	for _, tc := range []struct {
		name         string
		initialID    string
		refreshedTok string
		acceptAuth   string
		mutate       func(rec TokenRecord) TokenRecord
		wantErrKind  AuthErrorKind
		wantAuths    []string
	}{
		{
			name:       "adopts concurrent same-sign-in rotation during discovery",
			initialID:  "signin-cold-rotate",
			acceptAuth: "Bearer rotated-during-discovery",
			mutate: func(rec TokenRecord) TokenRecord {
				rec.AccessToken = "rotated-during-discovery"
				rec.RefreshToken = "refresh-v2"
				return rec
			},
			wantAuths: []string{"Bearer rotated-during-discovery"},
		},
		{
			name:         "hands off to refresh when same-sign-in rotation during discovery yields expired record",
			initialID:    "signin-cold-rotate-expired",
			refreshedTok: "refreshed-after-cold-rotate",
			acceptAuth:   "Bearer refreshed-after-cold-rotate",
			mutate: func(rec TokenRecord) TokenRecord {
				rec.AccessToken = "rotated-but-expired"
				rec.RefreshToken = "refresh-v2"
				rec.Expiry = &expiredAt
				return rec
			},
			wantAuths: []string{"Bearer refreshed-after-cold-rotate"},
		},
		{
			name:      "refuses concurrent account switch during discovery",
			initialID: "signin-account-a",
			mutate: func(rec TokenRecord) TokenRecord {
				rec.SignInID = "signin-account-b"
				rec.AccessToken = "account-b-token"
				return rec
			},
			wantErrKind: ErrKindNeedsAuth,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			cfg := transportTestConfig()

			asHeld := make(chan struct{})
			releaseAS := make(chan struct{})
			var heldOnce, releaseOnce sync.Once
			unblockAS := func() { releaseOnce.Do(func() { close(releaseAS) }) }
			t.Cleanup(unblockAS)

			var srvURL, endpoint string
			var seenAuthMu sync.Mutex
			var seenAuths []string
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/prm":
					_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
				case "/.well-known/oauth-authorization-server":
					heldOnce.Do(func() { close(asHeld) })
					<-releaseAS
					_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(srvURL, srvURL))
				case "/token":
					if tc.refreshedTok == "" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					_ = json.NewEncoder(w).Encode(flowTestTokenSuccess(tc.refreshedTok, "refresh-v3", "files:read"))
				case "/mcp":
					authHeader := r.Header.Get("Authorization")
					if authHeader == "" {
						w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, srvURL+"/prm"))
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					seenAuthMu.Lock()
					seenAuths = append(seenAuths, authHeader)
					seenAuthMu.Unlock()
					if tc.acceptAuth == "" || authHeader == tc.acceptAuth {
						w.WriteHeader(http.StatusOK)
						return
					}
					w.WriteHeader(http.StatusUnauthorized)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			srvURL = srv.URL
			endpoint = srvURL + "/mcp"

			rec := seedTransportToken(t, store, srvURL, endpoint, "initial-before-discovery", "refresh-v1")
			rec.SignInID = tc.initialID
			rec.SignInGeneration = 1
			saveStoreTestToken(t, store, rec)

			client := transportNewClient(t, store, srv.Client(), endpoint, cfg)
			type outcome struct {
				status int
				err    error
			}
			done := make(chan outcome, 1)
			go func() {
				resp, callErr := client.Get(endpoint)
				status := 0
				if resp != nil {
					status = resp.StatusCode
					closeResponse(resp)
				}
				done <- outcome{status: status, err: callErr}
			}()

			testwait.Receive(t, "the cold discovery to reach the AS metadata fetch", asHeld)

			saveStoreTestToken(t, store, tc.mutate(rec))
			unblockAS()

			out := <-done
			if tc.wantErrKind != "" {
				requireAuthErrorKind(t, out.err, tc.wantErrKind)
			} else if out.err != nil || out.status != http.StatusOK {
				t.Fatalf("cold GET = (%d, %v), want (200, nil)", out.status, out.err)
			}
			seenAuthMu.Lock()
			got := slices.Clone(seenAuths)
			seenAuthMu.Unlock()
			if !slices.Equal(got, tc.wantAuths) {
				t.Fatalf("seen Authorization headers = %v, want %v", got, tc.wantAuths)
			}
		})
	}
}

func TestAuthenticator_RefreshRequestScopes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		grantedScopes  []string
		cfgScopes      []string
		prmScopes      []string
		warmChallenge  string
		proactive      bool
		wantScope      string
		wantScopeField bool
	}{
		{
			name:           "covered 401 challenge scope overrides config and PRM",
			grantedScopes:  []string{"files:read", "files:write"},
			cfgScopes:      []string{"files:read"},
			prmScopes:      []string{"files:read", "files:write"},
			warmChallenge:  "files:write",
			wantScope:      "files:write",
			wantScopeField: true,
		},
		{
			name:           "covered config scope overrides PRM when no challenge scope",
			grantedScopes:  []string{"files:read", "files:write"},
			cfgScopes:      []string{"files:read"},
			prmScopes:      []string{"files:read", "files:write"},
			wantScope:      "files:read",
			wantScopeField: true,
		},
		{
			name:           "covered PRM scopes used when no challenge or config scopes",
			grantedScopes:  []string{"prm:read", "prm:write"},
			prmScopes:      []string{"prm:read", "prm:write"},
			wantScope:      "prm:read prm:write",
			wantScopeField: true,
		},
		{
			name:           "no challenge, config, or PRM scopes omits scope parameter",
			grantedScopes:  []string{"files:read"},
			wantScopeField: false,
		},
		{
			name:           "proactive refresh without challenge uses covered config scopes",
			grantedScopes:  []string{"files:read", "cfg:proactive"},
			cfgScopes:      []string{"cfg:proactive"},
			prmScopes:      []string{"files:read", "cfg:proactive"},
			proactive:      true,
			wantScope:      "cfg:proactive",
			wantScopeField: true,
		},
		{
			name:           "narrow-grant expired token against broader PRM stays within granted scopes",
			grantedScopes:  []string{"files:read"},
			prmScopes:      []string{"files:read", "files:write", "admin:all"},
			proactive:      true,
			wantScope:      "files:read",
			wantScopeField: true,
		},
		{
			name:           "uncovered 401 challenge scope does not expand past granted scopes",
			grantedScopes:  []string{"files:read"},
			cfgScopes:      []string{"files:read", "files:write"},
			prmScopes:      []string{"files:read", "files:write"},
			warmChallenge:  "files:write",
			wantScope:      "files:read",
			wantScopeField: true,
		},
		{
			name:           "unknown grant omits scope parameter even when config and PRM advertise scopes",
			grantedScopes:  nil,
			cfgScopes:      []string{"cfg:scope"},
			prmScopes:      []string{"prm:read", "prm:write"},
			proactive:      true,
			wantScopeField: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			cfg := transportTestConfig()
			cfg.Scopes = tc.cfgScopes
			oauthServer, script := newTransportOAuthServer(t)
			endpoint := oauthServer.URL + "/mcp"
			script.handleJSON("/prm", flowTestProtectedResource(endpoint, tc.prmScopes, oauthServer.URL))
			script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadata(oauthServer.URL))
			if tc.proactive {
				script.handle("/mcp",
					transportChallengeResponse(oauthServer.URL+"/prm", "", ""),
					transportOKResponse(),
					transportOKResponse(),
				)
			} else {
				script.handle("/mcp",
					transportChallengeResponse(oauthServer.URL+"/prm", "", ""),
					transportOKResponse(),
					transportChallengeResponse(oauthServer.URL+"/prm", "invalid_token", tc.warmChallenge),
					transportOKResponse(),
				)
			}
			script.handleJSON("/token", flowTestTokenSuccess("refreshed-tok", "rotated-ref", tc.wantScope))

			rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "initial-tok", "initial-ref")
			rec.GrantedScopes = tc.grantedScopes
			rec.SignInID = "signin-refresh-scope"
			saveStoreTestToken(t, store, rec)

			now := transportTestNow
			var nowMu sync.Mutex
			auth := NewAuthenticator(store, oauthServer.Client)
			auth.Now = func() time.Time {
				nowMu.Lock()
				defer nowMu.Unlock()
				return now
			}
			client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			warm, err := client.Get(endpoint)
			if err != nil || warm.StatusCode != http.StatusOK {
				t.Fatalf("warm GET = (%v, %v), want 200", warm, err)
			}
			transportReadAllAndClose(t, warm)

			if tc.proactive {
				expired := transportTestNow.Add(-time.Minute)
				rec.Expiry = &expired
				saveStoreTestToken(t, store, rec)
			}
			resp, err := client.Get(endpoint)
			if err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("second GET = (%v, %v), want 200", resp, err)
			}
			transportReadAllAndClose(t, resp)

			tokenReqs := oauthServer.RequestsAt("/token")
			if len(tokenReqs) != 1 {
				t.Fatalf("/token request count = %d, want 1", len(tokenReqs))
			}
			form, err := url.ParseQuery(string(tokenReqs[0].Body))
			if err != nil {
				t.Fatalf("ParseQuery: %v", err)
			}
			if form.Has("scope") != tc.wantScopeField || form.Get("scope") != tc.wantScope {
				t.Fatalf("refresh scope = (present=%v, %q), want (present=%v, %q)", form.Has("scope"), form.Get("scope"), tc.wantScopeField, tc.wantScope)
			}
		})
	}
}

func TestAuthenticator_ColdMultiIssuerFallbackOrdering(t *testing.T) {
	t.Parallel()

	setupMultiIssuer := func(t *testing.T, suffixes ...string) (*Store, *oauthTestServer, *oauthScript, string, Config, []string) {
		t.Helper()
		store := newTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		issuers := make([]string, len(suffixes))
		for i, suffix := range suffixes {
			iss := oauthServer.URL + "/" + suffix
			issuers[i] = iss
			script.handleJSON("/.well-known/oauth-authorization-server/"+suffix, flowTestAuthMetadata(iss, func(meta map[string]any) {
				meta["token_endpoint"] = iss + "/token"
				meta["authorization_response_iss_parameter_supported"] = true
			}))
		}
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, issuers...))
		return store, oauthServer, script, endpoint, transportTestConfig(), issuers
	}
	seedIssuerRecord := func(t *testing.T, store *Store, issuer, endpoint, access, refresh string, gen int64, state TokenState, expiry *time.Time) {
		t.Helper()
		rec := seedTransportToken(t, store, issuer, endpoint, access, refresh)
		rec.TokenEndpoint = issuer + "/token"
		rec.SignInGeneration = gen
		rec.State = state
		rec.Expiry = expiry
		saveStoreTestToken(t, store, rec)
	}

	for _, tc := range []struct {
		name       string
		suffixes   []string
		gens       [2]int64
		wantSuffix string
	}{
		{
			name:       "non-usable multi-issuer fallback picks newest sign-in generation over lower advertised index",
			suffixes:   []string{"issuer-a", "issuer-b"},
			gens:       [2]int64{1, 2},
			wantSuffix: "issuer-b",
		},
		{
			name:       "non-usable multi-issuer fallback breaks equal generation ties by lexical issuer order",
			suffixes:   []string{"issuer-z", "issuer-a"},
			gens:       [2]int64{1, 1},
			wantSuffix: "issuer-a",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, oauthServer, script, endpoint, cfg, issuers := setupMultiIssuer(t, tc.suffixes...)
			script.handle("/mcp", transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"))
			for i, iss := range issuers {
				seedIssuerRecord(t, store, iss, endpoint, "tok-"+tc.suffixes[i], "", tc.gens[i], TokenStateReauthRequired, nil)
			}
			client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
			resp, err := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			authErr := requireAuthErrorKind(t, err, ErrKindReauthRequired)
			if want := oauthServer.URL + "/" + tc.wantSuffix; authErr.Issuer != want {
				t.Fatalf("cold multi-issuer error issuer = %q, want %q", authErr.Issuer, want)
			}
		})
	}

	t.Run("usable multi-issuer selection preserves advertised order over newer generation", func(t *testing.T) {
		t.Parallel()
		store, oauthServer, script, endpoint, cfg, issuers := setupMultiIssuer(t, "issuer-a", "issuer-b")
		script.handle("/mcp",
			transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
			transportOKResponse(),
		)
		seedIssuerRecord(t, store, issuers[0], endpoint, "tok-a-live", "ref-a", 1, TokenStateOK, nil)
		seedIssuerRecord(t, store, issuers[1], endpoint, "tok-b-live", "ref-b", 2, TokenStateOK, nil)

		client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
		transportWarmUp(t, client, endpoint)
		mcpReqs := oauthServer.RequestsAt("/mcp")
		if len(mcpReqs) != 2 || mcpReqs[1].Header.Get("Authorization") != "Bearer tok-a-live" {
			t.Fatalf("/mcp requests = %+v, want advertised-first Bearer tok-a-live", mcpReqs)
		}
	})

	expiredAt := transportTestNow.Add(-time.Minute)
	type issuerSeed struct {
		suffix  string
		gen     int64
		state   TokenState
		expiry  *time.Time
		refresh string
	}
	for _, tc := range []struct {
		name            string
		seeds           [2]issuerSeed
		wantStatusIss   string
		wantStatusState ServerAuthState
		wantErrKind     AuthErrorKind
		wantAuth        string
		wantZeroToken   string
		wantOneToken    string
	}{
		{
			name: "expired older-issuer gen1 does not mask newer gen2 reauth_required",
			seeds: [2]issuerSeed{
				{suffix: "issuer-a", gen: 1, state: TokenStateOK, expiry: &expiredAt, refresh: "ref-a"},
				{suffix: "issuer-b", gen: 2, state: TokenStateReauthRequired, refresh: "ref-b"},
			},
			wantStatusIss:   "issuer-b",
			wantStatusState: AuthStateReauthRequired,
			wantErrKind:     ErrKindReauthRequired,
			wantZeroToken:   "/issuer-a/token",
		},
		{
			name: "expired older-issuer gen1 does not mask newer gen2 expired non-refreshable",
			seeds: [2]issuerSeed{
				{suffix: "issuer-a", gen: 1, state: TokenStateOK, expiry: &expiredAt, refresh: "ref-a"},
				{suffix: "issuer-b", gen: 2, state: TokenStateOK, expiry: &expiredAt, refresh: ""},
			},
			wantStatusIss:   "issuer-b",
			wantStatusState: AuthStateReauthRequired,
			wantErrKind:     ErrKindReauthRequired,
			wantZeroToken:   "/issuer-a/token",
		},
		{
			name: "expired multi-issuer prefers newer sign-in generation over lower advertised index",
			seeds: [2]issuerSeed{
				{suffix: "issuer-a", gen: 1, state: TokenStateOK, expiry: &expiredAt, refresh: "ref-a"},
				{suffix: "issuer-b", gen: 2, state: TokenStateOK, expiry: &expiredAt, refresh: "ref-b"},
			},
			wantAuth:      "Bearer refreshed-issuer-b",
			wantZeroToken: "/issuer-a/token",
			wantOneToken:  "/issuer-b/token",
		},
		{
			name: "equal-generation tie prefers expired refreshable over reauth_required",
			seeds: [2]issuerSeed{
				{suffix: "issuer-z", gen: 1, state: TokenStateReauthRequired, refresh: "ref-z"},
				{suffix: "issuer-a", gen: 1, state: TokenStateOK, expiry: &expiredAt, refresh: "ref-a"},
			},
			wantStatusIss: "issuer-a",
			wantAuth:      "Bearer refreshed-issuer-a",
		},
		{
			name: "two expired refreshable same-generation issuers break ties lexically",
			seeds: [2]issuerSeed{
				{suffix: "issuer-z", gen: 1, state: TokenStateOK, expiry: &expiredAt, refresh: "ref-z"},
				{suffix: "issuer-a", gen: 1, state: TokenStateOK, expiry: &expiredAt, refresh: "ref-a"},
			},
			wantStatusIss: "issuer-a",
			wantAuth:      "Bearer refreshed-issuer-a",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, oauthServer, script, endpoint, cfg, issuers := setupMultiIssuer(t, tc.seeds[0].suffix, tc.seeds[1].suffix)
			for i, seed := range tc.seeds {
				script.handleJSON("/"+seed.suffix+"/token", flowTestTokenSuccess("refreshed-"+seed.suffix, "ref-2-"+seed.suffix, "files:read"))
				seedIssuerRecord(t, store, issuers[i], endpoint, "tok-"+seed.suffix, seed.refresh, seed.gen, seed.state, seed.expiry)
			}
			script.handle("/mcp",
				transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
				transportOKResponse(),
			)

			if tc.wantStatusIss != "" {
				mgr := NewTokenManager(store, ManagerOptions{Now: func() time.Time { return transportTestNow }})
				status, err := mgr.StatusForConfig(context.Background(), endpoint, cfg)
				if err != nil {
					t.Fatalf("StatusForConfig: %v", err)
				}
				wantIss := oauthServer.URL + "/" + tc.wantStatusIss
				if status.Issuer != wantIss || (tc.wantStatusState != "" && status.State != tc.wantStatusState) {
					t.Fatalf("StatusForConfig = (%+v), want issuer=%q state=%q", status, wantIss, tc.wantStatusState)
				}
			}

			client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
			resp, reqErr := client.Get(endpoint)
			if tc.wantErrKind != "" {
				if resp != nil {
					closeResponse(resp)
				}
				authErr := requireAuthErrorKind(t, reqErr, tc.wantErrKind)
				if wantIss := oauthServer.URL + "/" + tc.wantStatusIss; authErr.Issuer != wantIss {
					t.Fatalf("cold error issuer = %q, want %q", authErr.Issuer, wantIss)
				}
				if got := len(oauthServer.RequestsAt("/mcp")); got != 1 {
					t.Fatalf("/mcp request count = %d, want 1", got)
				}
			} else {
				if reqErr != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("cold GET = (%v, %v), want 200 OK", resp, reqErr)
				}
				transportReadAllAndClose(t, resp)
				mcpReqs := oauthServer.RequestsAt("/mcp")
				if len(mcpReqs) != 2 || mcpReqs[1].Header.Get("Authorization") != tc.wantAuth {
					t.Fatalf("/mcp requests = %+v, want %q", mcpReqs, tc.wantAuth)
				}
			}
			if tc.wantZeroToken != "" {
				if got := len(oauthServer.RequestsAt(tc.wantZeroToken)); got != 0 {
					t.Fatalf("%s requests = %d, want 0", tc.wantZeroToken, got)
				}
			}
			if tc.wantOneToken != "" {
				if got := len(oauthServer.RequestsAt(tc.wantOneToken)); got != 1 {
					t.Fatalf("%s requests = %d, want 1", tc.wantOneToken, got)
				}
			}
		})
	}
}

func TestAuthenticator_DispatchedRefreshTimeoutPersistsChallengeAndFingerprint(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		scope          string
		prmPath        string
		refreshTimeout time.Duration
		abandonRequest bool
	}{
		{
			name:           "foreground dispatched refresh timeout records challenge and updates bound fingerprint",
			scope:          "audit:timeout",
			prmPath:        "/header-timeout-prm",
			refreshTimeout: 50 * time.Millisecond,
		},
		{
			name:           "abandoned detached dispatched refresh timeout records challenge and updates bound fingerprint",
			scope:          "audit:abandoned",
			prmPath:        "/header-abandoned-prm",
			refreshTimeout: 100 * time.Millisecond,
			abandonRequest: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			cfg := transportTestConfig()

			var srvURL, endpoint, headerPRM string
			var mcpCalls atomic.Int32
			tokenStarted := make(chan struct{})
			var startOnce sync.Once
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/prm":
					_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
				case "/.well-known/oauth-authorization-server":
					_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(srvURL, srvURL))
				case "/mcp":
					switch mcpCalls.Add(1) {
					case 1:
						w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, srvURL+"/prm"))
						w.WriteHeader(http.StatusUnauthorized)
					case 2:
						w.WriteHeader(http.StatusOK)
					default:
						w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, error="invalid_token", scope=%q`, headerPRM, tc.scope))
						w.WriteHeader(http.StatusUnauthorized)
					}
				case "/token":
					_, _ = io.Copy(io.Discard, r.Body)
					// Remove any challenge written before refresh so only the terminal
					// timeout path can persist it.
					_ = store.DeleteChallenge(endpoint)
					startOnce.Do(func() { close(tokenStarted) })
					<-r.Context().Done()
					panic(http.ErrAbortHandler) // returning would send an empty 200
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			srvURL = srv.URL
			endpoint = srvURL + "/mcp"
			headerPRM = srvURL + tc.prmPath

			rec := seedTransportToken(t, store, srvURL, endpoint, "warm-tok-1", "warm-ref-1")
			rec.SignInID = "signin-" + tc.scope
			saveStoreTestToken(t, store, rec)

			auth := NewAuthenticator(store, srv.Client())
			auth.Now = func() time.Time { return transportTestNow }
			auth.Manager = NewTokenManager(store, ManagerOptions{
				HTTPClient:     srv.Client(),
				Now:            auth.Now,
				RefreshTimeout: tc.refreshTimeout,
			})
			t.Cleanup(func() { _ = auth.WaitPendingRefreshes(context.Background()) })

			client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			transportWarmUp(t, client, endpoint)

			if tc.abandonRequest {
				reqCtx, cancelReq := context.WithCancel(context.Background())
				defer cancelReq()
				req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
				if err != nil {
					t.Fatalf("NewRequestWithContext: %v", err)
				}
				errCh := make(chan error, 1)
				go func() {
					resp, callErr := client.Do(req)
					if resp != nil {
						closeResponse(resp)
					}
					errCh <- callErr
				}()
				testwait.Receive(t, "the dispatched refresh to reach /token", tokenStarted)
				cancelReq()
				requireAuthErrorKind(t, <-errCh, ErrKindTransient)
				if waitErr := auth.WaitPendingRefreshes(context.Background()); waitErr != nil {
					t.Fatalf("WaitPendingRefreshes: %v", waitErr)
				}
			} else {
				resp, err := client.Get(endpoint)
				if resp != nil {
					closeResponse(resp)
				}
				requireAuthErrorKind(t, err, ErrKindReauthRequired)
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("error = %v, want wrapped context.DeadlineExceeded", err)
				}
			}

			stored := transportMustLoadToken(t, store, srvURL, endpoint)
			if stored.State != TokenStateReauthRequired {
				t.Fatalf("token state = %q, want reauth_required", stored.State)
			}
			ch := transportMustLoadChallenge(t, store, endpoint)
			if ch.ResourceMetadataURL != headerPRM || !slices.Contains(ch.Scopes, tc.scope) {
				t.Fatalf("LoadChallenge = %+v, want headerPRM=%q and scope=%q", ch, headerPRM, tc.scope)
			}
			currentFP, fpErr := store.CredentialFingerprint(endpoint)
			if fpErr != nil {
				t.Fatalf("CredentialFingerprint: %v", fpErr)
			}
			gotFP := clientBoundFingerprint(t, client)
			if gotFP != currentFP {
				t.Fatalf("bound fingerprint = %q, want current store fingerprint %q", gotFP, currentFP)
			}
		})
	}

	t.Run("genuinely transient unsent refresh timeout still skips challenge capture", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()

		var srvURL, endpoint string
		var mcpCalls atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/prm":
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(srvURL, srvURL))
			case "/mcp":
				switch mcpCalls.Add(1) {
				case 1:
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, srvURL+"/prm"))
					w.WriteHeader(http.StatusUnauthorized)
				case 2:
					w.WriteHeader(http.StatusOK)
				default:
					// Plain Bearer 401 without metadata/scope skips pre-refresh
					// recordBoundChallengeBestEffort so only refreshAndRetry could write.
					w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
					w.WriteHeader(http.StatusUnauthorized)
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		rec := seedTransportToken(t, store, srvURL, endpoint, "warm-tok-unsent", "warm-ref-unsent")
		rec.SignInID = "signin-unsent-timeout"
		saveStoreTestToken(t, store, rec)

		unsentClient := &http.Client{
			Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return nil, context.DeadlineExceeded
			}),
		}
		auth := NewAuthenticator(store, srv.Client())
		auth.Now = func() time.Time { return transportTestNow }
		auth.Manager = NewTokenManager(store, ManagerOptions{
			HTTPClient: unsentClient,
			Now:        auth.Now,
		})
		t.Cleanup(func() { _ = auth.WaitPendingRefreshes(context.Background()) })

		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET = (%v, %v), want 200 OK", warm, err)
		}
		transportReadAllAndClose(t, warm)
		if err := store.DeleteChallenge(endpoint); err != nil {
			t.Fatalf("DeleteChallenge: %v", err)
		}

		resp, err := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		requireAuthErrorKind(t, err, ErrKindTransient)
		if ch, found, loadErr := store.LoadChallenge(endpoint); loadErr != nil || found {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want no challenge persisted on transient timeout", ch, found, loadErr)
		}
	})
}

func TestAuthenticator_Warm401RetryPreservesPriorChallenge(t *testing.T) {
	t.Parallel()

	t.Run("401 with metadata and scope -> refresh -> bare 401 preserves stored metadata, scopes, and error scopes", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		headerPRM := oauthServer.URL + "/header-only-prm-bare401"
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
		script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadata(oauthServer.URL))
		script.handle("/mcp",
			transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportChallengeResponse(headerPRM, "invalid_token", "audit:first"),
			oauthScriptResponse{
				Status:  http.StatusUnauthorized,
				Headers: map[string]string{"WWW-Authenticate": "Bearer"},
			},
		)
		script.handleJSON("/token", flowTestTokenSuccess("warm-bare-v2", "warm-bare-refresh-v2", "files:read"))

		rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "warm-bare-v1", "warm-bare-refresh-v1")
		rec.SignInID = "signin-warm-bare401"
		saveStoreTestToken(t, store, rec)

		auth := NewAuthenticator(store, oauthServer.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}

		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET = (%v, %v), want 200 OK", warm, err)
		}
		transportReadAllAndClose(t, warm)
		if err := store.DeleteChallenge(endpoint); err != nil {
			t.Fatalf("DeleteChallenge: %v", err)
		}

		resp, err := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := requireAuthErrorKind(t, err, ErrKindReauthRequired)
		if !slices.Contains(authErr.Scopes, "audit:first") {
			t.Fatalf("AuthError.Scopes = %v, want audit:first preserved from initial 401", authErr.Scopes)
		}

		ch, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want persisted challenge", ch, found, err)
		}
		if ch.ResourceMetadataURL != headerPRM {
			t.Fatalf("ResourceMetadataURL = %q, want %q", ch.ResourceMetadataURL, headerPRM)
		}
		if !slices.Contains(ch.Scopes, "audit:first") {
			t.Fatalf("stored Scopes = %v, want audit:first preserved", ch.Scopes)
		}
	})

	t.Run("401 with metadata and scope -> refresh -> 403 insufficient_scope without metadata preserves PRM, scopes, and required scopes", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		headerPRM := oauthServer.URL + "/header-only-prm-403"
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, oauthServer.URL))
		script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadata(oauthServer.URL))
		script.handle("/mcp",
			transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
			transportOKResponse(),
			transportChallengeResponse(headerPRM, "invalid_token", "audit:first"),
			oauthScriptResponse{
				Status:  http.StatusForbidden,
				Headers: map[string]string{"WWW-Authenticate": `Bearer error="insufficient_scope", scope="admin:write"`},
			},
		)
		script.handleJSON("/token", flowTestTokenSuccess("warm-403-v2", "warm-403-refresh-v2", "files:read"))

		rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "warm-403-v1", "warm-403-refresh-v1")
		rec.SignInID = "signin-warm-403"
		saveStoreTestToken(t, store, rec)

		auth := NewAuthenticator(store, oauthServer.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}

		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET = (%v, %v), want 200 OK", warm, err)
		}
		transportReadAllAndClose(t, warm)
		if err := store.DeleteChallenge(endpoint); err != nil {
			t.Fatalf("DeleteChallenge: %v", err)
		}
		oauthServer.ResetRequests()

		resp, err := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := requireAuthErrorKind(t, err, ErrKindInsufficientScope)
		if !slices.Equal(authErr.Scopes, []string{"admin:write"}) {
			t.Fatalf("AuthError.Scopes = %v, want [admin:write]", authErr.Scopes)
		}
		if got := len(oauthServer.RequestsAt("/mcp")); got != 2 {
			t.Fatalf("/mcp requests = %d, want 2 (no automatic retry on 403)", got)
		}

		ch, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want persisted challenge", ch, found, err)
		}
		if ch.ResourceMetadataURL != headerPRM {
			t.Fatalf("ResourceMetadataURL = %q, want %q", ch.ResourceMetadataURL, headerPRM)
		}
		if !slices.Contains(ch.Scopes, "audit:first") {
			t.Fatalf("stored Scopes = %v, want audit:first preserved from initial 401", ch.Scopes)
		}
		if !slices.Contains(ch.RequiredScopes, "admin:write") {
			t.Fatalf("stored RequiredScopes = %v, want admin:write", ch.RequiredScopes)
		}
		tok, found, err := store.LoadToken(oauthServer.URL, endpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = (%+v, found=%v, err=%v)", tok, found, err)
		}
		if !slices.Contains(tok.PendingRequiredScopes, "admin:write") {
			t.Fatalf("token PendingRequiredScopes = %v, want admin:write", tok.PendingRequiredScopes)
		}
	})

	t.Run("401 with metadata and scope -> refresh -> retry transport error persists prior challenge", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()

		var srvURL, endpoint, headerPRM string
		var mcpCalls atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/prm":
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(srvURL, srvURL))
			case "/token":
				_ = json.NewEncoder(w).Encode(flowTestTokenSuccess("warm-err-v2", "warm-err-refresh-v2", "files:read"))
			case "/mcp":
				switch mcpCalls.Add(1) {
				case 1:
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, srvURL+"/prm"))
					w.WriteHeader(http.StatusUnauthorized)
				case 2:
					w.WriteHeader(http.StatusOK)
				case 3:
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, error="invalid_token", scope="audit:transport"`, headerPRM))
					w.WriteHeader(http.StatusUnauthorized)
				default:
					// Abruptly sever the TLS connection on retry to produce a real transport error.
					hj, ok := w.(http.Hijacker)
					if !ok {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					conn, _, hijackErr := hj.Hijack()
					if hijackErr == nil {
						_ = conn.Close()
					}
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"
		headerPRM = srvURL + "/header-only-prm-transport-err"

		rec := seedTransportToken(t, store, srvURL, endpoint, "warm-err-v1", "warm-err-refresh-v1")
		rec.SignInID = "signin-warm-transport-err"
		saveStoreTestToken(t, store, rec)

		auth := NewAuthenticator(store, srv.Client())
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}

		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET = (%v, %v), want 200 OK", warm, err)
		}
		transportReadAllAndClose(t, warm)
		if err := store.DeleteChallenge(endpoint); err != nil {
			t.Fatalf("DeleteChallenge: %v", err)
		}

		resp, err := client.Post(endpoint, "application/json", bytes.NewReader([]byte(`{"jsonrpc":"2.0","method":"ping"}`)))
		if resp != nil {
			closeResponse(resp)
		}
		if err == nil {
			t.Fatal("retry POST after hijacked close succeeded, want transport error")
		}

		ch, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want persisted challenge from initial 401", ch, found, err)
		}
		if ch.ResourceMetadataURL != headerPRM {
			t.Fatalf("ResourceMetadataURL = %q, want %q", ch.ResourceMetadataURL, headerPRM)
		}
		if !slices.Contains(ch.Scopes, "audit:transport") {
			t.Fatalf("stored Scopes = %v, want audit:transport preserved", ch.Scopes)
		}
	})
}

type trackingLargeBody struct {
	reader     io.Reader
	closeCount atomic.Int32
}

func newTrackingLargeBody() *trackingLargeBody {
	return &trackingLargeBody{
		reader: bytes.NewReader(bytes.Repeat([]byte("b"), maxReplayRequestBodyBytes+64)),
	}
}

func (b *trackingLargeBody) Read(p []byte) (int, error) {
	return b.reader.Read(p)
}

func (b *trackingLargeBody) Close() error {
	b.closeCount.Add(1)
	return nil
}

func TestAuthenticator_NonReplayableBodyClosedOnPreSendErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		wantKind AuthErrorKind
		custom   func(t *testing.T, store *Store, oauthServer *oauthTestServer, cfg Config) (*http.Client, string)
		mutate   func(t *testing.T, store *Store, script *oauthScript, client *http.Client, endpoint string, rec TokenRecord)
	}{
		{
			name:     "credential deleted before warm request",
			wantKind: ErrKindNeedsAuth,
			mutate: func(t *testing.T, store *Store, _ *oauthScript, _ *http.Client, endpoint string, _ TokenRecord) {
				if _, err := NewTokenManager(store, ManagerOptions{}).Logout(context.Background(), endpoint); err != nil {
					t.Fatalf("Logout: %v", err)
				}
			},
		},
		{
			name:     "cleared credential",
			wantKind: ErrKindNeedsAuth,
			mutate: func(t *testing.T, store *Store, _ *oauthScript, client *http.Client, endpoint string, _ TokenRecord) {
				if _, err := NewTokenManager(store, ManagerOptions{}).Logout(context.Background(), endpoint); err != nil {
					t.Fatalf("Logout: %v", err)
				}
				// Trigger credential clear on a prior GET so next POST hits `if cleared`.
				if resp, _ := client.Get(endpoint); resp != nil {
					closeResponse(resp)
				}
			},
		},
		{
			name:     "reauth_required credential",
			wantKind: ErrKindReauthRequired,
			mutate: func(t *testing.T, store *Store, _ *oauthScript, _ *http.Client, _ string, rec TokenRecord) {
				rec.State = TokenStateReauthRequired
				saveStoreTestToken(t, store, rec)
			},
		},
		{
			name:     "failed proactive refresh",
			wantKind: ErrKindReauthRequired,
			mutate: func(t *testing.T, store *Store, script *oauthScript, _ *http.Client, _ string, rec TokenRecord) {
				script.handle("/token", oauthScriptResponse{
					Status: http.StatusBadRequest,
					Body:   `{"error":"invalid_grant"}`,
				})
				expiredAt := transportTestNow.Add(-time.Minute)
				rec.Expiry = &expiredAt
				saveStoreTestToken(t, store, rec)
			},
		},
		{
			name:     "insecure non-loopback HTTP endpoint",
			wantKind: ErrKindConfiguration,
			custom: func(t *testing.T, store *Store, oauthServer *oauthTestServer, cfg Config) (*http.Client, string) {
				insecureEndpoint := "http://remote.example.test/mcp"
				rec := seedTransportToken(t, store, oauthServer.URL, insecureEndpoint, "tok-insecure", "ref-insecure")
				rec.SignInID = "signin-close-insecure"
				expiredAt := transportTestNow.Add(-time.Minute)
				rec.Expiry = &expiredAt
				saveStoreTestToken(t, store, rec)
				client := transportNewClientWithNow(t, store, oauthServer.Client, insecureEndpoint, cfg, transportTestNow)
				client.Transport.(*authenticatingTransport).setCredential(credentialFromRecord(rec), "other-fp")
				return client, insecureEndpoint
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newTransportTestEnv(t)
			var client *http.Client
			targetURL := env.endpoint
			if tc.custom != nil {
				client, targetURL = tc.custom(t, env.store, env.server, env.cfg)
			} else {
				env.script.handle("/mcp",
					transportChallengeResponse(env.server.URL+"/prm", "", "files:read"),
					transportOKResponse(),
				)
				rec := seedTransportToken(t, env.store, env.server.URL, env.endpoint, "tok-1", "ref-1")
				rec.SignInID = "signin-close-" + tc.name
				saveStoreTestToken(t, env.store, rec)
				client = transportNewClient(t, env.store, env.server.Client, env.endpoint, env.cfg)
				transportWarmUp(t, client, env.endpoint)
				tc.mutate(t, env.store, env.script, client, env.endpoint, rec)
			}
			body := newTrackingLargeBody()
			req, err := http.NewRequest(http.MethodPost, targetURL, body)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.GetBody = nil
			resp, err := client.Do(req)
			if resp != nil {
				closeResponse(resp)
			}
			requireAuthErrorKind(t, err, tc.wantKind)
			if got := body.closeCount.Load(); got != 1 {
				t.Fatalf("body Close() count = %d, want 1", got)
			}
		})
	}
}

func requireChallengeMetadataScope(t *testing.T, store *Store, endpoint, wantPRM, wantScope string) *ChallengeRecord {
	t.Helper()
	ch, found, err := store.LoadChallenge(endpoint)
	if err != nil || !found {
		t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want persisted challenge", ch, found, err)
	}
	if ch.ResourceMetadataURL != wantPRM {
		t.Fatalf("ResourceMetadataURL = %q, want %q", ch.ResourceMetadataURL, wantPRM)
	}
	if !slices.Contains(ch.Scopes, wantScope) {
		t.Fatalf("Scopes = %v, want %q preserved", ch.Scopes, wantScope)
	}
	return ch
}

func requirePersistedChallengeFingerprint(t *testing.T, store *Store, client *http.Client, endpoint, wantPRM, wantScope string) {
	t.Helper()
	requireChallengeMetadataScope(t, store, endpoint, wantPRM, wantScope)
	currentFP, err := store.CredentialFingerprint(endpoint)
	if err != nil {
		t.Fatalf("CredentialFingerprint: %v", err)
	}
	if gotFP := clientBoundFingerprint(t, client); gotFP != currentFP {
		t.Fatalf("bound fingerprint = %q, want current store fingerprint %q", gotFP, currentFP)
	}
}

func TestAuthenticator_ColdAfterBindChallengePersistence(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name          string
		headerPRMPath string
		scope         string
		seedAccess    string
		seedRefresh   string
		signInID      string
		configure     func(t *testing.T, server *oauthTestServer, script *oauthScript, endpoint, headerPRM string, gate *oauthGate)
		drive         func(t *testing.T, store *Store, client *http.Client, endpoint string, gate *oauthGate)
	}{
		{
			name:          "sibling cold request receiving header-only PRM and scope after bind persists challenge on retry success",
			headerPRMPath: "/header-only-cold-after-bind-prm",
			scope:         "cold:afterbind",
			seedAccess:    "stored-cold-token",
			seedRefresh:   "stored-cold-refresh",
			signInID:      "signin-cold-after-bind",
			configure: func(t *testing.T, server *oauthTestServer, script *oauthScript, endpoint, headerPRM string, gate *oauthGate) {
				script.handleJSON("/.well-known/oauth-protected-resource/mcp", flowTestProtectedResource(endpoint, []string{"files:read"}, server.URL))
				script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(server.URL, server.URL))
				script.handle("/mcp",
					oauthScriptResponse{
						Status:  http.StatusUnauthorized,
						Headers: map[string]string{"WWW-Authenticate": "Bearer"},
						Before: func(_ http.ResponseWriter, _ *http.Request) bool {
							gate.Wait()
							return false
						},
					},
					oauthScriptResponse{
						Status:  http.StatusUnauthorized,
						Headers: map[string]string{"WWW-Authenticate": fmt.Sprintf(`Bearer resource_metadata=%q, scope="cold:afterbind"`, headerPRM)},
						Before: func(_ http.ResponseWriter, _ *http.Request) bool {
							gate.Hold()
							return false
						},
					},
					oauthScriptResponse{
						Before: func(_ http.ResponseWriter, r *http.Request) bool {
							if got := r.Header.Get("Authorization"); got != "Bearer stored-cold-token" {
								t.Errorf("/mcp Authorization = %q, want %q", got, "Bearer stored-cold-token")
							}
							return false
						},
					},
				)
			},
			drive: func(t *testing.T, store *Store, client *http.Client, endpoint string, gate *oauthGate) {
				results := make(chan asyncGetResult, 2)
				startAsyncGet(client, endpoint, results)
				startAsyncGet(client, endpoint, results)
				testwait.Receive(t, "the second cold request to reach anonymous /mcp", gate.Reached())
				first := <-results
				if first.err != nil || first.status != http.StatusOK {
					t.Fatalf("first cold request = (%d, %v), want (200, nil)", first.status, first.err)
				}
				if _, found, err := store.LoadChallenge(endpoint); err != nil || found {
					t.Fatalf("expected no challenge after bare-401 bind, got found=%v err=%v", found, err)
				}
				gate.Release()
				second := <-results
				if second.err != nil || second.status != http.StatusOK {
					t.Fatalf("second cold request after bind = (%d, %v), want (200, nil)", second.status, second.err)
				}
			},
		},
		{
			name:          "non-replayable cold-after-bind POST persists challenge before returning needs_auth",
			headerPRMPath: "/header-only-nonreplay-prm",
			scope:         "cold:nonreplay",
			seedAccess:    "stored-cold-post-token",
			seedRefresh:   "stored-cold-post-refresh",
			signInID:      "signin-cold-nonreplay",
			configure: func(t *testing.T, server *oauthTestServer, script *oauthScript, endpoint, headerPRM string, gate *oauthGate) {
				script.handleJSON("/.well-known/oauth-protected-resource/mcp", flowTestProtectedResource(endpoint, []string{"files:read"}, server.URL))
				script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(server.URL, server.URL))
				script.handle("/mcp",
					oauthScriptResponse{
						Status:  http.StatusUnauthorized,
						Headers: map[string]string{"WWW-Authenticate": fmt.Sprintf(`Bearer resource_metadata=%q, scope="cold:nonreplay"`, headerPRM)},
						Before: func(_ http.ResponseWriter, r *http.Request) bool {
							if r.Method != http.MethodPost || r.Header.Get("Authorization") == "Bearer stored-cold-post-token" {
								t.Errorf("held /mcp request = (%s, %q), want anonymous POST", r.Method, r.Header.Get("Authorization"))
							}
							gate.Hold()
							return false
						},
					},
					oauthScriptResponse{
						Status:  http.StatusUnauthorized,
						Headers: map[string]string{"WWW-Authenticate": "Bearer"},
						Before: func(_ http.ResponseWriter, r *http.Request) bool {
							if r.Method != http.MethodGet || r.Header.Get("Authorization") == "Bearer stored-cold-post-token" {
								t.Errorf("sibling /mcp request = (%s, %q), want anonymous GET", r.Method, r.Header.Get("Authorization"))
							}
							return false
						},
					},
					oauthScriptResponse{
						Before: func(_ http.ResponseWriter, r *http.Request) bool {
							if got := r.Header.Get("Authorization"); got != "Bearer stored-cold-post-token" {
								t.Errorf("/mcp Authorization = %q, want %q", got, "Bearer stored-cold-post-token")
							}
							return false
						},
					},
				)
			},
			drive: func(t *testing.T, _ *Store, client *http.Client, endpoint string, gate *oauthGate) {
				postErrCh := make(chan error, 1)
				go func() {
					large := bytes.Repeat([]byte("x"), maxReplayRequestBodyBytes+32)
					req, reqErr := http.NewRequest(http.MethodPost, endpoint, io.NopCloser(bytes.NewReader(large)))
					if reqErr != nil {
						postErrCh <- reqErr
						return
					}
					req.GetBody = nil
					resp, callErr := client.Do(req)
					if resp != nil {
						closeResponse(resp)
					}
					postErrCh <- callErr
				}()
				testwait.Receive(t, "the cold non-replayable POST to reach /mcp", gate.Reached())
				warm, err := client.Get(endpoint)
				if err != nil || warm.StatusCode != http.StatusOK {
					t.Fatalf("sibling GET = (%v, %v), want 200 OK", warm, err)
				}
				transportReadAllAndClose(t, warm)
				gate.Release()
				requireAuthErrorKind(t, <-postErrCh, ErrKindNeedsAuth)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			cfg := transportTestConfig()
			server, script := newTransportOAuthServer(t)
			endpoint := server.URL + "/mcp"
			headerPRM := server.URL + tc.headerPRMPath
			gate := newOAuthGate(t)
			tc.configure(t, server, script, endpoint, headerPRM, gate)
			rec := seedTransportToken(t, store, server.URL, endpoint, tc.seedAccess, tc.seedRefresh)
			rec.SignInID = tc.signInID
			saveStoreTestToken(t, store, rec)
			client := transportNewClientWithNow(t, store, server.Client, endpoint, cfg, transportTestNow)
			tc.drive(t, store, client, endpoint, gate)
			requirePersistedChallengeFingerprint(t, store, client, endpoint, headerPRM, tc.scope)
		})
	}
}

func TestAuthenticator_ColdChallengeSameSignInRotation(t *testing.T) {
	t.Parallel()

	expiredAt := transportTestNow.Add(-time.Minute)
	for _, tc := range []struct {
		name         string
		initialID    string
		refreshedTok string
		acceptAuth   string
		mutate       func(rec TokenRecord) TokenRecord
		wantErrKind  AuthErrorKind
		wantAuths    []string
	}{
		{
			name:       "adopts concurrent same-sign-in rotation during discovery",
			initialID:  "signin-cold-rotate",
			acceptAuth: "Bearer rotated-during-discovery",
			mutate: func(rec TokenRecord) TokenRecord {
				rec.AccessToken = "rotated-during-discovery"
				rec.RefreshToken = "refresh-v2"
				return rec
			},
			wantAuths: []string{"Bearer rotated-during-discovery"},
		},
		{
			name:         "hands off to refresh when same-sign-in rotation during discovery yields expired record",
			initialID:    "signin-cold-rotate-expired",
			refreshedTok: "refreshed-after-cold-rotate",
			acceptAuth:   "Bearer refreshed-after-cold-rotate",
			mutate: func(rec TokenRecord) TokenRecord {
				rec.AccessToken = "rotated-but-expired"
				rec.RefreshToken = "refresh-v2"
				rec.Expiry = &expiredAt
				return rec
			},
			wantAuths: []string{"Bearer refreshed-after-cold-rotate"},
		},
		{
			name:      "refuses concurrent account switch during discovery",
			initialID: "signin-account-a",
			mutate: func(rec TokenRecord) TokenRecord {
				rec.SignInID = "signin-account-b"
				rec.AccessToken = "account-b-token"
				return rec
			},
			wantErrKind: ErrKindNeedsAuth,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			cfg := transportTestConfig()
			server, script := newTransportOAuthServer(t)
			endpoint := server.URL + "/mcp"
			asGate := newOAuthGate(t)
			script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, server.URL))
			script.handle("/.well-known/oauth-authorization-server", oauthScriptResponse{
				JSON: oauthAuthServerMetadataAt(server.URL, server.URL),
				Before: func(_ http.ResponseWriter, _ *http.Request) bool {
					asGate.Hold()
					return false
				},
			})
			if tc.refreshedTok == "" {
				script.handle("/token", oauthScriptResponse{Status: http.StatusNotFound})
			} else {
				script.handleJSON("/token", flowTestTokenSuccess(tc.refreshedTok, "refresh-v3", "files:read"))
			}
			script.handle("/mcp",
				oauthScriptResponse{
					Status:  http.StatusUnauthorized,
					Headers: map[string]string{"WWW-Authenticate": fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, server.URL+"/prm")},
					Before: func(_ http.ResponseWriter, r *http.Request) bool {
						if got := r.Header.Get("Authorization"); got != "" {
							t.Errorf("anonymous /mcp request carried Authorization %q", got)
						}
						return false
					},
				},
				oauthScriptResponse{
					Before: func(_ http.ResponseWriter, r *http.Request) bool {
						got := r.Header.Get("Authorization")
						if got == "" {
							t.Errorf("/mcp authenticated request missing Authorization")
							return false
						}
						if tc.acceptAuth != "" && got != tc.acceptAuth {
							t.Errorf("/mcp Authorization = %q, want %q", got, tc.acceptAuth)
						}
						return false
					},
				},
			)
			rec := seedTransportToken(t, store, server.URL, endpoint, "initial-before-discovery", "refresh-v1")
			rec.SignInID = tc.initialID
			rec.SignInGeneration = 1
			saveStoreTestToken(t, store, rec)
			client := transportNewClient(t, store, server.Client, endpoint, cfg)
			done := getAsync(client, endpoint)
			testwait.Receive(t, "the cold discovery to reach the AS metadata fetch", asGate.Reached())
			saveStoreTestToken(t, store, tc.mutate(rec))
			asGate.Release()
			out := <-done
			if tc.wantErrKind != "" {
				requireAuthErrorKind(t, out.err, tc.wantErrKind)
			} else if out.err != nil || out.status != http.StatusOK {
				t.Fatalf("cold GET = (%d, %v), want (200, nil)", out.status, out.err)
			}
			var got []string
			for _, request := range server.RequestsAt("/mcp") {
				if authHeader := request.Header.Get("Authorization"); authHeader != "" {
					got = append(got, authHeader)
				}
			}
			if !slices.Equal(got, tc.wantAuths) {
				t.Fatalf("seen Authorization headers = %v, want %v", got, tc.wantAuths)
			}
		})
	}
}

func TestAuthenticator_DispatchedRefreshTimeoutChallengePersistence(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		scope          string
		prmPath        string
		refreshTimeout time.Duration
		abandonRequest bool
		unsent         bool
		wantKind       AuthErrorKind
		wantDeadline   bool
		wantChallenge  bool
	}{
		{
			name:           "foreground dispatched refresh timeout records challenge and updates bound fingerprint",
			scope:          "audit:timeout",
			prmPath:        "/header-timeout-prm",
			refreshTimeout: 50 * time.Millisecond,
			wantKind:       ErrKindReauthRequired,
			wantDeadline:   true,
			wantChallenge:  true,
		},
		{
			name:           "abandoned detached dispatched refresh timeout records challenge and updates bound fingerprint",
			scope:          "audit:abandoned",
			prmPath:        "/header-abandoned-prm",
			refreshTimeout: 100 * time.Millisecond,
			abandonRequest: true,
			wantKind:       ErrKindTransient,
			wantChallenge:  true,
		},
		{
			name:          "genuinely transient unsent refresh timeout still skips challenge capture",
			scope:         "unsent-timeout",
			unsent:        true,
			wantKind:      ErrKindTransient,
			wantChallenge: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			cfg := transportTestConfig()
			server, script := newTransportOAuthServer(t)
			endpoint := server.URL + "/mcp"
			headerPRM := server.URL + tc.prmPath
			script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, server.URL))
			script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadataAt(server.URL, server.URL))
			finalResponse := transportChallengeResponse(headerPRM, "invalid_token", tc.scope)
			if !tc.wantChallenge {
				finalResponse = oauthScriptResponse{
					Status:  http.StatusUnauthorized,
					Headers: map[string]string{"WWW-Authenticate": `Bearer error="invalid_token"`},
				}
			}
			script.handle("/mcp",
				transportChallengeResponse(server.URL+"/prm", "", "files:read"),
				transportOKResponse(),
				finalResponse,
			)
			var tokenGate *oauthGate
			if !tc.unsent {
				tokenGate = newOAuthGate(t)
				script.handle("/token", oauthScriptResponse{
					Before: func(_ http.ResponseWriter, r *http.Request) bool {
						_ = store.DeleteChallenge(endpoint)
						tokenGate.Reach()
						tokenGate.Await(r.Context())
						panic(http.ErrAbortHandler)
					},
				})
			}
			seedAccess, seedRefresh := "warm-tok-1", "warm-ref-1"
			if tc.unsent {
				seedAccess, seedRefresh = "warm-tok-unsent", "warm-ref-unsent"
			}
			rec := seedTransportToken(t, store, server.URL, endpoint, seedAccess, seedRefresh)
			rec.SignInID = "signin-" + tc.scope
			saveStoreTestToken(t, store, rec)
			httpClient := server.Client
			if tc.unsent {
				httpClient = &http.Client{
					Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
						return nil, context.DeadlineExceeded
					}),
				}
			}
			auth := NewAuthenticator(store, server.Client)
			auth.Now = func() time.Time { return transportTestNow }
			auth.Manager = NewTokenManager(store, ManagerOptions{
				HTTPClient:     httpClient,
				Now:            auth.Now,
				RefreshTimeout: tc.refreshTimeout,
			})
			t.Cleanup(func() { _ = auth.WaitPendingRefreshes(context.Background()) })
			client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			transportWarmUp(t, client, endpoint)
			if tc.unsent {
				if err := store.DeleteChallenge(endpoint); err != nil {
					t.Fatalf("DeleteChallenge: %v", err)
				}
				resp, err := client.Get(endpoint)
				if resp != nil {
					closeResponse(resp)
				}
				requireAuthErrorKind(t, err, tc.wantKind)
				if ch, found, loadErr := store.LoadChallenge(endpoint); loadErr != nil || found {
					t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want no challenge persisted on transient timeout", ch, found, loadErr)
				}
				return
			}
			if tc.abandonRequest {
				reqCtx, cancelReq := context.WithCancel(context.Background())
				defer cancelReq()
				req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
				if err != nil {
					t.Fatalf("NewRequestWithContext: %v", err)
				}
				errCh := make(chan error, 1)
				go func() {
					resp, callErr := client.Do(req)
					if resp != nil {
						closeResponse(resp)
					}
					errCh <- callErr
				}()
				testwait.Receive(t, "the dispatched refresh to reach /token", tokenGate.Reached())
				cancelReq()
				requireAuthErrorKind(t, <-errCh, tc.wantKind)
				if waitErr := auth.WaitPendingRefreshes(context.Background()); waitErr != nil {
					t.Fatalf("WaitPendingRefreshes: %v", waitErr)
				}
			} else {
				resp, err := client.Get(endpoint)
				if resp != nil {
					closeResponse(resp)
				}
				requireAuthErrorKind(t, err, tc.wantKind)
				if tc.wantDeadline && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("error = %v, want wrapped context.DeadlineExceeded", err)
				}
			}
			stored := transportMustLoadToken(t, store, server.URL, endpoint)
			if stored.State != TokenStateReauthRequired {
				t.Fatalf("token state = %q, want reauth_required", stored.State)
			}
			requirePersistedChallengeFingerprint(t, store, client, endpoint, headerPRM, tc.scope)
		})
	}
}

func TestAuthenticator_Warm401RefreshRejectionPreservesChallenge(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		headerPRMPath  string
		challengeScope string
		tokenAccess    string
		tokenRefresh   string
		seedAccess     string
		seedRefresh    string
		signInID       string
		finalResponse  func(*oauthTestServer) oauthScriptResponse
		resetRequests  bool
		post           bool
		verify         func(t *testing.T, store *Store, server *oauthTestServer, endpoint, headerPRM string, err error)
	}{
		{
			name:           "401 with metadata and scope -> refresh -> bare 401 preserves stored metadata, scopes, and error scopes",
			headerPRMPath:  "/header-only-prm-bare401",
			challengeScope: "audit:first",
			tokenAccess:    "warm-bare-v2",
			tokenRefresh:   "warm-bare-refresh-v2",
			seedAccess:     "warm-bare-v1",
			seedRefresh:    "warm-bare-refresh-v1",
			signInID:       "signin-warm-bare401",
			finalResponse: func(*oauthTestServer) oauthScriptResponse {
				return oauthScriptResponse{
					Status:  http.StatusUnauthorized,
					Headers: map[string]string{"WWW-Authenticate": "Bearer"},
				}
			},
			verify: func(t *testing.T, store *Store, _ *oauthTestServer, endpoint, headerPRM string, err error) {
				authErr := requireAuthErrorKind(t, err, ErrKindReauthRequired)
				if !slices.Contains(authErr.Scopes, "audit:first") {
					t.Fatalf("AuthError.Scopes = %v, want audit:first preserved from initial 401", authErr.Scopes)
				}
				requireChallengeMetadataScope(t, store, endpoint, headerPRM, "audit:first")
			},
		},
		{
			name:           "401 with metadata and scope -> refresh -> 403 insufficient_scope without metadata preserves PRM, scopes, and required scopes",
			headerPRMPath:  "/header-only-prm-403",
			challengeScope: "audit:first",
			tokenAccess:    "warm-403-v2",
			tokenRefresh:   "warm-403-refresh-v2",
			seedAccess:     "warm-403-v1",
			seedRefresh:    "warm-403-refresh-v1",
			signInID:       "signin-warm-403",
			finalResponse: func(*oauthTestServer) oauthScriptResponse {
				return oauthScriptResponse{
					Status:  http.StatusForbidden,
					Headers: map[string]string{"WWW-Authenticate": `Bearer error="insufficient_scope", scope="admin:write"`},
				}
			},
			resetRequests: true,
			verify: func(t *testing.T, store *Store, server *oauthTestServer, endpoint, headerPRM string, err error) {
				authErr := requireAuthErrorKind(t, err, ErrKindInsufficientScope)
				if !slices.Equal(authErr.Scopes, []string{"admin:write"}) {
					t.Fatalf("AuthError.Scopes = %v, want [admin:write]", authErr.Scopes)
				}
				if got := len(server.RequestsAt("/mcp")); got != 2 {
					t.Fatalf("/mcp requests = %d, want 2 (no automatic retry on 403)", got)
				}
				ch := requireChallengeMetadataScope(t, store, endpoint, headerPRM, "audit:first")
				if !slices.Contains(ch.RequiredScopes, "admin:write") {
					t.Fatalf("stored RequiredScopes = %v, want admin:write", ch.RequiredScopes)
				}
				tok := transportMustLoadToken(t, store, server.URL, endpoint)
				if !slices.Contains(tok.PendingRequiredScopes, "admin:write") {
					t.Fatalf("token PendingRequiredScopes = %v, want admin:write", tok.PendingRequiredScopes)
				}
			},
		},
		{
			name:           "401 with metadata and scope -> refresh -> retry transport error persists prior challenge",
			headerPRMPath:  "/header-only-prm-transport-err",
			challengeScope: "audit:transport",
			tokenAccess:    "warm-err-v2",
			tokenRefresh:   "warm-err-refresh-v2",
			seedAccess:     "warm-err-v1",
			seedRefresh:    "warm-err-refresh-v1",
			signInID:       "signin-warm-transport-err",
			finalResponse: func(*oauthTestServer) oauthScriptResponse {
				return oauthScriptResponse{
					Before: func(_ http.ResponseWriter, _ *http.Request) bool { panic(http.ErrAbortHandler) },
				}
			},
			post: true,
			verify: func(t *testing.T, store *Store, _ *oauthTestServer, endpoint, headerPRM string, err error) {
				if err == nil {
					t.Fatal("retry POST after hijacked close succeeded, want transport error")
				}
				requireChallengeMetadataScope(t, store, endpoint, headerPRM, "audit:transport")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			cfg := transportTestConfig()
			server, script := newTransportOAuthServer(t)
			endpoint := server.URL + "/mcp"
			headerPRM := server.URL + tc.headerPRMPath
			script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, server.URL))
			script.handleJSON("/.well-known/oauth-authorization-server", oauthAuthServerMetadata(server.URL))
			script.handle("/mcp",
				transportChallengeResponse(server.URL+"/prm", "", "files:read"),
				transportOKResponse(),
				transportChallengeResponse(headerPRM, "invalid_token", tc.challengeScope),
				tc.finalResponse(server),
			)
			script.handleJSON("/token", flowTestTokenSuccess(tc.tokenAccess, tc.tokenRefresh, "files:read"))
			rec := seedTransportToken(t, store, server.URL, endpoint, tc.seedAccess, tc.seedRefresh)
			rec.SignInID = tc.signInID
			saveStoreTestToken(t, store, rec)
			auth := NewAuthenticator(store, server.Client)
			auth.Now = func() time.Time { return transportTestNow }
			client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{})
			if err != nil {
				t.Fatalf("NewHTTPClient: %v", err)
			}
			transportWarmUp(t, client, endpoint)
			if err := store.DeleteChallenge(endpoint); err != nil {
				t.Fatalf("DeleteChallenge: %v", err)
			}
			if tc.resetRequests {
				server.ResetRequests()
			}
			var (
				resp   *http.Response
				reqErr error
			)
			if tc.post {
				resp, reqErr = client.Post(endpoint, "application/json", bytes.NewReader([]byte(`{"jsonrpc":"2.0","method":"ping"}`)))
			} else {
				resp, reqErr = client.Get(endpoint)
			}
			if resp != nil {
				closeResponse(resp)
			}
			tc.verify(t, store, server, endpoint, headerPRM, reqErr)
		})
	}
}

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
)

func testCustomASMetadata(baseURL string) map[string]any {
	return map[string]any{
		"issuer":                           baseURL,
		"authorization_endpoint":           baseURL + "/authorize",
		"token_endpoint":                   baseURL + "/token",
		"code_challenge_methods_supported": []string{"S256"},
		"authorization_response_iss_parameter_supported": true,
	}
}

func TestAuthenticator_Warm401RecoveryPersistsChallenge(t *testing.T) {
	t.Parallel()

	t.Run("refresh and retry success persists header-only PRM and scope absent from scopes_supported", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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

		var fpMu sync.Mutex
		var lastFP string
		auth := NewAuthenticator(store, oauthServer.Client)
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				lastFP = fp
				fpMu.Unlock()
			},
		})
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
		fpMu.Lock()
		gotFP := lastFP
		fpMu.Unlock()
		if gotFP != currentFP {
			t.Fatalf("last observed fingerprint = %q, want current store fingerprint %q", gotFP, currentFP)
		}
	})

	t.Run("newer credential adoption and retry success persists header-only PRM and scope", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()

		inFlight := make(chan struct{})
		release401 := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release401) }) }
		t.Cleanup(unblock)

		var srvURL, endpoint, headerPRM string
		var mcpCalls atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/prm":
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(testCustomASMetadata(srvURL))
			case "/mcp":
				switch mcpCalls.Add(1) {
				case 1:
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, srvURL+"/prm"))
					w.WriteHeader(http.StatusUnauthorized)
				case 2:
					w.WriteHeader(http.StatusOK)
				case 3:
					heldOnce.Do(func() { close(inFlight) })
					<-release401
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, error="invalid_token", scope="audit:adopted"`, headerPRM))
					w.WriteHeader(http.StatusUnauthorized)
				case 4:
					if r.Header.Get("Authorization") != "Bearer rotated-v2" {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					w.WriteHeader(http.StatusOK)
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
		headerPRM = srvURL + "/header-only-prm-adopted"

		rec := seedTransportToken(t, store, srvURL, endpoint, "warm-v1", "refresh-v1")
		rec.SignInID = "signin-warm-adopt"
		saveStoreTestToken(t, store, rec)

		var fpMu sync.Mutex
		var lastFP string
		auth := NewAuthenticator(store, srv.Client())
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				lastFP = fp
				fpMu.Unlock()
			},
		})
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

		select {
		case <-inFlight:
		case <-time.After(5 * time.Second):
			t.Fatal("warm request never reached /mcp")
		}

		// Another daemon rotates same sign-in while warm-v1 is in flight.
		rotated := rec
		rotated.AccessToken = "rotated-v2"
		rotated.RefreshToken = "refresh-v2"
		saveStoreTestToken(t, store, rotated)
		unblock()

		out := <-done
		if out.err != nil || out.status != http.StatusOK {
			t.Fatalf("recovered GET via newer credential = (%d, %v), want (200, nil)", out.status, out.err)
		}
		ch, found, err := store.LoadChallenge(endpoint)
		if err != nil || !found {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want persisted challenge", ch, found, err)
		}
		if ch.ResourceMetadataURL != headerPRM {
			t.Fatalf("ResourceMetadataURL = %q, want %q", ch.ResourceMetadataURL, headerPRM)
		}
		if !slices.Contains(ch.Scopes, "audit:adopted") {
			t.Fatalf("Scopes = %v, want audit:adopted preserved", ch.Scopes)
		}
		currentFP, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint: %v", err)
		}
		fpMu.Lock()
		gotFP := lastFP
		fpMu.Unlock()
		if gotFP != currentFP {
			t.Fatalf("last observed fingerprint = %q, want current store fingerprint %q", gotFP, currentFP)
		}
	})
}

func TestAuthenticator_ColdAfterBindPersistsChallenge(t *testing.T) {
	t.Parallel()

	t.Run("sibling cold request receiving header-only PRM and scope after bind persists challenge on retry success", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()

		req2Held := make(chan struct{})
		releaseReq2 := make(chan struct{})
		var releaseOnce sync.Once
		unblockReq2 := func() { releaseOnce.Do(func() { close(releaseReq2) }) }
		t.Cleanup(unblockReq2)

		var srvURL, endpoint, headerPRM string
		var anonCount atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/.well-known/oauth-protected-resource/mcp":
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(testCustomASMetadata(srvURL))
			case "/mcp":
				if r.Header.Get("Authorization") == "Bearer stored-cold-token" {
					w.WriteHeader(http.StatusOK)
					return
				}
				if anonCount.Add(1) == 1 {
					// First cold request receives bare 401 and binds via well-known PRM.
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
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"
		headerPRM = srvURL + "/header-only-cold-after-bind-prm"

		rec := seedTransportToken(t, store, srvURL, endpoint, "stored-cold-token", "stored-cold-refresh")
		rec.SignInID = "signin-cold-after-bind"
		saveStoreTestToken(t, store, rec)

		var fpMu sync.Mutex
		var lastFP string
		auth := NewAuthenticator(store, srv.Client())
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				lastFP = fp
				fpMu.Unlock()
			},
		})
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

		select {
		case <-req2Held:
		case <-time.After(5 * time.Second):
			t.Fatal("second cold request never reached anonymous /mcp")
		}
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
		fpMu.Lock()
		gotFP := lastFP
		fpMu.Unlock()
		if gotFP != currentFP {
			t.Fatalf("last observed fingerprint = %q, want current store fingerprint %q", gotFP, currentFP)
		}
	})

	t.Run("non-replayable cold-after-bind POST persists challenge before returning needs_auth", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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
				_ = json.NewEncoder(w).Encode(testCustomASMetadata(srvURL))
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

		var fpMu sync.Mutex
		var lastFP string
		auth := NewAuthenticator(store, srv.Client())
		auth.Now = func() time.Time { return transportTestNow }
		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				lastFP = fp
				fpMu.Unlock()
			},
		})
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

		select {
		case <-postHeld:
		case <-time.After(5 * time.Second):
			t.Fatal("cold non-replayable POST never reached /mcp")
		}

		// Sibling cold GET binds the stored token while POST is in flight.
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("sibling GET = (%v, %v), want 200 OK", warm, err)
		}
		transportReadAllAndClose(t, warm)

		unblockPost()
		authErr := transportRequireAuthError(t, <-postErrCh, "cold-after-bind non-replayable POST")
		if authErr.Kind != ErrKindNeedsAuth {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindNeedsAuth)
		}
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
		fpMu.Lock()
		gotFP := lastFP
		fpMu.Unlock()
		if gotFP != currentFP {
			t.Fatalf("last observed fingerprint = %q, want current store fingerprint %q", gotFP, currentFP)
		}
	})
}

func TestAuthenticator_ProactiveRefreshRotatedTokenRejectedPreservesChallenge(t *testing.T) {
	t.Parallel()
	store := newTransportTestStore(t)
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

	select {
	case <-waitingForLock:
	case <-time.After(5 * time.Second):
		t.Fatal("proactive refresh never reached TokenLock contention")
	}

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

	authErr := transportRequireAuthError(t, <-errCh, "proactive fallback refresh invalid_grant")
	if authErr.Kind != ErrKindReauthRequired {
		t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindReauthRequired)
	}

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

	t.Run("adopts concurrent same-sign-in rotation during discovery", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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
				_ = json.NewEncoder(w).Encode(testCustomASMetadata(srvURL))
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
				if authHeader == "Bearer rotated-during-discovery" {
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
		rec.SignInID = "signin-cold-rotate"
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

		select {
		case <-asHeld:
		case <-time.After(5 * time.Second):
			t.Fatal("cold discovery never reached AS metadata fetch")
		}

		// Another daemon rotates the same sign-in while discovery is in flight.
		rotated := rec
		rotated.AccessToken = "rotated-during-discovery"
		rotated.RefreshToken = "refresh-v2"
		saveStoreTestToken(t, store, rotated)
		unblockAS()

		out := <-done
		if out.err != nil || out.status != http.StatusOK {
			t.Fatalf("cold GET after same-sign-in rotation = (%d, %v), want (200, nil)", out.status, out.err)
		}
		seenAuthMu.Lock()
		got := slices.Clone(seenAuths)
		seenAuthMu.Unlock()
		if !slices.Equal(got, []string{"Bearer rotated-during-discovery"}) {
			t.Fatalf("seen Authorization headers = %v, want [Bearer rotated-during-discovery]", got)
		}
	})

	t.Run("hands off to refresh when same-sign-in rotation during discovery yields expired record", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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
				_ = json.NewEncoder(w).Encode(testCustomASMetadata(srvURL))
			case "/token":
				_ = json.NewEncoder(w).Encode(flowTestTokenSuccess("refreshed-after-cold-rotate", "refresh-v3", "files:read"))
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
				if authHeader == "Bearer refreshed-after-cold-rotate" {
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

		rec := seedTransportToken(t, store, srvURL, endpoint, "initial-usable", "refresh-v1")
		rec.SignInID = "signin-cold-rotate-expired"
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

		select {
		case <-asHeld:
		case <-time.After(5 * time.Second):
			t.Fatal("cold discovery never reached AS metadata fetch")
		}

		expiredAt := transportTestNow.Add(-time.Minute)
		rotated := rec
		rotated.AccessToken = "rotated-but-expired"
		rotated.RefreshToken = "refresh-v2"
		rotated.Expiry = &expiredAt
		saveStoreTestToken(t, store, rotated)
		unblockAS()

		out := <-done
		if out.err != nil || out.status != http.StatusOK {
			t.Fatalf("cold GET after same-sign-in expired rotation = (%d, %v), want (200, nil)", out.status, out.err)
		}
		seenAuthMu.Lock()
		got := slices.Clone(seenAuths)
		seenAuthMu.Unlock()
		if !slices.Equal(got, []string{"Bearer refreshed-after-cold-rotate"}) {
			t.Fatalf("seen Authorization headers = %v, want [Bearer refreshed-after-cold-rotate]", got)
		}
	})

	for _, tc := range []struct {
		name      string
		initialID string
		mutate    func(rec TokenRecord) TokenRecord
	}{
		{
			name:      "refuses concurrent account switch during discovery",
			initialID: "signin-account-a",
			mutate: func(rec TokenRecord) TokenRecord {
				rec.SignInID = "signin-account-b"
				rec.AccessToken = "account-b-token"
				return rec
			},
		},
		{
			name:      "refuses concurrent change on legacy empty-SignInID record during discovery",
			initialID: "",
			mutate: func(rec TokenRecord) TokenRecord {
				rec.SignInID = ""
				rec.SignInGeneration = 1
				rec.AccessToken = "legacy-other-account-token"
				return rec
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTransportTestStore(t)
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
					_ = json.NewEncoder(w).Encode(testCustomASMetadata(srvURL))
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
					w.WriteHeader(http.StatusOK)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			srvURL = srv.URL
			endpoint = srvURL + "/mcp"

			rec := seedTransportToken(t, store, srvURL, endpoint, "initial-account-token", "refresh-a")
			rec.SignInID = tc.initialID
			rec.SignInGeneration = 1
			saveStoreTestToken(t, store, rec)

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
				t.Fatal("cold discovery never reached AS metadata fetch")
			}

			saveStoreTestToken(t, store, tc.mutate(rec))
			unblockAS()

			authErr := transportRequireAuthError(t, <-errCh, tc.name)
			if authErr.Kind != ErrKindNeedsAuth {
				t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindNeedsAuth)
			}
			seenAuthMu.Lock()
			got := slices.Clone(seenAuths)
			seenAuthMu.Unlock()
			if len(got) != 0 {
				t.Fatalf("transport transmitted token after %s: %v", tc.name, got)
			}
		})
	}
}

func TestAuthenticator_RefreshRequestScopes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		cfgScopes      []string
		prmScopes      []string
		warmChallenge  string
		proactive      bool
		wantScope      string
		wantScopeField bool
	}{
		{
			name:           "runtime 401 challenge scope overrides granted, config, and PRM",
			cfgScopes:      []string{"cfg:scope"},
			prmScopes:      []string{"prm:scope"},
			warmChallenge:  "files:write",
			wantScope:      "files:write",
			wantScopeField: true,
		},
		{
			name:           "no challenge scope uses configured scopes over PRM and granted",
			cfgScopes:      []string{"cfg:scope"},
			prmScopes:      []string{"prm:scope"},
			wantScope:      "cfg:scope",
			wantScopeField: true,
		},
		{
			name:           "no challenge or config scopes uses PRM scopes_supported",
			prmScopes:      []string{"prm:read", "prm:write"},
			wantScope:      "prm:read prm:write",
			wantScopeField: true,
		},
		{
			name:           "no challenge, config, or PRM scopes omits scope parameter",
			wantScopeField: false,
		},
		{
			name:           "proactive refresh without challenge uses config scopes",
			cfgScopes:      []string{"cfg:proactive"},
			prmScopes:      []string{"prm:scope"},
			proactive:      true,
			wantScope:      "cfg:proactive",
			wantScopeField: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTransportTestStore(t)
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
			rec.GrantedScopes = []string{"files:read"}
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

			tokenReqs := transportRequestsForPath(oauthServer.Requests(), "/token")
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

	t.Run("non-usable multi-issuer fallback picks newest sign-in generation over lower advertised index", func(t *testing.T) {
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
		script.handle("/mcp", transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"))

		recA := seedTransportToken(t, store, issuerA, endpoint, "tok-a", "")
		recA.TokenEndpoint = issuerA + "/token"
		recA.SignInGeneration = 1
		recA.State = TokenStateReauthRequired
		saveStoreTestToken(t, store, recA)

		recB := seedTransportToken(t, store, issuerB, endpoint, "tok-b", "")
		recB.TokenEndpoint = issuerB + "/token"
		recB.SignInGeneration = 2
		recB.State = TokenStateReauthRequired
		saveStoreTestToken(t, store, recB)

		client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
		resp, err := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := transportRequireAuthError(t, err, "cold multi-issuer reauth")
		if authErr.Kind != ErrKindReauthRequired || authErr.Issuer != issuerB {
			t.Fatalf("cold multi-issuer reauth = (kind=%q, issuer=%q), want (%q, %q)", authErr.Kind, authErr.Issuer, ErrKindReauthRequired, issuerB)
		}
	})

	t.Run("non-usable multi-issuer fallback breaks equal generation ties by lexical issuer order", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		oauthServer, script := newTransportOAuthServer(t)
		endpoint := oauthServer.URL + "/mcp"
		issuerZ := oauthServer.URL + "/issuer-z"
		issuerA := oauthServer.URL + "/issuer-a"
		cfg := transportTestConfig()
		// Advertise issuer-z before issuer-a with identical generation and state.
		script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, issuerZ, issuerA))
		script.handleJSON("/.well-known/oauth-authorization-server/issuer-z", flowTestAuthMetadata(issuerZ, func(meta map[string]any) {
			meta["token_endpoint"] = issuerZ + "/token"
			meta["authorization_response_iss_parameter_supported"] = true
		}))
		script.handleJSON("/.well-known/oauth-authorization-server/issuer-a", flowTestAuthMetadata(issuerA, func(meta map[string]any) {
			meta["token_endpoint"] = issuerA + "/token"
			meta["authorization_response_iss_parameter_supported"] = true
		}))
		script.handle("/mcp", transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"))

		for _, iss := range []string{issuerZ, issuerA} {
			rec := seedTransportToken(t, store, iss, endpoint, "tok-"+iss, "")
			rec.TokenEndpoint = iss + "/token"
			rec.SignInGeneration = 1
			rec.State = TokenStateReauthRequired
			saveStoreTestToken(t, store, rec)
		}

		client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
		resp, err := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := transportRequireAuthError(t, err, "cold multi-issuer tie-break")
		if authErr.Kind != ErrKindReauthRequired || authErr.Issuer != issuerA {
			t.Fatalf("cold multi-issuer tie-break = (kind=%q, issuer=%q), want (%q, %q)", authErr.Kind, authErr.Issuer, ErrKindReauthRequired, issuerA)
		}
	})

	t.Run("usable multi-issuer selection preserves advertised order over newer generation", func(t *testing.T) {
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
		script.handle("/mcp",
			transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
			transportOKResponse(),
		)

		recA := seedTransportToken(t, store, issuerA, endpoint, "tok-a-live", "ref-a")
		recA.TokenEndpoint = issuerA + "/token"
		recA.SignInGeneration = 1
		saveStoreTestToken(t, store, recA)

		recB := seedTransportToken(t, store, issuerB, endpoint, "tok-b-live", "ref-b")
		recB.TokenEndpoint = issuerB + "/token"
		recB.SignInGeneration = 2
		saveStoreTestToken(t, store, recB)

		client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
		resp, err := client.Get(endpoint)
		if err != nil {
			t.Fatalf("cold usable multi-issuer GET: %v", err)
		}
		defer closeResponse(resp)
		mcpReqs := transportRequestsForPath(oauthServer.Requests(), "/mcp")
		if len(mcpReqs) != 2 || mcpReqs[1].Header.Get("Authorization") != "Bearer tok-a-live" {
			t.Fatalf("/mcp requests = %+v, want advertised-first Bearer tok-a-live", mcpReqs)
		}
	})

	t.Run("expired older-issuer gen1 does not mask newer gen2 reauth_required or expired non-refreshable", func(t *testing.T) {
		t.Parallel()
		expiredAt := transportTestNow.Add(-time.Minute)
		for _, tc := range []struct {
			name          string
			secondState   TokenState
			secondExpiry  *time.Time
			secondRefresh string
		}{
			{
				name:          "newer_reauth_required",
				secondState:   TokenStateReauthRequired,
				secondRefresh: "ref-b",
			},
			{
				name:          "newer_expired_non_refreshable",
				secondState:   TokenStateOK,
				secondExpiry:  &expiredAt,
				secondRefresh: "",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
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
				script.handleJSON("/issuer-a/token", flowTestTokenSuccess("refreshed-stale-a", "ref-a-2", "files:read"))
				script.handle("/mcp",
					transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
					transportOKResponse(),
				)

				recA := seedTransportToken(t, store, issuerA, endpoint, "expired-tok-a", "ref-a")
				recA.TokenEndpoint = issuerA + "/token"
				recA.SignInGeneration = 1
				recA.Expiry = &expiredAt
				saveStoreTestToken(t, store, recA)

				recB := seedTransportToken(t, store, issuerB, endpoint, "tok-b", tc.secondRefresh)
				recB.TokenEndpoint = issuerB + "/token"
				recB.SignInGeneration = 2
				recB.State = tc.secondState
				recB.Expiry = tc.secondExpiry
				saveStoreTestToken(t, store, recB)

				mgr := NewTokenManager(store, ManagerOptions{Now: func() time.Time { return transportTestNow }})
				status, err := mgr.StatusForConfig(context.Background(), endpoint, cfg)
				if err != nil {
					t.Fatalf("StatusForConfig: %v", err)
				}
				if status.Issuer != issuerB || status.State != AuthStateReauthRequired {
					t.Fatalf("StatusForConfig = (%+v), want issuer=%q state=reauth_required", status, issuerB)
				}

				client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
				resp, reqErr := client.Get(endpoint)
				if resp != nil {
					closeResponse(resp)
				}
				authErr := transportRequireAuthError(t, reqErr, tc.name)
				if authErr.Kind != ErrKindReauthRequired || authErr.Issuer != issuerB {
					t.Fatalf("cold error = (kind=%q, issuer=%q), want (%q, %q)", authErr.Kind, authErr.Issuer, ErrKindReauthRequired, issuerB)
				}
				if got := len(transportRequestsForPath(oauthServer.Requests(), "/issuer-a/token")); got != 0 {
					t.Fatalf("/issuer-a/token refresh count = %d, want 0 (must not refresh older masked issuer)", got)
				}
				if got := len(transportRequestsForPath(oauthServer.Requests(), "/mcp")); got != 1 {
					t.Fatalf("/mcp request count = %d, want 1 (must not retry with stale issuer-a token)", got)
				}
			})
		}
	})

	t.Run("expired multi-issuer prefers newer sign-in generation over lower advertised index", func(t *testing.T) {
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
		script.handleJSON("/issuer-a/token", flowTestTokenSuccess("refreshed-a", "ref-a-2", "files:read"))
		script.handleJSON("/issuer-b/token", flowTestTokenSuccess("refreshed-b", "ref-b-2", "files:read"))
		script.handle("/mcp",
			transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
			transportOKResponse(),
		)

		expiredAt := transportTestNow.Add(-time.Minute)
		recA := seedTransportToken(t, store, issuerA, endpoint, "expired-a", "ref-a")
		recA.TokenEndpoint = issuerA + "/token"
		recA.SignInGeneration = 1
		recA.Expiry = &expiredAt
		saveStoreTestToken(t, store, recA)

		recB := seedTransportToken(t, store, issuerB, endpoint, "expired-b", "ref-b")
		recB.TokenEndpoint = issuerB + "/token"
		recB.SignInGeneration = 2
		recB.Expiry = &expiredAt
		saveStoreTestToken(t, store, recB)

		client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
		resp, err := client.Get(endpoint)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("cold expired multi-issuer GET = (%v, %v), want 200 OK", resp, err)
		}
		transportReadAllAndClose(t, resp)
		if got := len(transportRequestsForPath(oauthServer.Requests(), "/issuer-a/token")); got != 0 {
			t.Fatalf("/issuer-a/token requests = %d, want 0", got)
		}
		if got := len(transportRequestsForPath(oauthServer.Requests(), "/issuer-b/token")); got != 1 {
			t.Fatalf("/issuer-b/token requests = %d, want 1", got)
		}
		mcpReqs := transportRequestsForPath(oauthServer.Requests(), "/mcp")
		if len(mcpReqs) != 2 || mcpReqs[1].Header.Get("Authorization") != "Bearer refreshed-b" {
			t.Fatalf("/mcp requests = %+v, want Bearer refreshed-b", mcpReqs)
		}
	})

	t.Run("equal-generation tie prefers expired refreshable over reauth_required and breaks ties lexically", func(t *testing.T) {
		t.Parallel()
		expiredAt := transportTestNow.Add(-time.Minute)
		for _, tc := range []struct {
			name        string
			firstState  TokenState
			firstExpiry *time.Time
			firstRef    string
		}{
			{
				name:       "expired_refreshable_beats_reauth_required_same_generation",
				firstState: TokenStateReauthRequired,
				firstRef:   "ref-z",
			},
			{
				name:        "two_expired_refreshable_same_generation_tie_break_lexically",
				firstState:  TokenStateOK,
				firstExpiry: &expiredAt,
				firstRef:    "ref-z",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				store := newTransportTestStore(t)
				oauthServer, script := newTransportOAuthServer(t)
				endpoint := oauthServer.URL + "/mcp"
				issuerZ := oauthServer.URL + "/issuer-z"
				issuerA := oauthServer.URL + "/issuer-a"
				cfg := transportTestConfig()
				// Advertise issuer-z before issuer-a so lexical/rank order wins over advertised order.
				script.handleJSON("/prm", flowTestProtectedResource(endpoint, []string{"files:read"}, issuerZ, issuerA))
				script.handleJSON("/.well-known/oauth-authorization-server/issuer-z", flowTestAuthMetadata(issuerZ, func(meta map[string]any) {
					meta["token_endpoint"] = issuerZ + "/token"
					meta["authorization_response_iss_parameter_supported"] = true
				}))
				script.handleJSON("/.well-known/oauth-authorization-server/issuer-a", flowTestAuthMetadata(issuerA, func(meta map[string]any) {
					meta["token_endpoint"] = issuerA + "/token"
					meta["authorization_response_iss_parameter_supported"] = true
				}))
				script.handleJSON("/issuer-z/token", flowTestTokenSuccess("refreshed-z", "ref-z-2", "files:read"))
				script.handleJSON("/issuer-a/token", flowTestTokenSuccess("refreshed-a", "ref-a-2", "files:read"))
				script.handle("/mcp",
					transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
					transportOKResponse(),
				)

				recZ := seedTransportToken(t, store, issuerZ, endpoint, "tok-z", tc.firstRef)
				recZ.TokenEndpoint = issuerZ + "/token"
				recZ.SignInGeneration = 1
				recZ.State = tc.firstState
				recZ.Expiry = tc.firstExpiry
				saveStoreTestToken(t, store, recZ)

				recA := seedTransportToken(t, store, issuerA, endpoint, "tok-a", "ref-a")
				recA.TokenEndpoint = issuerA + "/token"
				recA.SignInGeneration = 1
				recA.Expiry = &expiredAt
				saveStoreTestToken(t, store, recA)

				mgr := NewTokenManager(store, ManagerOptions{Now: func() time.Time { return transportTestNow }})
				status, err := mgr.StatusForConfig(context.Background(), endpoint, cfg)
				if err != nil {
					t.Fatalf("StatusForConfig: %v", err)
				}
				if status.Issuer != issuerA {
					t.Fatalf("StatusForConfig issuer = %q, want %q", status.Issuer, issuerA)
				}

				client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
				resp, reqErr := client.Get(endpoint)
				if reqErr != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("cold tie GET = (%v, %v), want 200 OK", resp, reqErr)
				}
				transportReadAllAndClose(t, resp)
				mcpReqs := transportRequestsForPath(oauthServer.Requests(), "/mcp")
				if len(mcpReqs) != 2 || mcpReqs[1].Header.Get("Authorization") != "Bearer refreshed-a" {
					t.Fatalf("/mcp requests = %+v, want Bearer refreshed-a matching StatusForConfig", mcpReqs)
				}
			})
		}
	})
}

func TestAuthenticator_DispatchedRefreshTimeoutPersistsChallengeAndFingerprint(t *testing.T) {
	t.Parallel()

	t.Run("foreground dispatched refresh timeout records challenge and updates bound fingerprint", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()

		var srvURL, endpoint, headerPRM string
		var mcpCalls atomic.Int32
		tokenReleased := make(chan struct{})
		var releaseOnce sync.Once
		unblockToken := func() { releaseOnce.Do(func() { close(tokenReleased) }) }
		t.Cleanup(unblockToken)

		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/prm":
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(testCustomASMetadata(srvURL))
			case "/mcp":
				switch mcpCalls.Add(1) {
				case 1:
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, srvURL+"/prm"))
					w.WriteHeader(http.StatusUnauthorized)
				case 2:
					w.WriteHeader(http.StatusOK)
				default:
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, error="invalid_token", scope="audit:timeout"`, headerPRM))
					w.WriteHeader(http.StatusUnauthorized)
				}
			case "/token":
				_, _ = io.Copy(io.Discard, r.Body)
				// Remove any challenge written before refresh so only refreshAndRetry's
				// terminal failure path can persist it after the dispatched timeout.
				_ = store.DeleteChallenge(endpoint)
				select {
				case <-r.Context().Done():
				case <-tokenReleased:
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"
		headerPRM = srvURL + "/header-timeout-prm"

		rec := seedTransportToken(t, store, srvURL, endpoint, "warm-tok-1", "warm-ref-1")
		rec.SignInID = "signin-dispatched-timeout"
		saveStoreTestToken(t, store, rec)

		var fpMu sync.Mutex
		var lastFP string
		auth := NewAuthenticator(store, srv.Client())
		auth.Now = func() time.Time { return transportTestNow }
		auth.Manager = NewTokenManager(store, ManagerOptions{
			HTTPClient:     srv.Client(),
			Now:            auth.Now,
			RefreshTimeout: 50 * time.Millisecond,
		})
		t.Cleanup(func() { _ = auth.WaitPendingRefreshes(context.Background()) })

		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				lastFP = fp
				fpMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET = (%v, %v), want 200 OK", warm, err)
		}
		transportReadAllAndClose(t, warm)

		resp, err := client.Get(endpoint)
		if resp != nil {
			closeResponse(resp)
		}
		authErr := transportRequireAuthError(t, err, "dispatched refresh timeout")
		if authErr.Kind != ErrKindReauthRequired {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindReauthRequired)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want wrapped context.DeadlineExceeded", err)
		}

		stored, found, loadErr := store.LoadToken(srvURL, endpoint)
		if loadErr != nil || !found || stored.State != TokenStateReauthRequired {
			t.Fatalf("LoadToken = (%+v, found=%v, err=%v), want reauth_required", stored, found, loadErr)
		}
		ch, chFound, chErr := store.LoadChallenge(endpoint)
		if chErr != nil || !chFound || ch.ResourceMetadataURL != headerPRM || !slices.Contains(ch.Scopes, "audit:timeout") {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want headerPRM and audit:timeout", ch, chFound, chErr)
		}
		currentFP, fpErr := store.CredentialFingerprint(endpoint)
		if fpErr != nil {
			t.Fatalf("CredentialFingerprint: %v", fpErr)
		}
		fpMu.Lock()
		gotFP := lastFP
		fpMu.Unlock()
		if gotFP != currentFP {
			t.Fatalf("observed fingerprint = %q, want current store fingerprint %q", gotFP, currentFP)
		}
	})

	t.Run("abandoned detached dispatched refresh timeout records challenge and updates bound fingerprint", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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
				_ = json.NewEncoder(w).Encode(testCustomASMetadata(srvURL))
			case "/mcp":
				switch mcpCalls.Add(1) {
				case 1:
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="files:read"`, srvURL+"/prm"))
					w.WriteHeader(http.StatusUnauthorized)
				case 2:
					w.WriteHeader(http.StatusOK)
				default:
					w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, error="invalid_token", scope="audit:abandoned"`, headerPRM))
					w.WriteHeader(http.StatusUnauthorized)
				}
			case "/token":
				_, _ = io.Copy(io.Discard, r.Body)
				_ = store.DeleteChallenge(endpoint)
				startOnce.Do(func() { close(tokenStarted) })
				<-r.Context().Done()
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"
		headerPRM = srvURL + "/header-abandoned-prm"

		rec := seedTransportToken(t, store, srvURL, endpoint, "warm-tok-abandoned", "warm-ref-abandoned")
		rec.SignInID = "signin-abandoned-timeout"
		saveStoreTestToken(t, store, rec)

		var fpMu sync.Mutex
		var lastFP string
		auth := NewAuthenticator(store, srv.Client())
		auth.Now = func() time.Time { return transportTestNow }
		auth.Manager = NewTokenManager(store, ManagerOptions{
			HTTPClient:     srv.Client(),
			Now:            auth.Now,
			RefreshTimeout: 100 * time.Millisecond,
		})
		t.Cleanup(func() { _ = auth.WaitPendingRefreshes(context.Background()) })

		client, err := auth.NewHTTPClient(nil, endpoint, cfg, ClientOptions{
			OnCredentialFingerprint: func(fp string) {
				fpMu.Lock()
				lastFP = fp
				fpMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewHTTPClient: %v", err)
		}
		warm, err := client.Get(endpoint)
		if err != nil || warm.StatusCode != http.StatusOK {
			t.Fatalf("warm GET = (%v, %v), want 200 OK", warm, err)
		}
		transportReadAllAndClose(t, warm)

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

		select {
		case <-tokenStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("/token never received dispatched refresh")
		}
		cancelReq()
		callErr := <-errCh
		callAuthErr := transportRequireAuthError(t, callErr, "canceled caller during dispatched refresh")
		if callAuthErr.Kind != ErrKindTransient {
			t.Fatalf("caller error kind = %q, want %q", callAuthErr.Kind, ErrKindTransient)
		}

		if waitErr := auth.WaitPendingRefreshes(context.Background()); waitErr != nil {
			t.Fatalf("WaitPendingRefreshes: %v", waitErr)
		}
		stored, found, loadErr := store.LoadToken(srvURL, endpoint)
		if loadErr != nil || !found || stored.State != TokenStateReauthRequired {
			t.Fatalf("LoadToken = (%+v, found=%v, err=%v), want reauth_required", stored, found, loadErr)
		}
		ch, chFound, chErr := store.LoadChallenge(endpoint)
		if chErr != nil || !chFound || ch.ResourceMetadataURL != headerPRM || !slices.Contains(ch.Scopes, "audit:abandoned") {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want headerPRM and audit:abandoned", ch, chFound, chErr)
		}
		currentFP, fpErr := store.CredentialFingerprint(endpoint)
		if fpErr != nil {
			t.Fatalf("CredentialFingerprint: %v", fpErr)
		}
		fpMu.Lock()
		gotFP := lastFP
		fpMu.Unlock()
		if gotFP != currentFP {
			t.Fatalf("observed fingerprint = %q, want current store fingerprint %q", gotFP, currentFP)
		}
	})

	t.Run("genuinely transient unsent refresh timeout still skips challenge capture", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
		cfg := transportTestConfig()

		var srvURL, endpoint string
		var mcpCalls atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/prm":
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(testCustomASMetadata(srvURL))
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
		authErr := transportRequireAuthError(t, err, "unsent refresh timeout")
		if authErr.Kind != ErrKindTransient {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindTransient)
		}
		if ch, found, loadErr := store.LoadChallenge(endpoint); loadErr != nil || found {
			t.Fatalf("LoadChallenge = (%+v, found=%v, err=%v), want no challenge persisted on transient timeout", ch, found, loadErr)
		}
	})
}

func TestAuthenticator_Warm401RetryPreservesPriorChallenge(t *testing.T) {
	t.Parallel()

	t.Run("401 with metadata and scope -> refresh -> bare 401 preserves stored metadata, scopes, and error scopes", func(t *testing.T) {
		t.Parallel()
		store := newTransportTestStore(t)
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
		authErr := transportRequireAuthError(t, err, "terminal bare 401 after refresh")
		if authErr.Kind != ErrKindReauthRequired {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindReauthRequired)
		}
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
		store := newTransportTestStore(t)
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
		authErr := transportRequireAuthError(t, err, "403 insufficient_scope after refresh")
		if authErr.Kind != ErrKindInsufficientScope {
			t.Fatalf("error kind = %q, want %q", authErr.Kind, ErrKindInsufficientScope)
		}
		if !slices.Equal(authErr.Scopes, []string{"admin:write"}) {
			t.Fatalf("AuthError.Scopes = %v, want [admin:write]", authErr.Scopes)
		}
		if got := len(transportRequestsForPath(oauthServer.Requests(), "/mcp")); got != 2 {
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
		store := newTransportTestStore(t)
		cfg := transportTestConfig()

		var srvURL, endpoint, headerPRM string
		var mcpCalls atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/prm":
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(testCustomASMetadata(srvURL))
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

func TestAuthenticator_WarmRoundTripProactivelyRefreshesRotatedExpiredRecord(t *testing.T) {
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
	script.handleJSON("/token", flowTestTokenSuccess("proactive-t3-token", "proactive-r3-refresh", "files:read"))

	// Bind tok-t1 with unknown expiry (or long TTL).
	rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "warm-t1-token", "warm-r1-refresh")
	rec.SignInID = "signin-warm-rot-exp"
	rec.SignInGeneration = 1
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

	// Another process rotated tok-t1 -> tok-t2 with a shorter TTL that is already expired.
	expiredAt := transportTestNow.Add(-time.Minute)
	rotated := rec
	rotated.AccessToken = "rotated-expired-t2"
	rotated.RefreshToken = "rotated-r2-refresh"
	rotated.Expiry = &expiredAt
	saveStoreTestToken(t, store, rotated)
	oauthServer.ResetRequests()

	// Non-replayable POST must proactively refresh tok-t2 -> tok-t3 before sending /mcp.
	largePayload := bytes.Repeat([]byte("z"), maxReplayRequestBodyBytes+32)
	req, err := http.NewRequest(http.MethodPost, endpoint, io.NopCloser(bytes.NewReader(largePayload)))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.GetBody = nil
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("non-replayable POST with rotated expired record = (%v, %v), want 200 OK", resp, err)
	}
	transportReadAllAndClose(t, resp)

	mcpReqs := transportRequestsForPath(oauthServer.Requests(), "/mcp")
	if len(mcpReqs) != 1 {
		t.Fatalf("/mcp requests = %d, want 1", len(mcpReqs))
	}
	if got := mcpReqs[0].Header.Get("Authorization"); got != "Bearer proactive-t3-token" {
		t.Fatalf("/mcp Authorization = %q, want Bearer proactive-t3-token", got)
	}
	if got := len(transportRequestsForPath(oauthServer.Requests(), "/token")); got != 1 {
		t.Fatalf("/token refresh count = %d, want 1", got)
	}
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
		setup    func(t *testing.T, store *Store, oauthServer *oauthTestServer, script *oauthScript, endpoint string, cfg Config) (*http.Client, string)
	}{
		{
			name:     "credential deleted before warm request",
			wantKind: ErrKindNeedsAuth,
			setup: func(t *testing.T, store *Store, oauthServer *oauthTestServer, script *oauthScript, endpoint string, cfg Config) (*http.Client, string) {
				transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
				script.handle("/mcp",
					transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
					transportOKResponse(),
				)
				rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "tok-1", "ref-1")
				rec.SignInID = "signin-close-del"
				saveStoreTestToken(t, store, rec)
				client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
				warm, err := client.Get(endpoint)
				if err != nil || warm.StatusCode != http.StatusOK {
					t.Fatalf("warm GET: %v %v", warm, err)
				}
				transportReadAllAndClose(t, warm)
				mgr := NewTokenManager(store, ManagerOptions{})
				if _, err := mgr.Logout(context.Background(), endpoint); err != nil {
					t.Fatalf("Logout: %v", err)
				}
				return client, endpoint
			},
		},
		{
			name:     "cleared credential",
			wantKind: ErrKindNeedsAuth,
			setup: func(t *testing.T, store *Store, oauthServer *oauthTestServer, script *oauthScript, endpoint string, cfg Config) (*http.Client, string) {
				transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
				script.handle("/mcp",
					transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
					transportOKResponse(),
				)
				rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "tok-1", "ref-1")
				rec.SignInID = "signin-close-cleared"
				saveStoreTestToken(t, store, rec)
				client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
				warm, err := client.Get(endpoint)
				if err != nil || warm.StatusCode != http.StatusOK {
					t.Fatalf("warm GET: %v %v", warm, err)
				}
				transportReadAllAndClose(t, warm)
				mgr := NewTokenManager(store, ManagerOptions{})
				if _, err := mgr.Logout(context.Background(), endpoint); err != nil {
					t.Fatalf("Logout: %v", err)
				}
				// Trigger credential clear on a prior GET so next POST hits `if cleared`.
				if resp, _ := client.Get(endpoint); resp != nil {
					closeResponse(resp)
				}
				return client, endpoint
			},
		},
		{
			name:     "reauth_required credential",
			wantKind: ErrKindReauthRequired,
			setup: func(t *testing.T, store *Store, oauthServer *oauthTestServer, script *oauthScript, endpoint string, cfg Config) (*http.Client, string) {
				transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
				script.handle("/mcp",
					transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
					transportOKResponse(),
				)
				rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "tok-1", "ref-1")
				rec.SignInID = "signin-close-reauth"
				saveStoreTestToken(t, store, rec)
				client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
				warm, err := client.Get(endpoint)
				if err != nil || warm.StatusCode != http.StatusOK {
					t.Fatalf("warm GET: %v %v", warm, err)
				}
				transportReadAllAndClose(t, warm)
				rec.State = TokenStateReauthRequired
				saveStoreTestToken(t, store, rec)
				return client, endpoint
			},
		},
		{
			name:     "failed proactive refresh",
			wantKind: ErrKindReauthRequired,
			setup: func(t *testing.T, store *Store, oauthServer *oauthTestServer, script *oauthScript, endpoint string, cfg Config) (*http.Client, string) {
				transportScriptMetadata(script, oauthServer, endpoint, oauthServer.URL)
				script.handle("/mcp",
					transportChallengeResponse(oauthServer.URL+"/prm", "", "files:read"),
					transportOKResponse(),
				)
				script.handle("/token", oauthScriptResponse{
					Status: http.StatusBadRequest,
					Body:   `{"error":"invalid_grant"}`,
				})
				rec := seedTransportToken(t, store, oauthServer.URL, endpoint, "tok-1", "ref-1")
				rec.SignInID = "signin-close-refresh"
				saveStoreTestToken(t, store, rec)
				client := transportNewClient(t, store, oauthServer.Client, endpoint, cfg)
				warm, err := client.Get(endpoint)
				if err != nil || warm.StatusCode != http.StatusOK {
					t.Fatalf("warm GET: %v %v", warm, err)
				}
				transportReadAllAndClose(t, warm)
				expiredAt := transportTestNow.Add(-time.Minute)
				rec.Expiry = &expiredAt
				saveStoreTestToken(t, store, rec)
				return client, endpoint
			},
		},
		{
			name:     "insecure non-loopback HTTP endpoint",
			wantKind: ErrKindConfiguration,
			setup: func(t *testing.T, store *Store, oauthServer *oauthTestServer, _ *oauthScript, _ string, cfg Config) (*http.Client, string) {
				insecureEndpoint := "http://remote.example.test/mcp"
				rec := seedTransportToken(t, store, oauthServer.URL, insecureEndpoint, "tok-insecure", "ref-insecure")
				rec.SignInID = "signin-close-insecure"
				expiredAt := transportTestNow.Add(-time.Minute)
				rec.Expiry = &expiredAt
				saveStoreTestToken(t, store, rec)
				auth := NewAuthenticator(store, oauthServer.Client)
				auth.Now = func() time.Time { return transportTestNow }
				client, err := auth.NewHTTPClient(nil, insecureEndpoint, cfg, ClientOptions{})
				if err != nil {
					t.Fatalf("NewHTTPClient: %v", err)
				}
				rt := client.Transport.(*authenticatingTransport)
				rt.setCredential(credentialFromRecord(rec), "other-fp")
				return client, insecureEndpoint
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTransportTestStore(t)
			cfg := transportTestConfig()
			oauthServer, script := newTransportOAuthServer(t)
			endpoint := oauthServer.URL + "/mcp"

			client, targetURL := tc.setup(t, store, oauthServer, script, endpoint, cfg)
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
			authErr := transportRequireAuthError(t, err, tc.name)
			if authErr.Kind != tc.wantKind {
				t.Fatalf("error kind = %q, want %q", authErr.Kind, tc.wantKind)
			}
			if got := body.closeCount.Load(); got != 1 {
				t.Fatalf("body Close() count = %d, want 1", got)
			}
		})
	}
}

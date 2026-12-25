package mcp

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/internal/testwait"
)

func TestManager_InFlightLogoutAndAccountSwitch(t *testing.T) {
	t.Parallel()

	t.Run("200 response arriving after logout does not resurrect token A", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const tokenA = "inflight-logout-token-a"

		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})

		callHeld := make(chan struct{})
		releaseCall := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseCall) }) }
		t.Cleanup(release)

		requests := &managerRequestLog{}
		var holdFirstCall atomic.Bool
		holdFirstCall.Store(true)

		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("logout", "ok-a", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method := readManagerJSONRPCMethod(r)
				requests.record(r, method)
				if r.Header.Get("Authorization") != "Bearer "+tokenA {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				if r.Method == http.MethodPost && method == "tools/call" && holdFirstCall.CompareAndSwap(true, false) {
					heldOnce.Do(func() { close(callHeld) })
					<-releaseCall
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		tokenMgr := mcpauth.NewTokenManager(store, mcpauth.ManagerOptions{HTTPClient: auth.HTTPClient})
		auth.Manager = tokenMgr
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, tokenA, "refresh-a"))

		cfg := mcpconfig.ServerConfig{
			Name:  "logout",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer mgr.Close()
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v", regOutcomes)
		}

		type res struct {
			out string
			err error
		}
		firstCh := make(chan res, 1)
		go func() {
			out, err := managerDirectToolCall(ctx, t, reg, "logout__echo")
			firstCh <- res{out: out, err: err}
		}()

		select {
		case <-callHeld:
		case <-time.After(5 * time.Second):
			t.Fatal("first tool call never reached server")
		}

		if _, err := tokenMgr.LogoutWithConfig(ctx, endpoint, *cfg.OAuth); err != nil {
			t.Fatalf("LogoutWithConfig: %v", err)
		}
		release()

		first := <-firstCh
		if first.err != nil || first.out != "ok-a" {
			t.Fatalf("first call = (%q, %v), want (ok-a, nil)", first.out, first.err)
		}

		afterLogoutIndex := len(requests.snapshot())
		if _, err := managerDirectToolCall(ctx, t, reg, "logout__echo"); err == nil {
			t.Fatal("second call after logout succeeded, want typed auth error (token A must not be resurrected)")
		} else if authErr, ok := errors.AsType[*mcpauth.AuthError](err); !ok || !authErr.Kind.NeedsUserAuth() {
			t.Fatalf("second call error = %v, want needs-user-auth *mcpauth.AuthError", err)
		}
		for _, rec := range requests.snapshot()[afterLogoutIndex:] {
			if rec.Authorization == "Bearer "+tokenA {
				t.Fatalf("post-logout request resurrected token A: %+v", rec)
			}
		}
	})

	t.Run("200 response arriving after account switch does not pin session to token A", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const (
			tokenA = "inflight-switch-token-a"
			tokenB = "inflight-switch-token-b"
		)

		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})

		callHeld := make(chan struct{})
		releaseCall := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseCall) }) }
		t.Cleanup(release)

		requests := &managerRequestLog{}
		var holdFirstCall atomic.Bool
		holdFirstCall.Store(true)

		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("switch", "ok", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method := readManagerJSONRPCMethod(r)
				requests.record(r, method)
				authz := r.Header.Get("Authorization")
				if authz != "Bearer "+tokenA && authz != "Bearer "+tokenB {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				if r.Method == http.MethodPost && method == "tools/call" && holdFirstCall.CompareAndSwap(true, false) {
					heldOnce.Do(func() { close(callHeld) })
					<-releaseCall
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		recA := managerTokenRecord(oauth.srv.URL, endpoint, tokenA, "refresh-a")
		recA.SignInGeneration = 1
		saveManagerAuthToken(t, store, recA)

		cfg := mcpconfig.ServerConfig{
			Name:  "switch",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer mgr.Close()
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v", regOutcomes)
		}

		firstCh := make(chan error, 1)
		go func() {
			_, err := managerDirectToolCall(ctx, t, reg, "switch__echo")
			firstCh <- err
		}()

		select {
		case <-callHeld:
		case <-time.After(5 * time.Second):
			t.Fatal("first tool call never reached server")
		}

		recB := managerTokenRecord(oauth.srv.URL, endpoint, tokenB, "refresh-b")
		recB.SignInGeneration = 2
		saveManagerAuthToken(t, store, recB)
		release()

		if err := <-firstCh; err != nil {
			t.Fatalf("first call error = %v", err)
		}

		afterSwitchIndex := len(requests.snapshot())
		if out, err := managerDirectToolCall(ctx, t, reg, "switch__echo"); err != nil || out != "ok" {
			t.Fatalf("second call after account switch = (%q, %v), want (ok, nil)", out, err)
		}
		var sawTokenB bool
		for _, rec := range requests.snapshot()[afterSwitchIndex:] {
			if rec.Authorization == "Bearer "+tokenA {
				t.Fatalf("post-switch request reused token A: %+v", rec)
			}
			if rec.JSONRPCMethod == "tools/call" && rec.Authorization == "Bearer "+tokenB {
				sawTokenB = true
			}
		}
		if !sawTokenB {
			t.Fatal("post-switch tool call did not use account B token")
		}
	})

	t.Run("late 403 from account A does not contaminate account B or pin fingerprint", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const (
			tokenA = "inflight-403-token-a"
			tokenB = "inflight-403-token-b"
		)

		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})

		callHeld := make(chan struct{})
		releaseCall := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseCall) }) }
		t.Cleanup(release)

		requests := &managerRequestLog{}
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("sw403", "ok-b", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method := readManagerJSONRPCMethod(r)
				requests.record(r, method)
				authz := r.Header.Get("Authorization")
				if authz != "Bearer "+tokenA && authz != "Bearer "+tokenB {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				if r.Method == http.MethodPost && method == "tools/call" && authz == "Bearer "+tokenA {
					heldOnce.Do(func() { close(callHeld) })
					<-releaseCall
					managerAuthChallenge(w, http.StatusForbidden, oauth.prmURL(), "files:write")
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		recA := managerTokenRecord(oauth.srv.URL, endpoint, tokenA, "refresh-a")
		recA.RequestedScopes = []string{"files:read", "files:write"}
		recA.GrantedScopes = []string{"files:read"}
		recA.SignInGeneration = 1
		saveManagerAuthToken(t, store, recA)

		cfg := mcpconfig.ServerConfig{
			Name:  "sw403",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer mgr.Close()
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v", regOutcomes)
		}

		firstCh := make(chan error, 1)
		go func() {
			_, err := managerDirectToolCall(ctx, t, reg, "sw403__echo")
			firstCh <- err
		}()

		select {
		case <-callHeld:
		case <-time.After(5 * time.Second):
			t.Fatal("first tool call never reached server")
		}

		recB := managerTokenRecord(oauth.srv.URL, endpoint, tokenB, "refresh-b")
		recB.RequestedScopes = []string{"files:read", "files:write"}
		recB.GrantedScopes = []string{"files:read", "files:write"}
		recB.SignInGeneration = 2
		saveManagerAuthToken(t, store, recB)
		release()

		firstErr := <-firstCh
		if authErr, ok := errors.AsType[*mcpauth.AuthError](firstErr); !ok || authErr.Kind != mcpauth.ErrKindInsufficientScope {
			t.Fatalf("first call error = %v, want insufficient_scope", firstErr)
		}

		storedB, found, err := store.LoadToken(oauth.srv.URL, endpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken(B) = (%+v, found=%v, err=%v)", storedB, found, err)
		}
		if len(storedB.PendingRequiredScopes) != 0 || len(storedB.DeniedScopeSets) != 0 {
			t.Fatalf("account B contaminated by A's late 403: pending=%v denied=%v",
				storedB.PendingRequiredScopes, storedB.DeniedScopeSets)
		}

		afterSwitchIndex := len(requests.snapshot())
		if out, err := managerDirectToolCall(ctx, t, reg, "sw403__echo"); err != nil || out != "ok-b" {
			t.Fatalf("second call after account switch = (%q, %v), want (ok-b, nil)", out, err)
		}
		var sawTokenB bool
		for _, rec := range requests.snapshot()[afterSwitchIndex:] {
			if rec.JSONRPCMethod == "tools/call" && rec.Authorization == "Bearer "+tokenB {
				sawTokenB = true
			}
		}
		if !sawTokenB {
			t.Fatal("second call did not switch to account B token")
		}
	})

	t.Run("late 401 from issuer A after switching to issuer B does not trap B in cached needs_auth", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const (
			tokenA = "inflight-401-issuer-a"
			tokenB = "inflight-401-issuer-b"
		)

		oauthA := newManagerOAuthServer(t)
		oauthA.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})
		oauthB := newManagerOAuthServer(t)
		oauthB.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})

		callHeld := make(chan struct{})
		releaseCall := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseCall) }) }
		t.Cleanup(release)

		var activeIssuer atomic.Value
		activeIssuer.Store(oauthA.srv.URL)
		requests := &managerRequestLog{}
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("sw401", "ok-issuer-b", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method := readManagerJSONRPCMethod(r)
				requests.record(r, method)
				authz := r.Header.Get("Authorization")
				if r.Method == http.MethodPost && method == "tools/call" && authz == "Bearer "+tokenA {
					heldOnce.Do(func() { close(callHeld) })
					<-releaseCall
					managerAuthChallenge(w, http.StatusUnauthorized, oauthB.prmURL(), "files:read")
					return
				}
				if authz != "Bearer "+tokenA && authz != "Bearer "+tokenB {
					prmURL := oauthA.prmURL()
					if activeIssuer.Load().(string) == oauthB.srv.URL {
						prmURL = oauthB.prmURL()
					}
					managerAuthChallenge(w, http.StatusUnauthorized, prmURL, "files:read")
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauthA.serveMetadata(endpoint)
		oauthB.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauthA.srv, oauthB.srv, srv)
		tokenMgr := mcpauth.NewTokenManager(store, mcpauth.ManagerOptions{HTTPClient: auth.HTTPClient})
		auth.Manager = tokenMgr
		saveManagerAuthToken(t, store, managerTokenRecord(oauthA.srv.URL, endpoint, tokenA, "refresh-a"))

		cfg := mcpconfig.ServerConfig{
			Name:  "sw401",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer mgr.Close()
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v", regOutcomes)
		}

		firstCh := make(chan error, 1)
		go func() {
			_, err := managerDirectToolCall(ctx, t, reg, "sw401__echo")
			firstCh <- err
		}()

		select {
		case <-callHeld:
		case <-time.After(5 * time.Second):
			t.Fatal("first tool call never reached server")
		}

		// Log out issuer A and switch to issuer B while call 1 is held.
		if _, err := tokenMgr.LogoutWithConfig(ctx, endpoint, *cfg.OAuth); err != nil {
			t.Fatalf("LogoutWithConfig: %v", err)
		}
		activeIssuer.Store(oauthB.srv.URL)
		saveManagerAuthToken(t, store, managerTokenRecord(oauthB.srv.URL, endpoint, tokenB, "refresh-b"))
		release()

		firstErr := <-firstCh
		if authErr, ok := errors.AsType[*mcpauth.AuthError](firstErr); !ok || !authErr.Kind.NeedsUserAuth() {
			t.Fatalf("first call error = %v, want needs-user-auth error", firstErr)
		}

		// Next call must replace the session and succeed with issuer B's token, not return cached needs_auth!
		if out, err := managerDirectToolCall(ctx, t, reg, "sw401__echo"); err != nil || out != "ok-issuer-b" {
			t.Fatalf("second call after issuer switch = (%q, %v), want (ok-issuer-b, nil)", out, err)
		}
	})
}

func TestManager_AnonymousSessionReplacementTeardownDELETENeverColdAttaches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const postLoginToken = "post-login-secret-bearer"
	oauth := newManagerOAuthServer(t)

	var (
		mu                sync.Mutex
		anonSessionID     string
		deleteAuthHeaders []string
	)
	deleteObserved := make(chan struct{})
	var deleteOnce sync.Once

	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("anondel", "ok", nil), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sid := r.Header.Get("Mcp-Session-Id")
			authHdr := r.Header.Get("Authorization")
			if r.Method == http.MethodDelete {
				mu.Lock()
				if anonSessionID != "" && sid == anonSessionID {
					deleteAuthHeaders = append(deleteAuthHeaders, authHdr)
					deleteOnce.Do(func() { close(deleteObserved) })
				}
				mu.Unlock()
				if authHdr == "" {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				w.WriteHeader(http.StatusOK)
				return
			}
			mu.Lock()
			if anonSessionID == "" && sid != "" && authHdr == "" {
				anonSessionID = sid
			}
			mu.Unlock()
			next.ServeHTTP(w, r)
		})
	})
	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)
	store, auth := newManagerAuth(t, oauth.srv, srv)

	cfg := mcpconfig.ServerConfig{
		Name:  "anondel",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes = %+v", outcomes)
	}
	defer mgr.Close()
	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools outcomes = %+v", regOutcomes)
	}

	// Proactive sign-in after anonymous session connected.
	rec := managerTokenRecord(oauth.srv.URL, endpoint, postLoginToken, "post-login-refresh")
	rec.SignInID = "signin-post-login"
	rec.SignInGeneration = 1
	saveManagerAuthToken(t, store, rec)

	// Trigger session replacement and teardown of the old anonymous session.
	if out, err := managerDirectToolCall(ctx, t, reg, "anondel__echo"); err != nil || out != "ok" {
		t.Fatalf("echo after sign-in = (%q, %v), want (ok, nil)", out, err)
	}
	select {
	case <-deleteObserved:
	case <-time.After(5 * time.Second):
		t.Fatal("teardown DELETE for old anonymous session was never observed")
	}
	mu.Lock()
	gotDeletes := slices.Clone(deleteAuthHeaders)
	mu.Unlock()
	for _, hdr := range gotDeletes {
		if hdr != "" {
			t.Fatalf("dying anonymous session teardown DELETE cold-attached Authorization %q (all=%v)", hdr, gotDeletes)
		}
	}
}

func TestManager_InsufficientScopePreservesStorageFailureInDiagnostics(t *testing.T) {
	t.Parallel()

	collectKinds := func(err error) []mcpauth.AuthErrorKind {
		var kinds []mcpauth.AuthErrorKind
		var walk func(error)
		walk = func(e error) {
			if e == nil {
				return
			}
			if ae, ok := e.(*mcpauth.AuthError); ok { //nolint:errorlint // intentionally inspects each direct node while walking the unwrap tree
				kinds = append(kinds, ae.Kind)
				return
			}
			switch u := e.(type) { //nolint:errorlint // intentionally dispatches single/multi Unwrap on the current node
			case interface{ Unwrap() []error }:
				for _, child := range u.Unwrap() {
					walk(child)
				}
			case interface{ Unwrap() error }:
				walk(u.Unwrap())
			}
		}
		walk(err)
		return kinds
	}

	t.Run("challenge storage failure is joined in call error and session diagnostics", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const token = "scope-storage-err-token"
		oauth := newManagerOAuthServer(t)
		root := t.TempDir()
		var chPath string
		var rejectCall atomic.Bool
		var blockOnce sync.Once
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("scoperr", "ok", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method := readManagerJSONRPCMethod(r)
				if r.Header.Get("Authorization") != "Bearer "+token {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				if method == "tools/call" && rejectCall.Load() {
					blockOnce.Do(func() {
						_ = os.Remove(chPath)
						_ = os.MkdirAll(chPath, 0o700)
					})
					w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+oauth.prmURL()+`", error="insufficient_scope", scope="files:write"`)
					w.WriteHeader(http.StatusForbidden)
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		chPath = filepath.Join(root, "challenges", mcpauth.EndpointKey(endpoint)+".json")
		oauth.serveMetadata(endpoint)
		store, err := mcpauth.OpenStore(root)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		tlsClient := newManagerTestTLSClient(t, oauth.srv, srv)
		auth := mcpauth.NewAuthenticator(store, tlsClient)
		rec := managerTokenRecord(oauth.srv.URL, endpoint, token, "refresh-1")
		rec.SignInID = "signin-scope-err"
		rec.SignInGeneration = 1
		saveManagerAuthToken(t, store, rec)

		cfg := mcpconfig.ServerConfig{
			Name:  "scoperr",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer mgr.Close()
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools outcomes = %+v", regOutcomes)
		}
		rejectCall.Store(true)

		_, callErr := managerDirectToolCall(ctx, t, reg, "scoperr__echo")
		primary, ok := errors.AsType[*mcpauth.AuthError](callErr)
		if !ok || primary.Kind != mcpauth.ErrKindInsufficientScope || !slices.Equal(primary.Scopes, []string{"files:write"}) {
			t.Fatalf("primary call error = %v, want insufficient_scope [files:write]", callErr)
		}
		if gotKinds := collectKinds(callErr); !slices.Contains(gotKinds, mcpauth.ErrKindConfiguration) {
			t.Fatalf("callErr auth kinds = %v, want joined %q alongside %q", gotKinds, mcpauth.ErrKindConfiguration, mcpauth.ErrKindInsufficientScope)
		}
		mgr.conns[0].mu.Lock()
		diagErr := mgr.conns[0].lastErr
		mgr.conns[0].mu.Unlock()
		if diagKinds := collectKinds(diagErr); !slices.Contains(diagKinds, mcpauth.ErrKindInsufficientScope) || !slices.Contains(diagKinds, mcpauth.ErrKindConfiguration) {
			t.Fatalf("session diagnostics lastErr kinds = %v (err=%v), want both insufficient_scope and configuration", diagKinds, diagErr)
		}
	})

	t.Run("pending-scope lock failure is joined in call error and session diagnostics", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const token = "scope-lock-err-token"
		oauth := newManagerOAuthServer(t)
		var rejectCall atomic.Bool
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("scopelock", "ok", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method := readManagerJSONRPCMethod(r)
				if r.Header.Get("Authorization") != "Bearer "+token {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				if method == "tools/call" && rejectCall.Load() {
					w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+oauth.prmURL()+`", error="insufficient_scope", scope="files:admin"`)
					w.WriteHeader(http.StatusForbidden)
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		auth.Manager = mcpauth.NewTokenManager(store, mcpauth.ManagerOptions{
			HTTPClient:      auth.HTTPClient,
			LockWaitTimeout: 40 * time.Millisecond,
		})
		rec := managerTokenRecord(oauth.srv.URL, endpoint, token, "refresh-1")
		rec.SignInID = "signin-scope-lock"
		rec.SignInGeneration = 1
		saveManagerAuthToken(t, store, rec)

		cfg := mcpconfig.ServerConfig{
			Name:  "scopelock",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer mgr.Close()
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools outcomes = %+v", regOutcomes)
		}

		holder, err := store.AcquireTokenLock(ctx, oauth.srv.URL, endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		t.Cleanup(holder.Unlock)
		rejectCall.Store(true)

		_, callErr := managerDirectToolCall(ctx, t, reg, "scopelock__echo")
		primary, ok := errors.AsType[*mcpauth.AuthError](callErr)
		if !ok || primary.Kind != mcpauth.ErrKindInsufficientScope || !slices.Equal(primary.Scopes, []string{"files:admin"}) {
			t.Fatalf("primary call error = %v, want insufficient_scope [files:admin]", callErr)
		}
		if gotKinds := collectKinds(callErr); !slices.Contains(gotKinds, mcpauth.ErrKindTransient) {
			t.Fatalf("callErr auth kinds = %v, want joined %q alongside %q", gotKinds, mcpauth.ErrKindTransient, mcpauth.ErrKindInsufficientScope)
		}
		mgr.conns[0].mu.Lock()
		diagErr := mgr.conns[0].lastErr
		mgr.conns[0].mu.Unlock()
		if diagKinds := collectKinds(diagErr); !slices.Contains(diagKinds, mcpauth.ErrKindInsufficientScope) || !slices.Contains(diagKinds, mcpauth.ErrKindTransient) {
			t.Fatalf("session diagnostics lastErr kinds = %v (err=%v), want both insufficient_scope and transient", diagKinds, diagErr)
		}
	})
}

func TestManager_RetryFailedToolsRegisteredCtxCancelAndInFlight(t *testing.T) {
	t.Parallel()

	t.Run("canceled ctx aborts replacement dial without stamping backoff", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const (
			token1 = "retry-cancel-token-1"
			token2 = "retry-cancel-token-2"
		)
		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})
		var activeToken atomic.Value
		activeToken.Store(token1)
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("retrycancel", "ok", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				want, _ := activeToken.Load().(string)
				if r.Header.Get("Authorization") != "Bearer "+want {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		rec1 := managerTokenRecord(oauth.srv.URL, endpoint, token1, "refresh-1")
		rec1.SignInID = "signin-rc-1"
		rec1.SignInGeneration = 1
		saveManagerAuthToken(t, store, rec1)

		cfg := mcpconfig.ServerConfig{
			Name:  "retrycancel",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		var dialCount atomic.Int32
		dialBlocked := make(chan struct{})
		var blockedOnce sync.Once
		dial := func(dialCtx context.Context) (mcpsdk.Transport, error) {
			if dialCount.Add(1) == 2 {
				blockedOnce.Do(func() { close(dialBlocked) })
				<-dialCtx.Done()
				return nil, dialCtx.Err()
			}
			return transportForConfigWithEnvAuth(cfg, os.Environ, auth)
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg},
			[]func(context.Context) (mcpsdk.Transport, error){dial}, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer mgr.Close()

		fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		mgr.conns[0].mu.Lock()
		mgr.conns[0].now = func() time.Time { return fixedNow }
		mgr.conns[0].mu.Unlock()

		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools outcomes = %+v", regOutcomes)
		}

		// Force needs_auth on the registered connection, then sign in with token2.
		activeToken.Store(token2)
		if _, err := managerDirectToolCall(ctx, t, reg, "retrycancel__echo"); err == nil {
			t.Fatal("expected auth refusal after server revoked token1")
		}
		rec2 := managerTokenRecord(oauth.srv.URL, endpoint, token2, "refresh-2")
		rec2.SignInID = "signin-rc-2"
		rec2.SignInGeneration = 2
		saveManagerAuthToken(t, store, rec2)

		retryCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		outcomesCh := make(chan []ServerOutcome, 1)
		go func() {
			_, retryOutcomes := mgr.RetryFailed(retryCtx, reg)
			outcomesCh <- retryOutcomes
		}()
		select {
		case <-dialBlocked:
		case <-time.After(5 * time.Second):
			t.Fatal("replacement dial never started")
		}
		cancel()

		select {
		case retryOutcomes := <-outcomesCh:
			if len(retryOutcomes) != 1 || !errors.Is(retryOutcomes[0].Err, context.Canceled) {
				t.Fatalf("RetryFailed after cancel outcomes = %+v, want [context.Canceled]", retryOutcomes)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("RetryFailed ignored ctx cancellation on toolsRegistered replacement path")
		}

		// Cancellation must NOT stamp backoff or clobber status into degraded:
		// an immediate RetryFailed at the exact same fake clock time must recover.
		_, secondOutcomes := mgr.RetryFailed(ctx, reg)
		if len(secondOutcomes) != 0 {
			t.Fatalf("immediate RetryFailed after canceled attempt outcomes = %+v, want empty (no backoff stamped)", secondOutcomes)
		}
		if got := dialCount.Load(); got != 3 {
			t.Fatalf("dial count = %d, want 3 (initial + canceled + immediate recovery)", got)
		}
		if out, err := managerDirectToolCall(ctx, t, reg, "retrycancel__echo"); err != nil || out != "ok" {
			t.Fatalf("echo after recovery = (%q, %v), want (ok, nil)", out, err)
		}
	})

	t.Run("concurrent inFlight replacement waits and does not return stale error", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const (
			token1 = "retry-inflight-token-1"
			token2 = "retry-inflight-token-2"
		)
		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})
		var activeToken atomic.Value
		activeToken.Store(token1)
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("retryflight", "ok", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				want, _ := activeToken.Load().(string)
				if r.Header.Get("Authorization") != "Bearer "+want {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		rec1 := managerTokenRecord(oauth.srv.URL, endpoint, token1, "refresh-1")
		rec1.SignInID = "signin-if-1"
		rec1.SignInGeneration = 1
		saveManagerAuthToken(t, store, rec1)

		cfg := mcpconfig.ServerConfig{
			Name:  "retryflight",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		var dialCount atomic.Int32
		dialEntered := make(chan struct{})
		releaseDial := make(chan struct{})
		var enteredOnce, releaseOnce sync.Once
		unblockDial := func() { releaseOnce.Do(func() { close(releaseDial) }) }
		t.Cleanup(unblockDial)
		dial := func(dialCtx context.Context) (mcpsdk.Transport, error) {
			if dialCount.Add(1) == 2 {
				enteredOnce.Do(func() { close(dialEntered) })
				select {
				case <-releaseDial:
				case <-dialCtx.Done():
					return nil, dialCtx.Err()
				}
			}
			return transportForConfigWithEnvAuth(cfg, os.Environ, auth)
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg},
			[]func(context.Context) (mcpsdk.Transport, error){dial}, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer mgr.Close()
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools outcomes = %+v", regOutcomes)
		}

		activeToken.Store(token2)
		if _, err := managerDirectToolCall(ctx, t, reg, "retryflight__echo"); err == nil {
			t.Fatal("expected auth refusal after server revoked token1")
		}
		rec2 := managerTokenRecord(oauth.srv.URL, endpoint, token2, "refresh-2")
		rec2.SignInID = "signin-if-2"
		rec2.SignInGeneration = 2
		saveManagerAuthToken(t, store, rec2)

		// Pause RetryFailed after connectIfRetryable's initial check so a
		// concurrent tool call claims the replacement flight first.
		fpEntered := make(chan struct{})
		releaseFP := make(chan struct{})
		var fpCalls atomic.Int32
		var waitOnce sync.Once
		retryWaiting := make(chan struct{})
		origFP := mgr.conns[0].fingerprint
		mgr.conns[0].mu.Lock()
		mgr.conns[0].fingerprint = func() string {
			if fpCalls.Add(1) == 1 {
				close(fpEntered)
				<-releaseFP
			}
			return origFP()
		}
		mgr.conns[0].onWaitReplacement = func() {
			waitOnce.Do(func() { close(retryWaiting) })
		}
		mgr.conns[0].mu.Unlock()

		retryOutcomesCh := make(chan []ServerOutcome, 1)
		go func() {
			_, retryOutcomes := mgr.RetryFailed(ctx, reg)
			retryOutcomesCh <- retryOutcomes
		}()
		<-fpEntered

		callErrCh := make(chan error, 1)
		go func() {
			_, err := managerDirectToolCall(ctx, t, reg, "retryflight__echo")
			callErrCh <- err
		}()
		select {
		case <-dialEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent tool call did not start replacement dial")
		}
		close(releaseFP)

		select {
		case <-retryWaiting:
		case <-time.After(5 * time.Second):
			t.Fatal("RetryFailed did not wait on in-flight replacement")
		}
		unblockDial()

		if callErr := <-callErrCh; callErr != nil {
			t.Fatalf("concurrent tool call failed: %v", callErr)
		}
		if retryOutcomes := <-retryOutcomesCh; len(retryOutcomes) != 0 {
			t.Fatalf("RetryFailed returned stale error while replacement succeeded: %+v", retryOutcomes)
		}
	})
}

func TestManager_StandaloneGETHeaderSetupDeadline(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("headerless standalone GET fails when setup ends instead of hanging", func(t *testing.T) {
		t.Parallel()
		const accessToken = "headerless-get-token"
		oauth := newManagerOAuthServer(t)
		getStarted := make(chan struct{})
		releaseGET := make(chan struct{})
		var startOnce, releaseOnce sync.Once
		closeRelease := func() { releaseOnce.Do(func() { close(releaseGET) }) }
		t.Cleanup(closeRelease)

		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("hangget", "unused", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+accessToken {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				if r.Method == http.MethodGet {
					startOnce.Do(func() { close(getStarted) })
					// Accept GET but never send response headers until client cancels or cleanup runs.
					select {
					case <-r.Context().Done():
					case <-releaseGET:
					}
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, accessToken, "refresh"))

		cfg := mcpconfig.ServerConfig{
			Name:  "hangget",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		// Setup ends once the GET is waiting for headers, however long the handshake took.
		setupCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		done := make(chan struct{})
		var (
			mgr      *Manager
			outcomes []ServerOutcome
		)
		go func() {
			defer close(done)
			mgr, outcomes = NewManager(setupCtx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		}()

		select {
		case <-getStarted:
			cancel()
		case <-time.After(5 * time.Second):
			closeRelease()
			t.Fatal("streamable standalone GET never reached server")
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			closeRelease()
			t.Fatal("NewManager hung past the end of setup waiting on standalone GET response headers")
		}
		closeRelease()
		defer mgr.Close()
		if len(outcomes) != 1 || outcomes[0].Stage != "connect" || outcomes[0].Err == nil {
			t.Fatalf("NewManager outcomes = %+v, want 1 connect-stage failure", outcomes)
		}
	})

	t.Run("healthy standalone GET stream survives setup context cancellation without total timeout", func(t *testing.T) {
		t.Parallel()
		const accessToken = "healthy-get-token"
		oauth := newManagerOAuthServer(t)
		getOpen := make(chan struct{})
		getClosed := make(chan struct{})
		var openOnce, closedOnce sync.Once
		releaseGET := make(chan struct{})
		var releaseOnce sync.Once
		closeRelease := func() { releaseOnce.Do(func() { close(releaseGET) }) }
		t.Cleanup(closeRelease)

		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("healthyget", "alive", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+accessToken {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				if r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					if flusher, ok := w.(http.Flusher); ok {
						flusher.Flush()
					}
					openOnce.Do(func() { close(getOpen) })
					select {
					case <-r.Context().Done():
						closedOnce.Do(func() { close(getClosed) })
					case <-releaseGET:
					}
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, accessToken, "refresh"))

		cfg := mcpconfig.ServerConfig{
			Name:  "healthyget",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		setupCtx, setupCancel := context.WithTimeout(ctx, 2*time.Second)
		mgr, outcomes := NewManager(setupCtx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			setupCancel()
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer func() {
			closeRelease()
			mgr.Close()
		}()
		select {
		case <-getOpen:
		case <-time.After(5 * time.Second):
			setupCancel()
			t.Fatal("standalone GET never opened")
		}

		// Cancel setupCtx immediately after setup returns; the healthy stream must stay open!
		setupCancel()

		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v", regOutcomes)
		}
		if out, err := managerDirectToolCall(ctx, t, reg, "healthyget__echo"); err != nil || out != "alive" {
			t.Fatalf("tool call after setupCtx cancel = (%q, %v), want (alive, nil)", out, err)
		}
		select {
		case <-getClosed:
			t.Fatal("healthy standalone GET stream was closed after setupCtx cancellation")
		default:
		}
	})
}

func TestManager_NonLoopbackAnonymousHTTPAndSSE(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, kind := range []string{"http", "sse"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			server := newManagerEchoServer("anon-"+kind, "pong-"+kind, nil)
			var handler http.Handler
			switch kind {
			case "http":
				handler = mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server {
					return server
				}, &mcpsdk.StreamableHTTPOptions{
					JSONResponse:               true,
					DisableLocalhostProtection: true,
				})
			case "sse":
				handler = mcpsdk.NewSSEHandler(func(*http.Request) *mcpsdk.Server {
					return server
				}, &mcpsdk.SSEOptions{
					DisableLocalhostProtection: true,
				})
			}
			srv := httptest.NewServer(handler)
			t.Cleanup(srv.Close)

			parsed, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatalf("url.Parse: %v", err)
			}
			targetAddr := srv.Listener.Addr().String()
			dialer := &net.Dialer{Timeout: 5 * time.Second}
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, network, targetAddr)
			}
			t.Cleanup(transport.CloseIdleConnections)

			endpoint := "http://mcp.nonloopback.test:" + parsed.Port()
			store, err := mcpauth.OpenStore(t.TempDir())
			if err != nil {
				t.Fatalf("OpenStore: %v", err)
			}
			auth := mcpauth.NewAuthenticator(store, &http.Client{Transport: transport})

			cfg := mcpconfig.ServerConfig{Name: "anon", Type: kind, URL: endpoint}
			mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
			if len(outcomes) != 0 {
				t.Fatalf("NewManager(%s, non-loopback anonymous) outcomes = %+v", kind, outcomes)
			}
			defer mgr.Close()
			reg := tool.NewRegistry()
			if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
				t.Fatalf("RegisterTools = %+v", regOutcomes)
			}
			if out, err := managerDirectToolCall(ctx, t, reg, "anon__echo"); err != nil || out != "pong-"+kind {
				t.Fatalf("tool call = (%q, %v), want pong-%s", out, err, kind)
			}
		})
	}
}

func TestManager_BackgroundRefusalBeforeRegistration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("background 401 before RegisterTools still registers tools and recovers on credential change", func(t *testing.T) {
		t.Parallel()
		const (
			token1 = "bg-refusal-token-1"
			token2 = "bg-refusal-token-2"
		)
		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})
		var getCount atomic.Int32
		var acceptToken2 atomic.Bool
		releaseFirstGET := make(chan struct{})
		var releaseFirstOnce sync.Once
		releaseFirst := func() { releaseFirstOnce.Do(func() { close(releaseFirstGET) }) }
		t.Cleanup(releaseFirst)
		releaseLater := make(chan struct{})
		var releaseLaterOnce sync.Once
		closeLater := func() { releaseLaterOnce.Do(func() { close(releaseLater) }) }
		t.Cleanup(closeLater)

		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("bg", "recovered-bg", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authz := r.Header.Get("Authorization")
				if acceptToken2.Load() {
					if authz != "Bearer "+token2 {
						managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
						return
					}
				} else if authz != "Bearer "+token1 {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				if r.Method == http.MethodGet {
					switch getCount.Add(1) {
					case 1:
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(http.StatusOK)
						if flusher, ok := w.(http.Flusher); ok {
							flusher.Flush()
						}
						select {
						case <-releaseFirstGET:
						case <-r.Context().Done():
							return
						}
						_, _ = io.WriteString(w, "retry: 1\n\n")
						if flusher, ok := w.(http.Flusher); ok {
							flusher.Flush()
						}
						return
					case 2:
						// Background reconnect hits 401 -> refresh fails -> needs_auth before RegisterTools!
						managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
						return
					default:
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(http.StatusOK)
						if flusher, ok := w.(http.Flusher); ok {
							flusher.Flush()
						}
						select {
						case <-releaseLater:
						case <-r.Context().Done():
						}
						return
					}
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, token1, "refresh-1"))

		cfg := mcpconfig.ServerConfig{
			Name:  "bg",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer func() {
			closeLater()
			mgr.Close()
		}()

		// Trigger background 401 BEFORE RegisterTools is called.
		releaseFirst()
		testwait.Until(t, "background 401 to mark conn needs_auth before RegisterTools", func() bool {
			servers := mgr.Servers()
			return len(servers) == 1 && servers[0].Status == "needs_auth"
		})

		defs := mgr.ToolDefinitions()
		if len(defs) != 1 || defs[0].Name != "bg__echo" {
			t.Fatalf("ToolDefinitions = %+v, want [bg__echo]", defs)
		}

		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v", regOutcomes)
		}
		if reg.Get("bg__echo") == nil {
			t.Fatal("RegisterTools skipped bg__echo even though ToolDefinitions advertised it (zombie server)")
		}

		// Calling before credential change returns cached typed auth error.
		if _, err := managerDirectToolCall(ctx, t, reg, "bg__echo"); err == nil {
			t.Fatal("call before credential change succeeded, want cached auth error")
		} else if authErr, ok := errors.AsType[*mcpauth.AuthError](err); !ok || !authErr.Kind.NeedsUserAuth() {
			t.Fatalf("error = %v, want needs-user-auth *mcpauth.AuthError", err)
		}

		// Save new credential -> prepareCallSession replaces session and call succeeds!
		acceptToken2.Store(true)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, token2, "refresh-2"))
		if out, err := managerDirectToolCall(ctx, t, reg, "bg__echo"); err != nil || out != "recovered-bg" {
			t.Fatalf("call after credential change = (%q, %v), want (recovered-bg, nil)", out, err)
		}
		if servers := mgr.Servers(); len(servers) != 1 || servers[0].Status != "connected" {
			t.Fatalf("Servers after recovery = %+v, want connected", servers)
		}
	})

	t.Run("RetryFailed reconnects needs_auth conn on credential change without collision", func(t *testing.T) {
		t.Parallel()
		const (
			token1 = "bg-retry-token-1"
			token2 = "bg-retry-token-2"
		)
		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})
		var getCount atomic.Int32
		var acceptToken2 atomic.Bool
		releaseFirstGET := make(chan struct{})
		var releaseFirstOnce sync.Once
		releaseFirst := func() { releaseFirstOnce.Do(func() { close(releaseFirstGET) }) }
		t.Cleanup(releaseFirst)
		releaseLater := make(chan struct{})
		var releaseLaterOnce sync.Once
		closeLater := func() { releaseLaterOnce.Do(func() { close(releaseLater) }) }
		t.Cleanup(closeLater)

		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("bgretry", "ok-retry", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authz := r.Header.Get("Authorization")
				if acceptToken2.Load() {
					if authz != "Bearer "+token2 {
						managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
						return
					}
				} else if authz != "Bearer "+token1 {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				if r.Method == http.MethodGet {
					switch getCount.Add(1) {
					case 1:
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(http.StatusOK)
						if flusher, ok := w.(http.Flusher); ok {
							flusher.Flush()
						}
						select {
						case <-releaseFirstGET:
						case <-r.Context().Done():
							return
						}
						_, _ = io.WriteString(w, "retry: 1\n\n")
						if flusher, ok := w.(http.Flusher); ok {
							flusher.Flush()
						}
						return
					case 2:
						managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
						return
					default:
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(http.StatusOK)
						if flusher, ok := w.(http.Flusher); ok {
							flusher.Flush()
						}
						select {
						case <-releaseLater:
						case <-r.Context().Done():
						}
						return
					}
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, token1, "refresh-1"))

		cfg := mcpconfig.ServerConfig{
			Name:  "bgretry",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer func() {
			closeLater()
			mgr.Close()
		}()

		releaseFirst()
		testwait.Until(t, "background 401 to mark conn needs_auth", func() bool {
			servers := mgr.Servers()
			return len(servers) == 1 && servers[0].Status == "needs_auth"
		})

		// First test when RegisterTools WAS called: RetryFailed after credential change must reconnect without collision.
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v", regOutcomes)
		}
		acceptToken2.Store(true)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, token2, "refresh-2"))

		_, retryOutcomes := mgr.RetryFailed(ctx, reg)
		if len(retryOutcomes) != 0 {
			t.Fatalf("RetryFailed outcomes = %+v, want none", retryOutcomes)
		}
		if servers := mgr.Servers(); len(servers) != 1 || servers[0].Status != "connected" {
			t.Fatalf("Servers after RetryFailed = %+v, want connected", servers)
		}
		if out, err := managerDirectToolCall(ctx, t, reg, "bgretry__echo"); err != nil || out != "ok-retry" {
			t.Fatalf("tool call after RetryFailed = (%q, %v), want (ok-retry, nil)", out, err)
		}
	})

	t.Run("RetryFailed registers tools when conn had tools and became needs_auth before RegisterTools was called", func(t *testing.T) {
		t.Parallel()
		const (
			token1 = "bg-unreg-token-1"
			token2 = "bg-unreg-token-2"
		)
		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})
		var getCount atomic.Int32
		var acceptToken2 atomic.Bool
		releaseFirstGET := make(chan struct{})
		var releaseFirstOnce sync.Once
		releaseFirst := func() { releaseFirstOnce.Do(func() { close(releaseFirstGET) }) }
		t.Cleanup(releaseFirst)
		releaseLater := make(chan struct{})
		var releaseLaterOnce sync.Once
		closeLater := func() { releaseLaterOnce.Do(func() { close(releaseLater) }) }
		t.Cleanup(closeLater)

		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("bgunreg", "ok-unreg", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authz := r.Header.Get("Authorization")
				if acceptToken2.Load() {
					if authz != "Bearer "+token2 {
						managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
						return
					}
				} else if authz != "Bearer "+token1 {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				if r.Method == http.MethodGet {
					switch getCount.Add(1) {
					case 1:
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(http.StatusOK)
						if flusher, ok := w.(http.Flusher); ok {
							flusher.Flush()
						}
						select {
						case <-releaseFirstGET:
						case <-r.Context().Done():
							return
						}
						_, _ = io.WriteString(w, "retry: 1\n\n")
						if flusher, ok := w.(http.Flusher); ok {
							flusher.Flush()
						}
						return
					case 2:
						managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
						return
					default:
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(http.StatusOK)
						if flusher, ok := w.(http.Flusher); ok {
							flusher.Flush()
						}
						select {
						case <-releaseLater:
						case <-r.Context().Done():
						}
						return
					}
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, token1, "refresh-1"))

		cfg := mcpconfig.ServerConfig{
			Name:  "bgunreg",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer func() {
			closeLater()
			mgr.Close()
		}()

		releaseFirst()
		testwait.Until(t, "background 401 to mark conn needs_auth", func() bool {
			servers := mgr.Servers()
			return len(servers) == 1 && servers[0].Status == "needs_auth"
		})

		// RegisterTools was NOT called yet; after credential change, RetryFailed must reconnect AND register tools.
		reg := tool.NewRegistry()
		acceptToken2.Store(true)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, token2, "refresh-2"))

		recovered, retryOutcomes := mgr.RetryFailed(ctx, reg)
		if len(retryOutcomes) != 0 {
			t.Fatalf("RetryFailed outcomes = %+v, want none", retryOutcomes)
		}
		if len(recovered) != 1 || recovered[0].Name != "bgunreg" || !slices.Equal(recovered[0].Tools, []string{"bgunreg__echo"}) {
			t.Fatalf("RetryFailed recovered = %+v, want bgunreg with [bgunreg__echo]", recovered)
		}
		if out, err := managerDirectToolCall(ctx, t, reg, "bgunreg__echo"); err != nil || out != "ok-unreg" {
			t.Fatalf("tool call after RetryFailed = (%q, %v), want (ok-unreg, nil)", out, err)
		}
	})
}

func TestManager_StandaloneGET403SingleAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const accessToken = "single-get-403-token"

	oauth := newManagerOAuthServer(t)
	oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})
	var firstSessionID sync.Map
	var oldSession403s atomic.Int32
	firstGETOpen := make(chan struct{})
	releaseFirstGET := make(chan struct{})
	var openOnce, releaseFirstOnce sync.Once
	releaseFirst := func() { releaseFirstOnce.Do(func() { close(releaseFirstGET) }) }
	t.Cleanup(releaseFirst)
	releaseLater := make(chan struct{})
	var releaseLaterOnce sync.Once
	closeLater := func() { releaseLaterOnce.Do(func() { close(releaseLater) }) }
	t.Cleanup(closeLater)

	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("singleget", "ran", nil), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if token != accessToken {
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			if r.Method == http.MethodGet {
				sid := r.Header.Get("Mcp-Session-Id")
				if sid != "" {
					if _, loaded := firstSessionID.LoadOrStore("id", sid); !loaded {
						// First GET on initial session opens cleanly then asks SDK to reconnect after 1ms.
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(http.StatusOK)
						if flusher, ok := w.(http.Flusher); ok {
							flusher.Flush()
						}
						openOnce.Do(func() { close(firstGETOpen) })
						select {
						case <-releaseFirstGET:
						case <-r.Context().Done():
							return
						}
						_, _ = io.WriteString(w, "retry: 1\n\n")
						if flusher, ok := w.(http.Flusher); ok {
							flusher.Flush()
						}
						return
					}
					if first, _ := firstSessionID.Load("id"); first == sid {
						// Any reconnect GET on the old session returns 403 insufficient_scope.
						oldSession403s.Add(1)
						managerAuthChallenge(w, http.StatusForbidden, oauth.prmURL(), "files:write")
						return
					}
				}
				// Replacement session's standalone GET opens cleanly.
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				select {
				case <-releaseLater:
				case <-r.Context().Done():
				}
				return
			}
			next.ServeHTTP(w, r)
		})
	})

	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)
	store, auth := newManagerAuth(t, oauth.srv, srv)
	saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, accessToken, "refresh"))

	cfg := mcpconfig.ServerConfig{
		Name:  "singleget",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
	// Production dial (NO MaxRetries override — uses SDK default MaxRetries = 5!).
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes = %+v", outcomes)
	}
	defer func() {
		closeLater()
		mgr.Close()
	}()
	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools = %+v", regOutcomes)
	}

	select {
	case <-firstGETOpen:
	case <-time.After(5 * time.Second):
		t.Fatal("standalone GET never opened")
	}
	oldSess := mgr.conns[0].lockedSession()
	oldSessDone := make(chan error, 1)
	go func() { oldSessDone <- oldSess.Wait() }()
	releaseFirst()

	// Wait for the SDK's standalone SSE goroutine to actually fail the session
	// so any spurious retries finish before we assert the attempt count.
	select {
	case <-oldSessDone:
	case <-time.After(5 * time.Second):
		t.Fatal("old session did not terminate promptly after standalone GET 403")
	}
	testwait.Until(t, "403 on standalone GET to latch connection", func() bool {
		c := &mgr.conns[0]
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.latched && c.needsReplacement
	})

	if got := oldSession403s.Load(); got != 1 {
		t.Fatalf("403 GET attempts on old session = %d, want exactly 1 (no SDK 5-retry loop)", got)
	}
	if out, err := managerDirectToolCall(ctx, t, reg, "singleget__echo"); err != nil || out != "ran" {
		t.Fatalf("tool call after single-attempt 403 latch = (%q, %v), want (ran, nil)", out, err)
	}
	if got := oldSession403s.Load(); got != 1 {
		t.Fatalf("403 GET attempts on old session after replacement = %d, want still 1", got)
	}
}

func TestManager_FailedReplacementClosesOldSessionAndStopsStream(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, tc := range []struct {
		name           string
		nonAuthFailure bool
	}{
		{name: "auth failure closes old session and stops SSE stream", nonAuthFailure: false},
		{name: "non-auth failure closes old session and stops SSE stream", nonAuthFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const tokenA = "old-session-token-a"
			oauth := newManagerOAuthServer(t)
			oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
				writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
			})

			streamOpen := make(chan struct{})
			streamClosed := make(chan struct{})
			var openOnce, closeOnce sync.Once
			var failReplacement atomic.Bool

			srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("teardown", "ok", nil), func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if failReplacement.Load() && tc.nonAuthFailure {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					if r.Header.Get("Authorization") != "Bearer "+tokenA {
						managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
						return
					}
					if r.Method == http.MethodGet {
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(http.StatusOK)
						if flusher, ok := w.(http.Flusher); ok {
							flusher.Flush()
						}
						openOnce.Do(func() { close(streamOpen) })
						<-r.Context().Done()
						closeOnce.Do(func() { close(streamClosed) })
						return
					}
					next.ServeHTTP(w, r)
				})
			})
			endpoint := managerCanonicalEndpoint(t, srv.URL)
			oauth.serveMetadata(endpoint)
			store, auth := newManagerAuth(t, oauth.srv, srv)
			tokenMgr := mcpauth.NewTokenManager(store, mcpauth.ManagerOptions{HTTPClient: auth.HTTPClient})
			auth.Manager = tokenMgr
			saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, tokenA, "refresh-a"))

			cfg := mcpconfig.ServerConfig{
				Name:  "teardown",
				Type:  "http",
				URL:   srv.URL,
				OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
			}
			mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
			if len(outcomes) != 0 {
				t.Fatalf("NewManager outcomes = %+v", outcomes)
			}
			defer mgr.Close()
			reg := tool.NewRegistry()
			if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
				t.Fatalf("RegisterTools = %+v", regOutcomes)
			}

			select {
			case <-streamOpen:
			case <-time.After(5 * time.Second):
				t.Fatal("initial standalone GET stream never opened")
			}

			if _, err := tokenMgr.LogoutWithConfig(ctx, endpoint, *cfg.OAuth); err != nil {
				t.Fatalf("LogoutWithConfig: %v", err)
			}
			failReplacement.Store(true)

			if _, err := managerDirectToolCall(ctx, t, reg, "teardown__echo"); err == nil {
				t.Fatal("tool call after logout succeeded, want failure")
			}
			select {
			case <-streamClosed:
			case <-time.After(2 * time.Second):
				t.Fatal("old standalone GET stream was not canceled after failed auth-driven replacement")
			}
			c := &mgr.conns[0]
			c.mu.Lock()
			sess := c.session
			obs := c.authObserver
			cancel := c.lifeCancel
			c.mu.Unlock()
			if sess != nil || obs != nil || cancel != nil {
				t.Fatalf("old session state survived failed replacement: session=%v observer=%v lifeCancel=%v", sess, obs, cancel)
			}
		})
	}
}

func TestManager_FailedReplacementHonorsBackoff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("failed fingerprint replacement backs off across prepareCallSession and RetryFailed", func(t *testing.T) {
		t.Parallel()
		const (
			token1 = "backoff-token-1"
			token2 = "backoff-token-2"
			token3 = "backoff-token-3"
		)
		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})
		var serverDown atomic.Bool
		var initCount atomic.Int32
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("bo", "ok", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if readManagerJSONRPCMethod(r) == "initialize" {
					initCount.Add(1)
				}
				if serverDown.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if r.Header.Get("Authorization") == "" {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, token1, "refresh-1"))

		var clockMu sync.Mutex
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}

		cfg := mcpconfig.ServerConfig{
			Name:  "bo",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{cfg}, nil, clock, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("newManagerWithClock outcomes = %+v", outcomes)
		}
		defer mgr.Close()
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v", regOutcomes)
		}

		// Change credentials (FP1 -> FP2) while server is down.
		rec2 := managerTokenRecord(oauth.srv.URL, endpoint, token2, "refresh-2")
		rec2.SignInGeneration = 2
		saveManagerAuthToken(t, store, rec2)
		serverDown.Store(true)
		initBefore := initCount.Load()

		// First call triggers replacement once and fails.
		if _, err := managerDirectToolCall(ctx, t, reg, "bo__echo"); err == nil {
			t.Fatal("first replacement call while server down succeeded")
		}
		afterFirst := initCount.Load()
		if afterFirst <= initBefore {
			t.Fatalf("first replacement did not dial (initBefore=%d afterFirst=%d)", initBefore, afterFirst)
		}

		// Immediate second call and RetryFailed within backoff window must NOT redial.
		if _, err := managerDirectToolCall(ctx, t, reg, "bo__echo"); err == nil {
			t.Fatal("second call within backoff succeeded")
		}
		if got := initCount.Load(); got != afterFirst {
			t.Fatalf("second call within backoff redialed: initCount=%d, want %d", got, afterFirst)
		}
		mgr.RetryFailed(ctx, reg)
		if got := initCount.Load(); got != afterFirst {
			t.Fatalf("RetryFailed within backoff redialed: initCount=%d, want %d", got, afterFirst)
		}

		// Another credential change (FP2 -> FP3) bypasses backoff once; bring server back up.
		serverDown.Store(false)
		rec3 := managerTokenRecord(oauth.srv.URL, endpoint, token3, "refresh-3")
		rec3.SignInGeneration = 3
		saveManagerAuthToken(t, store, rec3)
		if out, err := managerDirectToolCall(ctx, t, reg, "bo__echo"); err != nil || out != "ok" {
			t.Fatalf("call after new credential change = (%q, %v), want (ok, nil)", out, err)
		}
	})

	t.Run("failed latched replacement honors backoff until window elapses", func(t *testing.T) {
		t.Parallel()
		const token1 = "latched-bo-token-1"
		oauth := newManagerOAuthServer(t)
		var serverDown atomic.Bool
		var initCount atomic.Int32
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("lbo", "ok", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if readManagerJSONRPCMethod(r) == "initialize" {
					initCount.Add(1)
				}
				if serverDown.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				if r.Header.Get("Authorization") != "Bearer "+token1 {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, srv)
		saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, token1, "refresh-1"))

		var clockMu sync.Mutex
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}

		cfg := mcpconfig.ServerConfig{
			Name:  "lbo",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{cfg}, nil, clock, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("newManagerWithClock outcomes = %+v", outcomes)
		}
		defer mgr.Close()
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v", regOutcomes)
		}

		// Mark connection latched with needsReplacement (as after SSE/GET 403) while server is down.
		c := &mgr.conns[0]
		c.mu.Lock()
		c.latched = true
		c.needsReplacement = true
		c.mu.Unlock()
		serverDown.Store(true)
		initBefore := initCount.Load()

		if _, err := managerDirectToolCall(ctx, t, reg, "lbo__echo"); err == nil {
			t.Fatal("first latched replacement call while server down succeeded")
		}
		afterFirst := initCount.Load()
		if afterFirst <= initBefore {
			t.Fatalf("first latched replacement did not dial")
		}
		if _, err := managerDirectToolCall(ctx, t, reg, "lbo__echo"); err == nil {
			t.Fatal("second latched call within backoff succeeded")
		}
		if got := initCount.Load(); got != afterFirst {
			t.Fatalf("second latched call within backoff redialed: initCount=%d, want %d", got, afterFirst)
		}

		// Advance clock past reconnectBackoff and bring server back up.
		serverDown.Store(false)
		clockMu.Lock()
		now = now.Add(reconnectBackoff + time.Second)
		clockMu.Unlock()
		if out, err := managerDirectToolCall(ctx, t, reg, "lbo__echo"); err != nil || out != "ok" {
			t.Fatalf("call after backoff elapsed = (%q, %v), want (ok, nil)", out, err)
		}
	})
}

func TestManager_AttemptReconnectRejectsStandaloneGETAuthRefusal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const (
		token1 = "reconnect-get-token-1"
		token2 = "reconnect-get-token-2"
	)
	oauth := newManagerOAuthServer(t)
	oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})
	var rejectReplacementGET atomic.Bool
	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("reget", "ok", nil), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if rejectReplacementGET.Load() && r.Method == http.MethodGet {
				w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="stream:read", resource_metadata="`+oauth.prmURL()+`"`)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if r.Header.Get("Authorization") != "Bearer "+token1 && r.Header.Get("Authorization") != "Bearer "+token2 {
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)
	store, auth := newManagerAuth(t, oauth.srv, srv)
	saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, token1, "refresh-1"))

	cfg := mcpconfig.ServerConfig{
		Name:  "reget",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes = %+v", outcomes)
	}
	defer mgr.Close()
	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools = %+v", regOutcomes)
	}

	// Trigger auth-driven replacement where POST initialize succeeds with token2
	// while standalone GET returns 403 insufficient_scope.
	rec2 := managerTokenRecord(oauth.srv.URL, endpoint, token2, "refresh-2")
	rec2.SignInGeneration = 2
	saveManagerAuthToken(t, store, rec2)
	rejectReplacementGET.Store(true)

	sess, _, _, replaceErr := mgr.conns[0].replaceSession(ctx)
	if sess != nil || replaceErr == nil {
		t.Fatalf("replaceSession returned (sess=%v, err=%v), want failure when standalone GET gets auth refusal", sess, replaceErr)
	}
	c := &mgr.conns[0]
	c.mu.Lock()
	status := c.status
	lastErr := c.lastErr
	liveSess := c.session
	c.mu.Unlock()
	if status != "needs_auth" || liveSess != nil {
		t.Fatalf("conn state after GET refusal during replacement = (status=%q, session=%v), want needs_auth with nil session", status, liveSess)
	}
	if authErr, ok := errors.AsType[*mcpauth.AuthError](lastErr); !ok || authErr.Kind != mcpauth.ErrKindInsufficientScope {
		t.Fatalf("lastErr = %v, want *mcpauth.AuthError insufficient_scope", lastErr)
	}
}

func TestManager_NilAuthFallbackBoundsStandaloneGETAndCleanup(t *testing.T) {
	// Not parallel: shrinks package-wide mcpCleanupRequestTimeout for bounded DELETE check.
	prevCleanup := mcpCleanupRequestTimeout
	mcpCleanupRequestTimeout = 150 * time.Millisecond
	t.Cleanup(func() { mcpCleanupRequestTimeout = prevCleanup })
	getReached := make(chan struct{})
	releaseGET := make(chan struct{})
	var getOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releaseGET) }) }
	t.Cleanup(unblock)

	mcpSrv := newManagerEchoServer("nilauth", "ok", nil)
	handler := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server { return mcpSrv }, &mcpsdk.StreamableHTTPOptions{JSONResponse: true})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			getOnce.Do(func() { close(getReached) })
			select {
			case <-r.Context().Done():
			case <-releaseGET:
			}
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	setupCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr, _ := NewManager(setupCtx, []mcpconfig.ServerConfig{{Name: "nilauth", Type: "http", URL: srv.URL}}, nil)
		if mgr != nil {
			mgr.Close()
		}
	}()
	select {
	case <-getReached:
	case <-time.After(5 * time.Second):
		t.Fatal("standalone GET never reached server")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		unblock()
		t.Fatal("NewManager with nil auth fallback hung past setup deadline waiting on headerless standalone GET")
	}

	// Verify nil-auth fallback also bounds DELETE cleanup via serverRequestTimeout.
	deleteStarted := make(chan struct{})
	deleteCanceled := make(chan struct{})
	releaseDelete := make(chan struct{})
	var delStartOnce, delCancelOnce, delReleaseOnce sync.Once
	unblockDel := func() { delReleaseOnce.Do(func() { close(releaseDelete) }) }
	t.Cleanup(unblockDel)
	delSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			delStartOnce.Do(func() { close(deleteStarted) })
			select {
			case <-r.Context().Done():
				delCancelOnce.Do(func() { close(deleteCanceled) })
			case <-releaseDelete:
			}
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(delSrv.Close)

	mgr, outcomes := NewManager(context.Background(), []mcpconfig.ServerConfig{{Name: "nilauth-del", Type: "http", URL: delSrv.URL}}, nil)
	if len(outcomes) != 0 {
		t.Fatalf("NewManager(nilauth-del) outcomes = %+v", outcomes)
	}
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		mgr.Close()
	}()
	select {
	case <-deleteStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("DELETE cleanup request never reached server")
	}
	select {
	case <-deleteCanceled:
	case <-time.After(2 * time.Second):
		unblockDel()
		t.Fatal("nil-auth fallback DELETE cleanup was not bounded by mcpCleanupRequestTimeout")
	}
	<-closeDone
}

func TestManager_DisableOAuthWithholdsHostToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const hostToken = "host-secret-oauth-token"
	oauth := newManagerOAuthServer(t)
	requests := &managerRequestLog{}
	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("disableoauth", "ok", nil), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.record(r, readManagerJSONRPCMethod(r))
			if r.Header.Get("Authorization") != "Bearer "+hostToken {
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)
	store, auth := newManagerAuth(t, oauth.srv, srv)
	saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, hostToken, "refresh-host"))

	// Unauthorized project entry has DisableOAuth=true: must not attach host OAuth token.
	unauthzCfg := mcpconfig.ServerConfig{
		Name:         "unauthz",
		Type:         "http",
		URL:          srv.URL,
		OAuth:        &mcpauth.Config{ClientID: managerAuthClientID},
		DisableOAuth: true,
	}
	// Use a transport trusting srv's TLS cert as static-base without OAuth.
	mgrUnauthz, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{unauthzCfg}, nil, WithMCPAuth(auth))
	if mgrUnauthz != nil {
		mgrUnauthz.Close()
	}
	if len(outcomes) != 1 || outcomes[0].Stage != "connect" {
		t.Fatalf("NewManager(DisableOAuth) outcomes = %+v, want 1 connect failure (no OAuth token sent)", outcomes)
	}
	for _, rec := range requests.snapshot() {
		if rec.Authorization != "" {
			t.Fatalf("DisableOAuth server sent Authorization %q, want empty", rec.Authorization)
		}
	}

	// Same endpoint without DisableOAuth receives the host OAuth token and connects.
	authzCfg := mcpconfig.ServerConfig{
		Name:  "authz",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
	mgrAuthz, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{authzCfg}, nil, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager(authorized) outcomes = %+v, want 0", outcomes)
	}
	mgrAuthz.Close()
	if !slices.ContainsFunc(requests.snapshot(), func(rec managerRecordedRequest) bool {
		return rec.Authorization == "Bearer "+hostToken
	}) {
		t.Fatal("authorized server never presented the host OAuth token")
	}
}

func TestManager_CloseWaitsPastCleanupTimeoutForPendingRefresh(t *testing.T) {
	// Not parallel: shrinks package-wide mcpCleanupRequestTimeout to verify
	// Manager.Close waits for RefreshDrainTimeout instead of the 5s DELETE bound.
	prevCleanup := mcpCleanupRequestTimeout
	mcpCleanupRequestTimeout = 40 * time.Millisecond
	t.Cleanup(func() { mcpCleanupRequestTimeout = prevCleanup })

	const (
		initialToken = "close-drain-initial-token"
		rotatedToken = "close-drain-rotated-token"
	)
	tokenStarted := make(chan struct{})
	releaseToken := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	unblockToken := func() { releaseOnce.Do(func() { close(releaseToken) }) }

	oauth := newManagerOAuthServer(t)
	t.Cleanup(unblockToken)
	oauth.handle("/token", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		startOnce.Do(func() { close(tokenStarted) })
		select {
		case <-releaseToken:
		case <-r.Context().Done():
			return
		}
		writeManagerJSON(w, http.StatusOK, map[string]any{
			"access_token":  rotatedToken,
			"refresh_token": "close-drain-rotated-refresh",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	})

	var expireInitial atomic.Bool
	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("drain", "ok", nil), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHdr := r.Header.Get("Authorization")
			if authHdr == "Bearer "+rotatedToken {
				next.ServeHTTP(w, r)
				return
			}
			if !expireInitial.Load() && authHdr == "Bearer "+initialToken {
				next.ServeHTTP(w, r)
				return
			}
			managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
		})
	})
	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)

	store, auth := newManagerAuth(t, oauth.srv, srv)
	auth.Manager = mcpauth.NewTokenManager(store, mcpauth.ManagerOptions{
		HTTPClient:     auth.HTTPClient,
		RefreshTimeout: 2 * time.Second,
	})
	saveManagerAuthToken(t, store, managerTokenRecord(oauth.srv.URL, endpoint, initialToken, "close-drain-refresh"))

	cfg := mcpconfig.ServerConfig{
		Name:  "drain",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
	mgr, outcomes := NewManager(context.Background(), []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes = %+v, want 0", outcomes)
	}
	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools outcomes = %+v", regOutcomes)
	}

	// Trigger a 401 refresh and cancel the caller context once /token is dispatched
	// so the rotation continues detached on auth.pendingRefreshes.
	expireInitial.Store(true)
	callCtx, cancelCall := context.WithCancel(context.Background())
	callDone := make(chan error, 1)
	go func() {
		_, err := managerDirectToolCall(callCtx, t, reg, "drain__echo")
		callDone <- err
	}()
	select {
	case <-tokenStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("/token refresh never started")
	}
	cancelCall()

	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		mgr.Close()
	}()
	callDrained := false
	t.Cleanup(func() {
		if !callDrained {
			<-callDone
		}
	})

	// Wait past mcpCleanupRequestTimeout (40ms): Close must still be waiting on
	// the detached refresh rather than returning early and stranding refresh_pending.
	select {
	case <-closeDone:
		t.Fatal("Manager.Close returned after mcpCleanupRequestTimeout while detached refresh was still in flight")
	case <-time.After(120 * time.Millisecond):
	}

	unblockToken()
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Manager.Close did not finish after detached refresh completed")
	}
	<-callDone
	callDrained = true

	stored, found, err := store.LoadToken(oauth.srv.URL, endpoint)
	if err != nil || !found {
		t.Fatalf("LoadToken after Close = (%+v, found=%v, err=%v)", stored, found, err)
	}
	if stored.State != mcpauth.TokenStateOK || stored.AccessToken != rotatedToken {
		t.Fatalf("stored token after Close = (%q, %q), want (%q, %q)", stored.State, stored.AccessToken, mcpauth.TokenStateOK, rotatedToken)
	}
}

func TestManager_BackgroundAuthRefusalNotOverwrittenByMarkDegradedOrRecordError(t *testing.T) {
	t.Parallel()

	t.Run("needs_auth background refusal survives markDegraded and recordError", func(t *testing.T) {
		t.Parallel()
		refusal := &mcpauth.AuthError{
			Kind:     mcpauth.ErrKindNeedsAuth,
			Issuer:   "https://issuer.example.test",
			Resource: "https://mcp.example.test/mcp",
			Message:  "background stream unauthorized",
		}
		observer := &authRefusalObserver{}
		sess := &mcpsdk.ClientSession{}
		c := &conn{
			name:         "alpha",
			status:       "connected",
			session:      sess,
			authObserver: observer,
			now:          time.Now,
		}
		c.recordBackgroundAuthRefusal(observer, authRefusal{err: refusal})

		c.markDegraded(sess, mcpsdk.ErrConnectionClosed)
		c.recordError(sess, mcpsdk.ErrConnectionClosed)

		c.mu.Lock()
		gotStatus := c.status
		gotAuthErr := c.authErr
		gotLastErr := c.lastErr
		c.mu.Unlock()
		if gotStatus != "needs_auth" {
			t.Fatalf("status = %q after markDegraded/recordError, want needs_auth", gotStatus)
		}
		if gotAuthErr != refusal {
			t.Fatalf("authErr = %v, want %v", gotAuthErr, refusal)
		}
		if !errors.Is(gotLastErr, refusal) {
			t.Fatalf("lastErr = %v, want %v", gotLastErr, refusal)
		}
	})

	t.Run("insufficient_scope background refusal survives markDegraded and recordError", func(t *testing.T) {
		t.Parallel()
		refusal := &mcpauth.AuthError{
			Kind:     mcpauth.ErrKindInsufficientScope,
			Issuer:   "https://issuer.example.test",
			Resource: "https://mcp.example.test/mcp",
			Scopes:   []string{"files:write"},
			Message:  "additional scopes required",
		}
		observer := &authRefusalObserver{}
		sess := &mcpsdk.ClientSession{}
		c := &conn{
			name:         "alpha",
			status:       "connected",
			session:      sess,
			authObserver: observer,
			now:          time.Now,
		}
		c.recordBackgroundAuthRefusal(observer, authRefusal{err: refusal})

		c.markDegraded(sess, mcpsdk.ErrConnectionClosed)
		c.recordError(sess, mcpsdk.ErrConnectionClosed)

		if got := c.latchedAuthError(); !errors.Is(got, refusal) {
			t.Fatalf("latchedAuthError() = %v after markDegraded/recordError, want %v", got, refusal)
		}
		c.mu.Lock()
		gotStatus := c.status
		c.mu.Unlock()
		if gotStatus == "degraded" {
			t.Fatalf("status was overwritten to %q during latched insufficient_scope refusal", gotStatus)
		}
	})

	t.Run("concurrent background refusal and CallTool failure race never demotes to degraded", func(t *testing.T) {
		t.Parallel()
		for range 50 {
			refusal := &mcpauth.AuthError{
				Kind:     mcpauth.ErrKindNeedsAuth,
				Issuer:   "https://issuer.example.test",
				Resource: "https://mcp.example.test/mcp",
				Message:  "background stream unauthorized",
			}
			observer := &authRefusalObserver{}
			sess := &mcpsdk.ClientSession{}
			c := &conn{
				name:         "race",
				status:       "connected",
				session:      sess,
				authObserver: observer,
				now:          time.Now,
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() {
				<-start
				c.recordBackgroundAuthRefusal(observer, authRefusal{err: refusal})
			})
			wg.Go(func() {
				<-start
				_, _ = c.markDegraded(sess, mcpsdk.ErrConnectionClosed)
				_ = c.recordError(sess, mcpsdk.ErrConnectionClosed)
			})
			close(start)
			wg.Wait()

			// Regardless of goroutine scheduling order, once recordBackgroundAuthRefusal
			// runs it must win (needs_auth + typed refusal), never leaving degraded.
			c.mu.Lock()
			gotStatus := c.status
			gotLastErr := c.lastErr
			gotAuthErr := c.authErr
			c.mu.Unlock()
			if gotStatus != "needs_auth" || gotAuthErr != refusal || !errors.Is(gotLastErr, refusal) {
				t.Fatalf("post-race state = (status=%q, authErr=%v, lastErr=%v), want (needs_auth, %v, %v)", gotStatus, gotAuthErr, gotLastErr, refusal, refusal)
			}
		}
	})
}

func TestManager_ConcurrentInFlightCallsAcrossAccountSwitch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const (
		tokenA = "concurrent-account-a-token"
		tokenB = "concurrent-account-b-token"
	)
	oauth := newManagerOAuthServer(t)
	var switched atomic.Bool
	var (
		mu            sync.Mutex
		sessionA      string
		crossTokenHit bool
	)
	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("acct", "ok", nil), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHdr := r.Header.Get("Authorization")
			sid := r.Header.Get("Mcp-Session-Id")
			mu.Lock()
			if sessionA == "" && sid != "" && authHdr == "Bearer "+tokenA {
				sessionA = sid
			}
			if sessionA != "" && sid == sessionA && authHdr == "Bearer "+tokenB {
				crossTokenHit = true
			}
			mu.Unlock()

			if switched.Load() {
				if authHdr != "Bearer "+tokenB {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			if authHdr != "Bearer "+tokenA {
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)

	store, auth := newManagerAuth(t, oauth.srv, srv)
	recA := managerTokenRecord(oauth.srv.URL, endpoint, tokenA, "refresh-a")
	recA.SignInID = "signin-concurrent-a"
	recA.SignInGeneration = 1
	saveManagerAuthToken(t, store, recA)

	cfg := mcpconfig.ServerConfig{
		Name:  "acct",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes = %+v", outcomes)
	}
	t.Cleanup(mgr.Close)
	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools outcomes = %+v", regOutcomes)
	}
	if _, err := managerDirectToolCall(ctx, t, reg, "acct__echo"); err != nil {
		t.Fatalf("warm-up call as Account A: %v", err)
	}

	// Switch store from Account A to Account B and fire concurrent calls.
	recB := managerTokenRecord(oauth.srv.URL, endpoint, tokenB, "refresh-b")
	recB.SignInID = "signin-concurrent-b"
	recB.SignInGeneration = 2
	saveManagerAuthToken(t, store, recB)
	switched.Store(true)

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, _ = managerDirectToolCall(ctx, t, reg, "acct__echo")
		})
	}
	wg.Wait()

	mu.Lock()
	leaked := crossTokenHit
	mu.Unlock()
	if leaked {
		t.Fatal("Account B token was sent on Account A's MCP session during concurrent account switch")
	}

	// Manager must NOT be wedged in cached needs_auth: a follow-up call must
	// succeed on a replacement session using Account B.
	if _, err := managerDirectToolCall(ctx, t, reg, "acct__echo"); err != nil {
		t.Fatalf("follow-up call after account switch failed (manager wedged): %v", err)
	}
	if status := mgr.Servers()[0].Status; status != "connected" {
		t.Fatalf("server status after account switch = %q, want connected", status)
	}
}

func TestManager_CrossIssuerSignInDuringInFlightRecovers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const (
		tokenA = "cross-issuer-token-a"
		tokenB = "cross-issuer-token-b"
	)
	issuerA := newManagerOAuthServer(t)
	issuerA.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})
	issuerB := newManagerOAuthServer(t)

	callHeld := make(chan struct{})
	releaseCall := make(chan struct{})
	var heldOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releaseCall) }) }
	t.Cleanup(unblock)

	var (
		holdCall   atomic.Bool
		switchedTo atomic.Bool
		endpoint   string
	)
	holdCall.Store(true)

	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("multi", "ok", nil), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method := readManagerJSONRPCMethod(r)
			if r.URL.Path == "/prm" {
				writeManagerJSON(w, http.StatusOK, map[string]any{
					"resource":              endpoint,
					"authorization_servers": []string{issuerB.srv.URL, issuerA.srv.URL},
					"scopes_supported":      []string{"files:read"},
				})
				return
			}
			authHdr := r.Header.Get("Authorization")
			if switchedTo.Load() {
				if authHdr != "Bearer "+tokenB {
					managerAuthChallenge(w, http.StatusUnauthorized, endpoint+"/prm", "files:read")
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			if authHdr != "Bearer "+tokenA {
				managerAuthChallenge(w, http.StatusUnauthorized, endpoint+"/prm", "files:read")
				return
			}
			if r.Method == http.MethodPost && method == "tools/call" && holdCall.CompareAndSwap(true, false) {
				heldOnce.Do(func() { close(callHeld) })
				<-releaseCall
				managerAuthChallenge(w, http.StatusUnauthorized, endpoint+"/prm", "files:read")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	endpoint = managerCanonicalEndpoint(t, srv.URL)
	issuerA.serveMetadata(endpoint)
	issuerB.serveMetadata(endpoint)

	store, auth := newManagerAuth(t, issuerA.srv, issuerB.srv, srv)
	recA := managerTokenRecord(issuerA.srv.URL, endpoint, tokenA, "refresh-a")
	recA.SignInID = "signin-multi-a"
	recA.SignInGeneration = 1
	saveManagerAuthToken(t, store, recA)

	cfg := mcpconfig.ServerConfig{
		Name:  "multi",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes = %+v", outcomes)
	}
	t.Cleanup(mgr.Close)
	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools outcomes = %+v", regOutcomes)
	}

	firstErrCh := make(chan error, 1)
	go func() {
		_, err := managerDirectToolCall(ctx, t, reg, "multi__echo")
		firstErrCh <- err
	}()
	select {
	case <-callHeld:
	case <-time.After(5 * time.Second):
		t.Fatal("first call never reached server")
	}

	// Cross-issuer sign-in while Issuer A's call is in flight; server now expects Issuer B.
	recB := managerTokenRecord(issuerB.srv.URL, endpoint, tokenB, "refresh-b")
	recB.SignInID = "signin-multi-b"
	recB.SignInGeneration = 2
	saveManagerAuthToken(t, store, recB)
	switchedTo.Store(true)
	unblock()

	firstErr := <-firstErrCh
	if authErr, ok := errors.AsType[*mcpauth.AuthError](firstErr); !ok || !authErr.Kind.NeedsUserAuth() {
		t.Fatalf("first call error = %v, want needs-user-auth *mcpauth.AuthError", firstErr)
	}

	// Recovery must NOT be wedged: RetryFailed and follow-up calls must replace
	// the old Issuer A session and succeed with Issuer B.
	_, retryOutcomes := mgr.RetryFailed(ctx, reg)
	if len(retryOutcomes) != 0 {
		t.Fatalf("RetryFailed after cross-issuer sign-in outcomes = %+v, want empty", retryOutcomes)
	}
	if out, err := managerDirectToolCall(ctx, t, reg, "multi__echo"); err != nil || out != "ok" {
		t.Fatalf("follow-up call after cross-issuer sign-in = (%q, %v), want (ok, nil)", out, err)
	}
	if status := mgr.Servers()[0].Status; status != "connected" {
		t.Fatalf("server status after cross-issuer recovery = %q, want connected", status)
	}
}

func TestManager_StandaloneGETConfigurationAndSetupAbortErrors(t *testing.T) {
	t.Parallel()

	t.Run("standalone GET ErrKindConfiguration surfaces typed config error", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		oauth := newManagerOAuthServer(t)
		oauth.handle("/bad-prm", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusOK, map[string]any{
				"resource":              "https://wrong-resource.example.test/mcp",
				"authorization_servers": []string{oauth.srv.URL},
			})
		})
		var getAttempts atomic.Int32
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("cfgget", "ok", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					getAttempts.Add(1)
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.srv.URL+"/bad-prm", "files:read")
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		_, auth := newManagerAuth(t, oauth.srv, srv)
		cfg := mcpconfig.ServerConfig{Name: "cfgget", Type: "http", URL: srv.URL}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if mgr != nil {
			defer mgr.Close()
		}
		if len(outcomes) != 1 || outcomes[0].Stage != "connect" {
			t.Fatalf("NewManager outcomes = %+v, want 1 connect outcome", outcomes)
		}
		authErr, ok := errors.AsType[*mcpauth.AuthError](outcomes[0].Err)
		if !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
			t.Fatalf("connect error = %v, want *mcpauth.AuthError with kind=%q", outcomes[0].Err, mcpauth.ErrKindConfiguration)
		}
		if got := mgr.Servers()[0].Status; got != "failed" {
			t.Fatalf("server status = %q, want failed", got)
		}
		if got := getAttempts.Load(); got != 1 {
			t.Fatalf("standalone GET attempts = %d, want 1", got)
		}
	})

	t.Run("standalone GET setup cancellation surfaces context.Canceled", func(t *testing.T) {
		t.Parallel()
		getReached := make(chan struct{})
		releaseGet := make(chan struct{})
		var reachedOnce, releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(releaseGet) }) }
		t.Cleanup(unblock)

		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("cancelget", "ok", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					reachedOnce.Do(func() { close(getReached) })
					select {
					case <-r.Context().Done():
					case <-releaseGet:
					}
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		_, auth := newManagerAuth(t, srv)
		cfg := mcpconfig.ServerConfig{Name: "cancelget", Type: "http", URL: srv.URL}

		setupCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		type managerResult struct {
			mgr      *Manager
			outcomes []ServerOutcome
		}
		resCh := make(chan managerResult, 1)
		go func() {
			mgr, outcomes := NewManager(setupCtx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
			resCh <- managerResult{mgr: mgr, outcomes: outcomes}
		}()
		select {
		case <-getReached:
		case <-time.After(5 * time.Second):
			t.Fatal("standalone GET never reached server")
		}
		cancel()

		res := <-resCh
		if res.mgr != nil {
			defer res.mgr.Close()
		}
		if len(res.outcomes) != 1 {
			t.Fatalf("outcomes = %+v, want 1 connect failure", res.outcomes)
		}
		if !errors.Is(res.outcomes[0].Err, context.Canceled) {
			t.Fatalf("setup cancel error = %v, want context.Canceled", res.outcomes[0].Err)
		}
	})

	t.Run("standalone GET setup deadline surfaces context.DeadlineExceeded", func(t *testing.T) {
		t.Parallel()
		getReached := make(chan struct{})
		releaseGet := make(chan struct{})
		var reachedOnce, releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(releaseGet) }) }
		t.Cleanup(unblock)

		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("dlget", "ok", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					reachedOnce.Do(func() { close(getReached) })
					select {
					case <-r.Context().Done():
					case <-releaseGet:
					}
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		_, auth := newManagerAuth(t, srv)
		cfg := mcpconfig.ServerConfig{Name: "dlget", Type: "http", URL: srv.URL}

		setupCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		mgr, outcomes := NewManager(setupCtx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if mgr != nil {
			defer mgr.Close()
		}
		select {
		case <-getReached:
		default:
			t.Fatal("standalone GET never reached server before setup deadline")
		}
		if len(outcomes) != 1 {
			t.Fatalf("outcomes = %+v, want 1 connect failure", outcomes)
		}
		if !errors.Is(outcomes[0].Err, context.DeadlineExceeded) {
			t.Fatalf("setup deadline error = %v, want context.DeadlineExceeded", outcomes[0].Err)
		}
	})

	t.Run("background standalone GET ErrKindConfiguration on live session preserves typed error", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		oauth := newManagerOAuthServer(t)
		oauth.handle("/bad-prm", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusOK, map[string]any{
				"resource":              "https://wrong-resource.example.test/mcp",
				"authorization_servers": []string{oauth.srv.URL},
			})
		})
		var getAttempts atomic.Int32
		secondGetServed := make(chan struct{})
		var secondOnce sync.Once
		firstGetRelease := make(chan struct{})
		var releaseFirstOnce sync.Once
		releaseFirstGet := func() { releaseFirstOnce.Do(func() { close(firstGetRelease) }) }
		t.Cleanup(releaseFirstGet)
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("bgcfg", "ok", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					if getAttempts.Add(1) == 1 {
						w.Header().Set("Content-Type", "text/event-stream")
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, "retry: 1\n\n")
						if flusher, ok := w.(http.Flusher); ok {
							flusher.Flush()
						}
						select {
						case <-r.Context().Done():
						case <-firstGetRelease:
						}
						return
					}
					secondOnce.Do(func() { close(secondGetServed) })
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.srv.URL+"/bad-prm", "files:read")
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		_, auth := newManagerAuth(t, oauth.srv, srv)
		cfg := mcpconfig.ServerConfig{Name: "bgcfg", Type: "http", URL: srv.URL}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v, want empty", outcomes)
		}
		defer mgr.Close()
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools outcomes = %+v", regOutcomes)
		}
		releaseFirstGet()
		select {
		case <-secondGetServed:
		case <-time.After(5 * time.Second):
			t.Fatal("background standalone GET reconnect never reached server")
		}
		testwait.Until(t, "background standalone GET config error recorded", func() bool {
			mgr.conns[0].mu.Lock()
			defer mgr.conns[0].mu.Unlock()
			authErr, ok := errors.AsType[*mcpauth.AuthError](mgr.conns[0].lastErr)
			return ok && authErr.Kind == mcpauth.ErrKindConfiguration
		})
		if got := mgr.Servers()[0].Status; got != "degraded" {
			t.Fatalf("server status after background config error = %q, want degraded", got)
		}
		_, callErr := managerDirectToolCall(ctx, t, reg, "bgcfg__echo")
		authErr, ok := errors.AsType[*mcpauth.AuthError](callErr)
		if !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
			t.Fatalf("follow-up tool call error = %v, want *mcpauth.AuthError with kind=%q", callErr, mcpauth.ErrKindConfiguration)
		}
	})
}

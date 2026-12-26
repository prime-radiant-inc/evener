package mcp

import (
	"bytes"
	"context"
	"encoding/json"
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

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/internal/testwait"
)

func readBodyAndRestore(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, err
}

func requireUnwritableDirEnforced(t *testing.T) {
	t.Helper()
	probeDir := filepath.Join(t.TempDir(), "probe")
	if err := os.MkdirAll(probeDir, 0o700); err != nil {
		t.Fatalf("MkdirAll probe: %v", err)
	}
	if err := os.Chmod(probeDir, 0o500); err != nil {
		t.Fatalf("Chmod probe: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(probeDir, 0o700) })
	probeFile := filepath.Join(probeDir, "check")
	f, err := os.OpenFile(probeFile, os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_ = f.Close()
		_ = os.Remove(probeFile)
		t.Skipf("host allows writes into mode-0500 dir (euid=%d)", os.Geteuid())
	}
}

func collectAllAuthErrors(err error) []*mcpauth.AuthError {
	var out []*mcpauth.AuthError
	seen := make(map[*mcpauth.AuthError]bool)
	var walk func(error)
	walk = func(e error) {
		if e == nil {
			return
		}
		if authErr, ok := e.(*mcpauth.AuthError); ok { //nolint:errorlint // intentionally inspects each direct node while walking the unwrap tree
			if seen[authErr] {
				return
			}
			seen[authErr] = true
			out = append(out, authErr)
			walk(authErr.Err)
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
	return out
}

func TestManager_ConcurrentFlightUnaffectedByOneCallerCancellation(t *testing.T) {
	t.Parallel()

	t.Run("canceling initiating caller does not abort shared replacement flight for coalesced live caller", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const (
			token1 = "shared-flight-token-1"
			token2 = "shared-flight-token-2"
		)
		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})
		var activeToken atomic.Value
		activeToken.Store(token1)
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("sharedflight", "ok", nil), func(next http.Handler) http.Handler {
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
		rec1.SignInID = "signin-sf-1"
		rec1.SignInGeneration = 1
		saveManagerAuthToken(t, store, rec1)

		cfg := mcpconfig.ServerConfig{
			Name:  "sharedflight",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}

		dial, dialCount, replacement := managerReplacementDial(t, cfg, auth)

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

		// Trigger needs_auth, then sign in with token2 so next calls trigger replacement.
		activeToken.Store(token2)
		if _, err := managerDirectToolCall(ctx, t, reg, "sharedflight__echo"); err == nil {
			t.Fatal("expected auth refusal after server revoked token1")
		}
		rec2 := managerTokenRecord(oauth.srv.URL, endpoint, token2, "refresh-2")
		rec2.SignInID = "signin-sf-2"
		rec2.SignInGeneration = 2
		saveManagerAuthToken(t, store, rec2)

		caller2Waiting := make(chan struct{})
		var waitOnce sync.Once
		mgr.conns[0].mu.Lock()
		mgr.conns[0].onWaitReplacement = func() {
			waitOnce.Do(func() { close(caller2Waiting) })
		}
		mgr.conns[0].mu.Unlock()

		// Caller 1 starts the replacement dial with a cancellable context.
		ctx1, cancel1 := context.WithCancel(ctx)
		defer cancel1()
		err1Ch := make(chan error, 1)
		go func() {
			_, err := managerDirectToolCall(ctx1, t, reg, "sharedflight__echo")
			err1Ch <- err
		}()
		replacement.wait(t)

		// Caller 2 joins the shared flight with a healthy live context.
		type call2Outcome struct {
			out string
			err error
		}
		res2Ch := make(chan call2Outcome, 1)
		go func() {
			out, err := managerDirectToolCall(ctx, t, reg, "sharedflight__echo")
			res2Ch <- call2Outcome{out: out, err: err}
		}()
		select {
		case <-caller2Waiting:
		case <-time.After(5 * time.Second):
			t.Fatal("caller 2 never coalesced onto shared replacement flight")
		}

		// Cancel caller 1 while the dial is in flight.
		cancel1()
		select {
		case err1 := <-err1Ch:
			if !errors.Is(err1, context.Canceled) {
				t.Fatalf("caller 1 err = %v, want context.Canceled", err1)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("caller 1 did not unwind promptly after its context was canceled")
		}

		// Release the single shared dial; caller 2 must succeed without a second dial or spurious cancellation.
		replacement.releaseHold()
		select {
		case res2 := <-res2Ch:
			if res2.err != nil || res2.out != "ok" {
				t.Fatalf("coalesced live caller 2 = (%q, %v), want (ok, nil)", res2.out, res2.err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("caller 2 did not finish after dial released")
		}
		if got := dialCount.Load(); got != 2 {
			t.Fatalf("dialCount = %d, want 2 (one initial + one shared replacement)", got)
		}
		if servers := mgr.Servers(); len(servers) != 1 || servers[0].Status != "connected" {
			t.Fatalf("Servers() = %+v, want connected", servers)
		}
	})

	t.Run("canceling all coalesced callers aborts dial without stamping backoff", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const (
			token1 = "all-cancel-token-1"
			token2 = "all-cancel-token-2"
		)
		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})
		var activeToken atomic.Value
		activeToken.Store(token1)
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("allcancel", "ok", nil), func(next http.Handler) http.Handler {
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
		rec1.SignInID = "signin-ac-1"
		rec1.SignInGeneration = 1
		saveManagerAuthToken(t, store, rec1)

		cfg := mcpconfig.ServerConfig{
			Name:  "allcancel",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		var dialCount atomic.Int32
		dialEntered := make(chan struct{})
		var enterOnce sync.Once
		dial := func(dialCtx context.Context) (mcpsdk.Transport, error) {
			if dialCount.Add(1) == 2 {
				enterOnce.Do(func() { close(dialEntered) })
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
		activeToken.Store(token2)
		if _, err := managerDirectToolCall(ctx, t, reg, "allcancel__echo"); err == nil {
			t.Fatal("expected auth refusal")
		}
		rec2 := managerTokenRecord(oauth.srv.URL, endpoint, token2, "refresh-2")
		rec2.SignInID = "signin-ac-2"
		rec2.SignInGeneration = 2
		saveManagerAuthToken(t, store, rec2)

		caller2Waiting := make(chan struct{})
		var waitOnce sync.Once
		mgr.conns[0].mu.Lock()
		mgr.conns[0].onWaitReplacement = func() {
			waitOnce.Do(func() { close(caller2Waiting) })
		}
		mgr.conns[0].mu.Unlock()

		ctx1, cancel1 := context.WithCancel(ctx)
		ctx2, cancel2 := context.WithCancel(ctx)
		defer cancel1()
		defer cancel2()
		err1Ch := make(chan error, 1)
		err2Ch := make(chan error, 1)
		go func() {
			_, err := managerDirectToolCall(ctx1, t, reg, "allcancel__echo")
			err1Ch <- err
		}()
		<-dialEntered
		go func() {
			_, err := managerDirectToolCall(ctx2, t, reg, "allcancel__echo")
			err2Ch <- err
		}()
		<-caller2Waiting

		cancel1()
		if err1 := <-err1Ch; !errors.Is(err1, context.Canceled) {
			t.Fatalf("caller 1 err = %v, want context.Canceled", err1)
		}
		cancel2()
		if err2 := <-err2Ch; !errors.Is(err2, context.Canceled) {
			t.Fatalf("caller 2 err = %v, want context.Canceled", err2)
		}

		// No backoff stamped: immediate live call recovers on dial #3.
		out, err := managerDirectToolCall(ctx, t, reg, "allcancel__echo")
		if err != nil || out != "ok" {
			t.Fatalf("immediate live call after both callers canceled = (%q, %v), want (ok, nil)", out, err)
		}
		if got := dialCount.Load(); got != 3 {
			t.Fatalf("dialCount = %d, want 3", got)
		}
	})
}

func TestManager_WarmHTTPConfigErrorLatchesAndRecoversAfterPermissionRepair(t *testing.T) {
	t.Parallel()

	type warmFixture struct {
		mgr        *Manager
		reg        *tool.Registry
		tokenPath  string
		inits      *atomic.Int32
		chmodOnFP  *atomic.Bool
		clockNow   *time.Time
		clockMu    *sync.Mutex
		toolName   string
		wantOutput string
	}

	setup := func(t *testing.T, name string) warmFixture {
		t.Helper()
		ctx := context.Background()
		const token = "warm-cfg-token-1"
		oauth := newManagerOAuthServer(t)
		var inits atomic.Int32
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer(name, "ok", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+token {
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				if readManagerJSONRPCMethod(r) == "initialize" {
					inits.Add(1)
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)

		storeRoot := t.TempDir()
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		tlsClient := newManagerTestTLSClient(t, oauth.srv, srv)
		auth := mcpauth.NewAuthenticator(store, tlsClient)
		rec := managerTokenRecord(oauth.srv.URL, endpoint, token, "refresh-1")
		rec.SignInID = "signin-" + name
		rec.SignInGeneration = 1
		saveManagerAuthToken(t, store, rec)
		tokenPath := filepath.Join(storeRoot, "tokens", mcpauth.EndpointKey(endpoint), mcpauth.CredentialKey(oauth.srv.URL, endpoint)+".json")
		t.Cleanup(func() { _ = os.Chmod(tokenPath, 0o600) })

		cfg := mcpconfig.ServerConfig{
			Name:  name,
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v, want empty", outcomes)
		}
		t.Cleanup(mgr.Close)
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools outcomes = %+v, want empty", regOutcomes)
		}

		var clockMu sync.Mutex
		clockNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		mgr.conns[0].mu.Lock()
		mgr.conns[0].now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return clockNow
		}
		origFP := mgr.conns[0].fingerprint
		var chmodOnFP atomic.Bool
		mgr.conns[0].fingerprint = func() string {
			fp := origFP()
			if chmodOnFP.CompareAndSwap(true, false) {
				_ = os.Chmod(tokenPath, 0o644)
			}
			return fp
		}
		mgr.conns[0].mu.Unlock()

		out, err := managerDirectToolCall(ctx, t, reg, name+"__echo")
		if err != nil || out != "ok" {
			t.Fatalf("warm tool call = (%q, %v), want (ok, nil)", out, err)
		}
		return warmFixture{
			mgr:        mgr,
			reg:        reg,
			tokenPath:  tokenPath,
			inits:      &inits,
			chmodOnFP:  &chmodOnFP,
			clockNow:   &clockNow,
			clockMu:    &clockMu,
			toolName:   name + "__echo",
			wantOutput: "ok",
		}
	}

	t.Run("recordCallAuthError latches ErrKindConfiguration so repairing same file replaces wedged session", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fx := setup(t, "warmcfg")
		initsBefore := fx.inits.Load()

		fx.chmodOnFP.Store(true)
		_, callErr := managerDirectToolCall(ctx, t, fx.reg, fx.toolName)
		authErr, ok := errors.AsType[*mcpauth.AuthError](callErr)
		if !ok || authErr.Kind != mcpauth.ErrKindConfiguration {
			t.Fatalf("call error after loose token file = %v, want *mcpauth.AuthError(configuration)", callErr)
		}
		if got := fx.mgr.Servers()[0].Status; got != "degraded" {
			t.Fatalf("server status after ErrKindConfiguration = %q, want degraded", got)
		}
		fx.mgr.conns[0].mu.Lock()
		latched, needsRep, obs := fx.mgr.conns[0].latched, fx.mgr.conns[0].needsReplacement, fx.mgr.conns[0].authObserver
		fx.mgr.conns[0].mu.Unlock()
		if !latched || !needsRep || obs != nil {
			t.Fatalf("conn state = (latched=%v, needsReplacement=%v, authObserver=%v), want (true, true, nil)", latched, needsRep, obs)
		}

		if err := os.Chmod(fx.tokenPath, 0o600); err != nil {
			t.Fatalf("restore tokenPath mode: %v", err)
		}
		out, err := managerDirectToolCall(ctx, t, fx.reg, fx.toolName)
		if err != nil || out != fx.wantOutput {
			t.Fatalf("call after permission repair = (%q, %v), want (%q, nil)", out, err, fx.wantOutput)
		}
		if got := fx.inits.Load(); got <= initsBefore {
			t.Fatalf("initialize count = %d, want > %d (wedged session must be replaced)", got, initsBefore)
		}
		if got := fx.mgr.Servers()[0].Status; got != "connected" {
			t.Fatalf("server status after recovery = %q, want connected", got)
		}
	})

	t.Run("failed replacement while loose still bypasses backoff once permissions restore same fingerprint", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fx := setup(t, "warmcfgfail")
		initsBefore := fx.inits.Load()

		fx.chmodOnFP.Store(true)
		if _, err := managerDirectToolCall(ctx, t, fx.reg, fx.toolName); err == nil {
			t.Fatal("call with loose token file unexpectedly succeeded")
		}
		// Replacement attempt while token file is still loose fails and stamps backoff.
		if _, err := managerDirectToolCall(ctx, t, fx.reg, fx.toolName); err == nil {
			t.Fatal("replacement call while still loose unexpectedly succeeded")
		}
		// Repair permissions back to 0600 (exact original content/fingerprint) without advancing clock past backoff.
		if err := os.Chmod(fx.tokenPath, 0o600); err != nil {
			t.Fatalf("restore tokenPath mode: %v", err)
		}
		out, err := managerDirectToolCall(ctx, t, fx.reg, fx.toolName)
		if err != nil || out != fx.wantOutput {
			t.Fatalf("call after permission repair within backoff = (%q, %v), want (%q, nil)", out, err, fx.wantOutput)
		}
		if got := fx.inits.Load(); got <= initsBefore {
			t.Fatalf("initialize count = %d, want > %d", got, initsBefore)
		}
		if got := fx.mgr.Servers()[0].Status; got != "connected" {
			t.Fatalf("server status after recovery = %q, want connected", got)
		}
	})

	t.Run("RetryFailed replaces wedged session after ErrKindConfiguration and permission repair", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fx := setup(t, "warmcfgretry")
		initsBefore := fx.inits.Load()

		fx.chmodOnFP.Store(true)
		if _, err := managerDirectToolCall(ctx, t, fx.reg, fx.toolName); err == nil {
			t.Fatal("call with loose token file unexpectedly succeeded")
		}
		if err := os.Chmod(fx.tokenPath, 0o600); err != nil {
			t.Fatalf("restore tokenPath mode: %v", err)
		}
		_, outcomes := fx.mgr.RetryFailed(ctx, fx.reg)
		if len(outcomes) != 0 {
			t.Fatalf("RetryFailed outcomes = %+v, want empty", outcomes)
		}
		if got := fx.inits.Load(); got <= initsBefore {
			t.Fatalf("initialize count after RetryFailed = %d, want > %d", got, initsBefore)
		}
		if got := fx.mgr.Servers()[0].Status; got != "connected" {
			t.Fatalf("server status after RetryFailed = %q, want connected", got)
		}
		out, err := managerDirectToolCall(ctx, t, fx.reg, fx.toolName)
		if err != nil || out != fx.wantOutput {
			t.Fatalf("call after RetryFailed = (%q, %v), want (%q, nil)", out, err, fx.wantOutput)
		}
	})
}

func TestManager_DispatchedRefreshTimeoutDoesNotSpuriouslyRedialOrDemote(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const token1 = "timeout-refresh-token-1"

	oauth := newManagerOAuthServer(t)
	oauth.handle("/token", func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	})
	var rejectToken atomic.Bool
	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("reauthtimeout", "ok", nil), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if rejectToken.Load() || r.Header.Get("Authorization") != "Bearer "+token1 {
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)
	store, auth := newManagerAuth(t, oauth.srv, srv)
	auth.Manager = mcpauth.NewTokenManager(store, mcpauth.ManagerOptions{
		HTTPClient:     auth.HTTPClient,
		RefreshTimeout: 50 * time.Millisecond,
	})
	t.Cleanup(func() { _ = auth.WaitPendingRefreshes(context.Background()) })
	rec := managerTokenRecord(oauth.srv.URL, endpoint, token1, "refresh-1")
	rec.SignInID = "signin-timeout-1"
	rec.SignInGeneration = 1
	saveManagerAuthToken(t, store, rec)

	cfg := mcpconfig.ServerConfig{
		Name:  "reauthtimeout",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}

	var dialCount atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		if dialCount.Add(1) > 1 {
			return nil, errors.New("spurious replacement redial attempted")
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
	if out, err := managerDirectToolCall(ctx, t, reg, "reauthtimeout__echo"); err != nil || out != "ok" {
		t.Fatalf("initial CallTool = (%q, %v), want (ok, nil)", out, err)
	}

	rejectToken.Store(true)
	_, firstErr := managerDirectToolCall(ctx, t, reg, "reauthtimeout__echo")
	firstAuthErr, ok := errors.AsType[*mcpauth.AuthError](firstErr)
	if !ok || firstAuthErr.Kind != mcpauth.ErrKindReauthRequired {
		t.Fatalf("first CallTool err = %v, want ErrKindReauthRequired", firstErr)
	}
	stored, found, loadErr := store.LoadToken(oauth.srv.URL, endpoint)
	if loadErr != nil || !found || stored.State != mcpauth.TokenStateReauthRequired {
		t.Fatalf("stored token = (%+v, found=%v, err=%v), want reauth_required", stored, found, loadErr)
	}

	// Subsequent call with unchanged credentials must return the cached
	// reauth_required error without redialing or demoting status to degraded.
	_, secondErr := managerDirectToolCall(ctx, t, reg, "reauthtimeout__echo")
	secondAuthErr, ok := errors.AsType[*mcpauth.AuthError](secondErr)
	if !ok || secondAuthErr.Kind != mcpauth.ErrKindReauthRequired {
		t.Fatalf("second CallTool err = %v, want cached ErrKindReauthRequired", secondErr)
	}
	if got := dialCount.Load(); got != 1 {
		t.Fatalf("dialCount = %d, want 1 (no spurious replacement redial)", got)
	}
	mgr.conns[0].mu.Lock()
	status := mgr.conns[0].status
	mgr.conns[0].mu.Unlock()
	if status != "needs_auth" {
		t.Fatalf("conn status = %q, want needs_auth (not demoted to degraded)", status)
	}
}

func TestManager_ReusedToken401FallbackDoesNotLockOutValidOnDiskToken(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		serverName string
		reply      string
		signInID   string
		rotate     []string
		rejectLast bool
		checkAuths bool
	}{
		{
			name:       "rotation during final reused-token 401 does not bind cached reauth to unpresented token",
			serverName: "rot",
			reply:      "ok-rot",
			signInID:   "signin-1",
			rotate:     []string{"t1-access", "t2-access", "t3-access", "t4-access", "t5-access"},
			checkAuths: true,
		},
		{
			name:       "four-token concurrent rotation without refresh leaves valid T4 usable on next manager call",
			serverName: "rot4",
			reply:      "ok-rot4",
			signInID:   "signin-4",
			rotate:     []string{"t1-access", "t2-access", "t3-access", "t4-access"},
			rejectLast: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			fixedNow := time.Date(2026, time.December, 18, 12, 0, 0, 0, time.UTC)
			futureExpiry := fixedNow.Add(time.Hour)
			acceptedToken := tc.rotate[len(tc.rotate)-1]

			oauthSrv := newManagerOAuthServer(t)
			var (
				mu            sync.Mutex
				store         *mcpauth.Store
				endpoint      string
				failToolCalls bool
				rotated       = make(map[string]bool, len(tc.rotate))
				lastRejected  bool
				seenToolAuths []string
			)

			mcpSrv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer(tc.serverName, tc.reply, nil), func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					authz := r.Header.Get("Authorization")
					body, _ := readBodyAndRestore(r)
					isToolCall := r.Method == http.MethodPost && bytes.Contains(body, []byte(`"tools/call"`))
					mu.Lock()
					shouldFail := failToolCalls
					st := store
					ep := endpoint
					mu.Unlock()

					if isToolCall {
						mu.Lock()
						seenToolAuths = append(seenToolAuths, authz)
						mu.Unlock()
						mu.Lock()
						accessToken, _ := strings.CutPrefix(authz, "Bearer ")
						rotateIdx := slices.Index(tc.rotate, accessToken)
						last := len(tc.rotate) - 1
						switch {
						case shouldFail && rotateIdx >= 0 && rotateIdx < last && !rotated[accessToken]:
							rotated[accessToken] = true
							nextAccess, nextRefresh := tc.rotate[rotateIdx+1], fmt.Sprintf("r%d-refresh", rotateIdx+2)
							mu.Unlock()
							rec := managerTokenRecord(oauthSrv.srv.URL, ep, nextAccess, nextRefresh)
							rec.SignInID = tc.signInID
							rec.Expiry = &futureExpiry
							saveManagerAuthToken(t, st, rec)
						case shouldFail && tc.rejectLast && rotateIdx == last && !lastRejected:
							lastRejected = true
							mu.Unlock()
						case shouldFail && rotateIdx == last:
							mu.Unlock()
							next.ServeHTTP(w, r)
							return
						default:
							mu.Unlock()
						}
						if shouldFail {
							managerAuthChallenge(w, http.StatusUnauthorized, oauthSrv.prmURL(), "files:read")
							return
						}
					} else if authz == "" {
						managerAuthChallenge(w, http.StatusUnauthorized, oauthSrv.prmURL(), "files:read")
						return
					}
					next.ServeHTTP(w, r)
				})
			})

			ep := managerCanonicalEndpoint(t, mcpSrv.URL)
			oauthSrv.serveMetadata(ep)
			st, auth := newManagerAuth(t, oauthSrv.srv, mcpSrv)
			auth.Now = func() time.Time { return fixedNow }
			mu.Lock()
			store = st
			endpoint = ep
			mu.Unlock()

			t1 := managerTokenRecord(oauthSrv.srv.URL, ep, "t1-access", "r1-refresh")
			t1.SignInID = tc.signInID
			t1.Expiry = &futureExpiry
			saveManagerAuthToken(t, st, t1)

			cfg := mcpconfig.ServerConfig{
				Name: tc.serverName,
				Type: "http",
				URL:  mcpSrv.URL,
				OAuth: &mcpauth.Config{
					ClientID: managerAuthClientID,
				},
			}
			mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
			if len(outcomes) != 0 {
				t.Fatalf("NewManager outcomes = %+v, want empty", outcomes)
			}
			defer mgr.Close()

			reg := tool.NewRegistry()
			if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
				t.Fatalf("RegisterTools = %+v, want empty", regOutcomes)
			}
			toolName := tc.serverName + "__echo"
			if out, err := managerDirectToolCall(ctx, t, reg, toolName); err != nil || out != tc.reply {
				t.Fatalf("warm tool call = (%q, %v), want (%q, nil)", out, err, tc.reply)
			}

			mu.Lock()
			failToolCalls = true
			seenToolAuths = nil
			mu.Unlock()

			_, err := managerDirectToolCall(ctx, t, reg, toolName)
			authErr, ok := errors.AsType[*mcpauth.AuthError](err)
			if !ok || authErr.Kind != mcpauth.ErrKindReauthRequired {
				t.Fatalf("first rotated tool call err = %v, want *mcpauth.AuthError(reauth_required)", err)
			}
			if got := oauthSrv.countPath("/token"); got != 0 {
				t.Fatalf("/token requests = %d, want 0", got)
			}
			stored, found, loadErr := st.LoadToken(oauthSrv.srv.URL, ep)
			if loadErr != nil || !found || stored.State != mcpauth.TokenStateOK || stored.AccessToken != acceptedToken {
				t.Fatalf("on-disk token = (%+v, found=%v, err=%v), want %q ok", stored, found, loadErr, acceptedToken)
			}

			out, err := managerDirectToolCall(ctx, t, reg, toolName)
			if err != nil || out != tc.reply {
				t.Fatalf("second tool call after rotation = (%q, %v), want (%q, nil)", out, err, tc.reply)
			}
			if tc.checkAuths {
				mu.Lock()
				gotAuths := append([]string(nil), seenToolAuths...)
				mu.Unlock()
				if len(gotAuths) == 0 || gotAuths[len(gotAuths)-1] != "Bearer "+acceptedToken {
					t.Fatalf("tool call authorizations = %v, want final Bearer %s", gotAuths, acceptedToken)
				}
			}
			servers := mgr.Servers()
			if len(servers) != 1 || servers[0].Status != "connected" {
				t.Fatalf("manager servers after recovery = %+v, want connected", servers)
			}
		})
	}

	t.Run("rotation during final reused-token 401 does not bind cached reauth to unpresented token", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fixedNow := time.Date(2026, time.December, 18, 12, 0, 0, 0, time.UTC)
		futureExpiry := fixedNow.Add(time.Hour)

		oauthSrv := newManagerOAuthServer(t)
		var (
			mu                sync.Mutex
			store             *mcpauth.Store
			endpoint          string
			failToolWith401   bool
			rotatedToT2       bool
			rotatedToT3       bool
			rotatedToT4       bool
			rotatedToT5       bool
			seenToolAuths     []string
			acceptedPostToken = "t5-access"
		)

		echoSrv := newManagerEchoServer("rot", "ok-rot", nil)
		mcpSrv := newManagerTestMCPTLSServer(t, "http", echoSrv, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authz := r.Header.Get("Authorization")
				body, _ := readBodyAndRestore(r)
				isToolCall := r.Method == http.MethodPost && bytes.Contains(body, []byte(`"tools/call"`))
				mu.Lock()
				shouldFail := failToolWith401
				st := store
				ep := endpoint
				mu.Unlock()

				if isToolCall {
					mu.Lock()
					seenToolAuths = append(seenToolAuths, authz)
					mu.Unlock()
					if shouldFail && authz != "Bearer "+acceptedPostToken {
						saveNext := func(access, refresh string) {
							rec := managerTokenRecord(oauthSrv.srv.URL, ep, access, refresh)
							rec.SignInID = "signin-1"
							rec.Expiry = &futureExpiry
							saveManagerAuthToken(t, st, rec)
						}
						mu.Lock()
						switch authz {
						case "Bearer t1-access":
							if !rotatedToT2 {
								rotatedToT2 = true
								mu.Unlock()
								saveNext("t2-access", "r2-refresh")
							} else {
								mu.Unlock()
							}
						case "Bearer t2-access":
							if !rotatedToT3 {
								rotatedToT3 = true
								mu.Unlock()
								saveNext("t3-access", "r3-refresh")
							} else {
								mu.Unlock()
							}
						case "Bearer t3-access":
							if !rotatedToT4 {
								rotatedToT4 = true
								mu.Unlock()
								saveNext("t4-access", "r4-refresh")
							} else {
								mu.Unlock()
							}
						case "Bearer t4-access":
							if !rotatedToT5 {
								rotatedToT5 = true
								mu.Unlock()
								saveNext(acceptedPostToken, "r5-refresh")
							} else {
								mu.Unlock()
							}
						default:
							mu.Unlock()
						}
						managerAuthChallenge(w, http.StatusUnauthorized, oauthSrv.prmURL(), "files:read")
						return
					}
				} else if authz == "" {
					managerAuthChallenge(w, http.StatusUnauthorized, oauthSrv.prmURL(), "files:read")
					return
				}
				next.ServeHTTP(w, r)
			})
		})

		ep := managerCanonicalEndpoint(t, mcpSrv.URL)
		oauthSrv.serveMetadata(ep)
		st, auth := newManagerAuth(t, oauthSrv.srv, mcpSrv)
		auth.Now = func() time.Time { return fixedNow }
		mu.Lock()
		store = st
		endpoint = ep
		mu.Unlock()

		t1 := managerTokenRecord(oauthSrv.srv.URL, ep, "t1-access", "r1-refresh")
		t1.SignInID = "signin-1"
		t1.Expiry = &futureExpiry
		saveManagerAuthToken(t, st, t1)

		cfg := mcpconfig.ServerConfig{
			Name: "rot",
			Type: "http",
			URL:  mcpSrv.URL,
			OAuth: &mcpauth.Config{
				ClientID: managerAuthClientID,
			},
		}
		// Pass nil dials so NewManager builds the real authenticated HTTP transport from auth.
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v, want empty", outcomes)
		}
		defer mgr.Close()

		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v, want empty", regOutcomes)
		}
		if out, err := managerDirectToolCall(ctx, t, reg, "rot__echo"); err != nil || out != "ok-rot" {
			t.Fatalf("warm tool call = (%q, %v), want (ok-rot, nil)", out, err)
		}

		mu.Lock()
		failToolWith401 = true
		seenToolAuths = nil
		mu.Unlock()

		_, err := managerDirectToolCall(ctx, t, reg, "rot__echo")
		authErr, ok := errors.AsType[*mcpauth.AuthError](err)
		if !ok || authErr.Kind != mcpauth.ErrKindReauthRequired {
			t.Fatalf("first rotated tool call err = %v, want *mcpauth.AuthError(reauth_required)", err)
		}
		if got := oauthSrv.countPath("/token"); got != 0 {
			t.Fatalf("/token requests = %d, want 0", got)
		}
		stored, found, loadErr := st.LoadToken(oauthSrv.srv.URL, ep)
		if loadErr != nil || !found || stored.State != mcpauth.TokenStateOK || stored.AccessToken != acceptedPostToken {
			t.Fatalf("on-disk token = (%+v, found=%v, err=%v), want %q ok", stored, found, loadErr, acceptedPostToken)
		}

		// Next call must observe the store fingerprint differs from the bound
		// failure fingerprint, replace the session, and succeed with the valid
		// on-disk token instead of returning cached ReauthRequired forever.
		out, err := managerDirectToolCall(ctx, t, reg, "rot__echo")
		if err != nil || out != "ok-rot" {
			t.Fatalf("second tool call after concurrent rotation = (%q, %v), want (ok-rot, nil)", out, err)
		}
		mu.Lock()
		gotAuths := append([]string(nil), seenToolAuths...)
		mu.Unlock()
		if len(gotAuths) == 0 || gotAuths[len(gotAuths)-1] != "Bearer "+acceptedPostToken {
			t.Fatalf("tool call authorizations = %v, want final Bearer %s", gotAuths, acceptedPostToken)
		}
		servers := mgr.Servers()
		if len(servers) != 1 || servers[0].Status != "connected" {
			t.Fatalf("manager servers after recovery = %+v, want connected", servers)
		}
	})

	t.Run("four-token concurrent rotation without refresh leaves valid T4 usable on next manager call", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		fixedNow := time.Date(2026, time.December, 18, 12, 0, 0, 0, time.UTC)
		futureExpiry := fixedNow.Add(time.Hour)

		oauthSrv := newManagerOAuthServer(t)
		var (
			mu            sync.Mutex
			store         *mcpauth.Store
			endpoint      string
			failFirstCall bool
			rotatedToT2   bool
			rotatedToT3   bool
			rotatedToT4   bool
			t4Rejected    bool
			seenToolAuths []string
		)

		echoSrv := newManagerEchoServer("rot4", "ok-rot4", nil)
		mcpSrv := newManagerTestMCPTLSServer(t, "http", echoSrv, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authz := r.Header.Get("Authorization")
				body, _ := readBodyAndRestore(r)
				isToolCall := r.Method == http.MethodPost && bytes.Contains(body, []byte(`"tools/call"`))
				mu.Lock()
				shouldFail := failFirstCall
				st := store
				ep := endpoint
				mu.Unlock()

				if isToolCall {
					mu.Lock()
					seenToolAuths = append(seenToolAuths, authz)
					mu.Unlock()
					if shouldFail {
						saveNext := func(access, refresh string) {
							rec := managerTokenRecord(oauthSrv.srv.URL, ep, access, refresh)
							rec.SignInID = "signin-4"
							rec.Expiry = &futureExpiry
							saveManagerAuthToken(t, st, rec)
						}
						mu.Lock()
						switch authz {
						case "Bearer t1-access":
							if !rotatedToT2 {
								rotatedToT2 = true
								mu.Unlock()
								saveNext("t2-access", "r2-refresh")
							} else {
								mu.Unlock()
							}
						case "Bearer t2-access":
							if !rotatedToT3 {
								rotatedToT3 = true
								mu.Unlock()
								saveNext("t3-access", "r3-refresh")
							} else {
								mu.Unlock()
							}
						case "Bearer t3-access":
							if !rotatedToT4 {
								rotatedToT4 = true
								mu.Unlock()
								saveNext("t4-access", "r4-refresh")
							} else {
								mu.Unlock()
							}
						case "Bearer t4-access":
							if !t4Rejected {
								t4Rejected = true
								mu.Unlock()
							} else {
								mu.Unlock()
								next.ServeHTTP(w, r)
								return
							}
						default:
							mu.Unlock()
						}
						managerAuthChallenge(w, http.StatusUnauthorized, oauthSrv.prmURL(), "files:read")
						return
					}
				} else if authz == "" {
					managerAuthChallenge(w, http.StatusUnauthorized, oauthSrv.prmURL(), "files:read")
					return
				}
				next.ServeHTTP(w, r)
			})
		})

		ep := managerCanonicalEndpoint(t, mcpSrv.URL)
		oauthSrv.serveMetadata(ep)
		st, auth := newManagerAuth(t, oauthSrv.srv, mcpSrv)
		auth.Now = func() time.Time { return fixedNow }
		mu.Lock()
		store = st
		endpoint = ep
		mu.Unlock()

		t1 := managerTokenRecord(oauthSrv.srv.URL, ep, "t1-access", "r1-refresh")
		t1.SignInID = "signin-4"
		t1.Expiry = &futureExpiry
		saveManagerAuthToken(t, st, t1)

		cfg := mcpconfig.ServerConfig{
			Name: "rot4",
			Type: "http",
			URL:  mcpSrv.URL,
			OAuth: &mcpauth.Config{
				ClientID: managerAuthClientID,
			},
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v, want empty", outcomes)
		}
		defer mgr.Close()

		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v, want empty", regOutcomes)
		}
		if out, err := managerDirectToolCall(ctx, t, reg, "rot4__echo"); err != nil || out != "ok-rot4" {
			t.Fatalf("warm tool call = (%q, %v), want (ok-rot4, nil)", out, err)
		}

		mu.Lock()
		failFirstCall = true
		seenToolAuths = nil
		mu.Unlock()

		_, err := managerDirectToolCall(ctx, t, reg, "rot4__echo")
		authErr, ok := errors.AsType[*mcpauth.AuthError](err)
		if !ok || authErr.Kind != mcpauth.ErrKindReauthRequired {
			t.Fatalf("first rotated tool call err = %v, want *mcpauth.AuthError(reauth_required)", err)
		}
		if got := oauthSrv.countPath("/token"); got != 0 {
			t.Fatalf("/token requests = %d, want 0", got)
		}
		stored, found, loadErr := st.LoadToken(oauthSrv.srv.URL, ep)
		if loadErr != nil || !found || stored.State != mcpauth.TokenStateOK || stored.AccessToken != "t4-access" {
			t.Fatalf("on-disk token = (%+v, found=%v, err=%v), want t4-access ok", stored, found, loadErr)
		}

		out, err := managerDirectToolCall(ctx, t, reg, "rot4__echo")
		if err != nil || out != "ok-rot4" {
			t.Fatalf("second tool call after four-token rotation = (%q, %v), want (ok-rot4, nil)", out, err)
		}
		servers := mgr.Servers()
		if len(servers) != 1 || servers[0].Status != "connected" {
			t.Fatalf("manager servers after recovery = %+v, want connected", servers)
		}
	})
}

func TestManager_FailRegisterTeardownAndRefusalFencing(t *testing.T) {
	t.Parallel()

	t.Run("collision failRegister tears down session lifetime and observer and ignores later background refusal", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		oauth := newManagerOAuthServer(t)

		getOpened := make(chan struct{})
		getClosed := make(chan struct{})
		var openOnce, closeOnce sync.Once
		loserSrv := newManagerTestMCPTLSServer(t, "http", newManagerFixedReplyServerTools("loser", "w", "y"), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					if flusher, ok := w.(http.Flusher); ok {
						flusher.Flush()
					}
					openOnce.Do(func() { close(getOpened) })
					<-r.Context().Done()
					closeOnce.Do(func() { close(getClosed) })
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		endpoint := managerCanonicalEndpoint(t, loserSrv.URL)
		oauth.serveMetadata(endpoint)
		_, auth := newManagerAuth(t, oauth.srv, loserSrv)

		_, winnerCt := newManagerInMemoryToolsServer(t, "winner", "x", "y")

		loserDial := productionDialWithAuth(mcpconfig.ServerConfig{Name: "foo-bar", Type: "http", URL: loserSrv.URL}, nil, auth)
		var loserDials atomic.Int32
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
			{Name: "foo_bar", Type: "stdio"},
			{Name: "foo-bar", Type: "http", URL: loserSrv.URL},
		}, []func(context.Context) (mcpsdk.Transport, error){
			staticDial(winnerCt),
			func(dialCtx context.Context) (mcpsdk.Transport, error) {
				loserDials.Add(1)
				return loserDial(dialCtx)
			},
		}, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v, want empty", outcomes)
		}
		t.Cleanup(mgr.Close)

		select {
		case <-getOpened:
		case <-time.After(5 * time.Second):
			t.Fatal("loser standalone GET stream never opened")
		}

		loser := &mgr.conns[1]
		loser.mu.Lock()
		oldObs := loser.authObserver
		oldLifeCancel := loser.lifeCancel
		var canceled atomic.Bool
		if oldLifeCancel != nil {
			loser.lifeCancel = func() {
				canceled.Store(true)
				oldLifeCancel()
			}
		}
		loser.mu.Unlock()

		reg := tool.NewRegistry()
		regOutcomes := mgr.RegisterTools(reg)
		if len(regOutcomes) != 1 || regOutcomes[0].Name != "foo-bar" || regOutcomes[0].Stage != "register" {
			t.Fatalf("RegisterTools outcomes = %+v, want 1 register outcome for foo-bar", regOutcomes)
		}
		if reg.Get("foo_bar__x") == nil || reg.Get("foo_bar__y") == nil {
			t.Fatal("winner tools did not survive collision rollback")
		}
		if reg.Get("foo_bar__w") != nil {
			t.Fatal("loser tool foo_bar__w was not rolled back")
		}

		// Verify failed session resources were torn down immediately by failRegister.
		if !canceled.Load() {
			t.Fatal("loser session lifetime cancel was not invoked by failRegister")
		}
		select {
		case <-getClosed:
		case <-time.After(5 * time.Second):
			t.Fatal("loser standalone GET stream stayed open after failRegister")
		}
		loser.mu.Lock()
		if loser.session != nil || loser.lifeCancel != nil || loser.authObserver != nil ||
			loser.authErr != nil || loser.latched || loser.needsReplacement || loser.status != "failed" {
			t.Fatalf("loser state after failRegister not cleared: status=%q sess=%v cancel=%v obs=%v authErr=%v latched=%v needsRep=%v",
				loser.status, loser.session, loser.lifeCancel, loser.authObserver, loser.authErr, loser.latched, loser.needsReplacement)
		}
		loser.mu.Unlock()

		// Late background refusals must not change failed status or resurrect ToolDefinitions.
		loser.recordBackgroundAuthRefusal(oldObs, authRefusal{err: &mcpauth.AuthError{
			Kind:     mcpauth.ErrKindNeedsAuth,
			Issuer:   oauth.srv.URL,
			Resource: endpoint,
		}})
		loser.recordBackgroundAuthRefusal(oldObs, authRefusal{err: &mcpauth.AuthError{
			Kind:     mcpauth.ErrKindInsufficientScope,
			Issuer:   oauth.srv.URL,
			Resource: endpoint,
			Scopes:   []string{"files:write"},
		}})
		if got := mgr.Servers()[1].Status; got != "failed" {
			t.Fatalf("loser status after late background refusal = %q, want failed", got)
		}
		defs := mgr.ToolDefinitions()
		if len(defs) != 2 || defs[0].Name != "foo_bar__x" || defs[1].Name != "foo_bar__y" {
			t.Fatalf("ToolDefinitions after late refusal = %+v, want only winner tools [foo_bar__x foo_bar__y]", defs)
		}
		dialsBefore := loserDials.Load()
		if _, retryOutcomes := mgr.RetryFailed(ctx, reg); len(retryOutcomes) != 0 {
			t.Fatalf("RetryFailed outcomes = %+v, want empty", retryOutcomes)
		}
		if got := loserDials.Load(); got != dialsBefore {
			t.Fatalf("RetryFailed redialed register-failed server: dials=%d, want %d", got, dialsBefore)
		}
	})

	t.Run("invalid tool name failRegister tears down session and blocks late background refusal resurrection", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		oauth := newManagerOAuthServer(t)

		longTool := strings.Repeat("a", 60)
		srv := newManagerTestMCPTLSServer(t, "http", newManagerFixedReplyServerTools("longsrv", longTool), nil)
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)
		_, auth := newManagerAuth(t, oauth.srv, srv)

		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
			{Name: "longservername", Type: "http", URL: srv.URL},
		}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v, want empty", outcomes)
		}
		t.Cleanup(mgr.Close)

		c := &mgr.conns[0]
		c.mu.Lock()
		oldObs := c.authObserver
		var fenced atomic.Bool
		if oldObs != nil {
			origFence := oldObs.onFence
			oldObs.onFence = func() {
				fenced.Store(true)
				if origFence != nil {
					origFence()
				}
			}
		}
		c.mu.Unlock()

		reg := tool.NewRegistry()
		regOutcomes := mgr.RegisterTools(reg)
		if len(regOutcomes) != 1 || regOutcomes[0].Name != "longservername" || regOutcomes[0].Stage != "register" {
			t.Fatalf("RegisterTools outcomes = %+v, want 1 register outcome", regOutcomes)
		}
		if !fenced.Load() {
			t.Fatal("invalid-tool-name server authObserver was not fenced by failRegister")
		}
		c.recordBackgroundAuthRefusal(oldObs, authRefusal{err: &mcpauth.AuthError{
			Kind:     mcpauth.ErrKindNeedsAuth,
			Issuer:   oauth.srv.URL,
			Resource: endpoint,
		}})
		if defs := mgr.ToolDefinitions(); len(defs) != 0 {
			t.Fatalf("ToolDefinitions after late refusal on invalid-name server = %+v, want empty", defs)
		}
		if got := mgr.Servers()[0].Status; got != "failed" {
			t.Fatalf("status after late refusal = %q, want failed", got)
		}
	})

	t.Run("background refusal before failRegister clears latched state and prevents RetryFailed redial", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		oauth := newManagerOAuthServer(t)

		var getAttempts atomic.Int32
		secondGetServed := make(chan struct{})
		var secondOnce sync.Once
		// The first GET stays open until NewManager returns: ending it earlier
		// lets the 1ms reconnect's refusal land while the first connect is
		// still in tools/list, which fails that connect instead.
		firstGetRelease := make(chan struct{})
		var releaseFirstOnce sync.Once
		releaseFirstGet := func() { releaseFirstOnce.Do(func() { close(firstGetRelease) }) }
		loserSrv := newManagerTestMCPTLSServer(t, "http", newManagerFixedReplyServerTools("loser2", "w", "y"), func(next http.Handler) http.Handler {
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
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
				next.ServeHTTP(w, r)
			})
		})
		// The held GET must be released before the server closes, or a failing run blocks in Close.
		t.Cleanup(releaseFirstGet)
		endpoint := managerCanonicalEndpoint(t, loserSrv.URL)
		oauth.serveMetadata(endpoint)
		store, auth := newManagerAuth(t, oauth.srv, loserSrv)

		_, winnerCt := newManagerInMemoryToolsServer(t, "winner2", "y")

		loserDial := productionDialWithAuth(mcpconfig.ServerConfig{Name: "bar-baz", Type: "http", URL: loserSrv.URL}, nil, auth)
		var loserDials atomic.Int32
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{
			{Name: "bar_baz", Type: "stdio"},
			{Name: "bar-baz", Type: "http", URL: loserSrv.URL},
		}, []func(context.Context) (mcpsdk.Transport, error){
			staticDial(winnerCt),
			func(dialCtx context.Context) (mcpsdk.Transport, error) {
				loserDials.Add(1)
				return loserDial(dialCtx)
			},
		}, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v, want empty", outcomes)
		}
		t.Cleanup(mgr.Close)
		releaseFirstGet()

		select {
		case <-secondGetServed:
		case <-time.After(5 * time.Second):
			t.Fatal("background standalone GET refusal never reached server")
		}
		loser := &mgr.conns[1]
		testwait.Until(t, "background refusal to latch conn before RegisterTools", func() bool {
			loser.mu.Lock()
			defer loser.mu.Unlock()
			return loser.latched && loser.status == "needs_auth"
		})

		loser.mu.Lock()
		oldLifeCancel := loser.lifeCancel
		var canceled atomic.Bool
		if oldLifeCancel != nil {
			loser.lifeCancel = func() {
				canceled.Store(true)
				oldLifeCancel()
			}
		}
		loser.mu.Unlock()

		reg := tool.NewRegistry()
		regOutcomes := mgr.RegisterTools(reg)
		if len(regOutcomes) != 1 || regOutcomes[0].Name != "bar-baz" || regOutcomes[0].Stage != "register" {
			t.Fatalf("RegisterTools outcomes = %+v, want 1 register outcome for bar-baz", regOutcomes)
		}
		if reg.Get("bar_baz__y") == nil || reg.Get("bar_baz__w") != nil {
			t.Fatal("collision rollback did not preserve winner and remove loser tool")
		}
		if !canceled.Load() {
			t.Fatal("loser session lifetime cancel was not invoked by failRegister")
		}
		loser.mu.Lock()
		if loser.latched || loser.authErr != nil || loser.session != nil || loser.status != "failed" {
			t.Fatalf("loser retained stale auth/latch state after failRegister: status=%q latched=%v authErr=%v sess=%v",
				loser.status, loser.latched, loser.authErr, loser.session)
		}
		loser.mu.Unlock()

		// Changing credentials and running RetryFailed must never re-dial bar-baz.
		rec := managerTokenRecord(oauth.srv.URL, endpoint, "new-token-after-failregister", "refresh-1")
		rec.SignInID = "signin-after-failregister"
		rec.SignInGeneration = 1
		saveManagerAuthToken(t, store, rec)

		dialsBefore := loserDials.Load()
		recovered, retryOutcomes := mgr.RetryFailed(ctx, reg)
		if len(recovered) != 0 || len(retryOutcomes) != 0 {
			t.Fatalf("RetryFailed = (%+v, %+v), want empty", recovered, retryOutcomes)
		}
		if got := loserDials.Load(); got != dialsBefore {
			t.Fatalf("RetryFailed redialed register-failed server after pre-register refusal: dials=%d, want %d", got, dialsBefore)
		}
		if defs := mgr.ToolDefinitions(); len(defs) != 1 || defs[0].Name != "bar_baz__y" {
			t.Fatalf("ToolDefinitions = %+v, want only [bar_baz__y]", defs)
		}
	})
}

func TestManager_DegradedFingerprintReplacement(t *testing.T) {
	t.Parallel()

	type degradedFixture struct {
		mgr              *Manager
		reg              *tool.Registry
		store            *mcpauth.Store
		oauth            *managerOAuthServer
		endpoint         string
		advanceClock     func(time.Duration)
		setActiveToken   func(string)
		setDropToolCall  func(bool)
		setDropOnce      func()
		setFailInit      func(bool)
		dialCount        func() int32
		seenTokenOnCall  func(string) bool
		resetSeenTokens  func()
		oldObserver      *authRefusalObserver
		oldObserverFence *atomic.Bool
	}

	setupDegraded := func(t *testing.T, serverName, tokenA string) degradedFixture {
		t.Helper()
		ctx := context.Background()
		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})

		var (
			activeToken  atomic.Value
			dropToolCall atomic.Bool
			dropOnce     atomic.Bool
			failInit     atomic.Bool
			dials        atomic.Int32
			seenMu       sync.Mutex
			seenTokens   = make(map[string]bool)
		)
		activeToken.Store(tokenA)

		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer(serverName, "ok-"+serverName, nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method := readManagerJSONRPCMethod(r)
				authHdr := r.Header.Get("Authorization")
				if method == "tools/call" || method == "initialize" {
					seenMu.Lock()
					seenTokens[authHdr] = true
					seenMu.Unlock()
				}
				if method == "initialize" {
					if failInit.Load() {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
				}
				if method == "tools/call" && (dropToolCall.Load() || dropOnce.Swap(false)) {
					if hj, ok := w.(http.Hijacker); ok {
						rawConn, _, err := hj.Hijack()
						if err == nil {
							_ = rawConn.Close()
							return
						}
					}
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				want, _ := activeToken.Load().(string)
				if want != "" && authHdr != "Bearer "+want {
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
		recA.SignInID = "signin-degraded-a"
		recA.SignInGeneration = 1
		saveManagerAuthToken(t, store, recA)

		cfg := mcpconfig.ServerConfig{
			Name:  serverName,
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		t.Cleanup(mgr.Close)

		var clockMu sync.Mutex
		now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
		mgr.conns[0].mu.Lock()
		mgr.conns[0].now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		}
		origDial := mgr.conns[0].dial
		mgr.conns[0].dial = func(dialCtx context.Context) (mcpsdk.Transport, error) {
			dials.Add(1)
			return origDial(dialCtx)
		}
		oldObs := mgr.conns[0].authObserver
		var fenced atomic.Bool
		if oldObs != nil {
			origFence := oldObs.onFence
			oldObs.onFence = func() {
				fenced.Store(true)
				if origFence != nil {
					origFence()
				}
			}
		}
		mgr.conns[0].mu.Unlock()

		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools outcomes = %+v", regOutcomes)
		}
		if out, err := managerDirectToolCall(ctx, t, reg, serverName+"__echo"); err != nil || out != "ok-"+serverName {
			t.Fatalf("initial call = (%q, %v), want (ok-%s, nil)", out, err, serverName)
		}

		// Drop a tool call while redial fails transiently: leaves conn degraded
		// inside reconnectBackoff with old session/lifetime/observer still attached.
		dropToolCall.Store(true)
		failInit.Store(true)
		if _, err := managerDirectToolCall(ctx, t, reg, serverName+"__echo"); err == nil {
			t.Fatal("dropped call unexpectedly succeeded")
		}
		if got := mgr.Servers()[0].Status; got != "degraded" {
			t.Fatalf("status after dropped call + failed reconnect = %q, want degraded", got)
		}
		mgr.conns[0].mu.Lock()
		latched := mgr.conns[0].latched
		hasSess := mgr.conns[0].session != nil
		inBackoff := now.Before(mgr.conns[0].backoffUntil)
		mgr.conns[0].mu.Unlock()
		if latched || !hasSess || !inBackoff {
			t.Fatalf("expected unlatched degraded conn in backoff with live session, got latched=%v hasSess=%v inBackoff=%v", latched, hasSess, inBackoff)
		}

		return degradedFixture{
			mgr:      mgr,
			reg:      reg,
			store:    store,
			oauth:    oauth,
			endpoint: endpoint,
			advanceClock: func(d time.Duration) {
				clockMu.Lock()
				now = now.Add(d)
				clockMu.Unlock()
			},
			setActiveToken:  func(tok string) { activeToken.Store(tok) },
			setDropToolCall: dropToolCall.Store,
			setDropOnce:     func() { dropOnce.Store(true) },
			setFailInit:     failInit.Store,
			dialCount:       dials.Load,
			seenTokenOnCall: func(hdr string) bool {
				seenMu.Lock()
				defer seenMu.Unlock()
				return seenTokens[hdr]
			},
			resetSeenTokens: func() {
				seenMu.Lock()
				clear(seenTokens)
				seenMu.Unlock()
			},
			oldObserver:      oldObs,
			oldObserverFence: &fenced,
		}
	}

	t.Run("sign-in on degraded conn bypasses backoff and replaces stale session", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const (
			tokenA = "degraded-signin-token-a"
			tokenB = "degraded-signin-token-b"
		)
		fx := setupDegraded(t, "degsignin", tokenA)

		// Account switch / new sign-in while conn is degraded and in backoff.
		recB := managerTokenRecord(fx.oauth.srv.URL, fx.endpoint, tokenB, "refresh-b")
		recB.SignInID = "signin-degraded-b"
		recB.SignInGeneration = 2
		saveManagerAuthToken(t, fx.store, recB)
		fx.setActiveToken(tokenB)
		fx.setDropToolCall(false)
		fx.setFailInit(false)
		fx.resetSeenTokens()
		dialsBefore := fx.dialCount()

		out, err := managerDirectToolCall(ctx, t, fx.reg, "degsignin__echo")
		if err != nil || out != "ok-degsignin" {
			t.Fatalf("call after sign-in on degraded conn = (%q, %v), want (ok-degsignin, nil)", out, err)
		}
		if fx.dialCount() != dialsBefore+1 {
			t.Fatalf("expected 1 replacement dial bypassing backoff: dials=%d, want %d", fx.dialCount(), dialsBefore+1)
		}
		if fx.seenTokenOnCall("Bearer " + tokenA) {
			t.Fatal("stale Token A was sent after credential fingerprint changed on degraded conn")
		}
		if !fx.seenTokenOnCall("Bearer " + tokenB) {
			t.Fatal("replacement session did not present Token B")
		}
		if !fx.oldObserverFence.Load() {
			t.Fatal("old degraded auth observer was not fenced on replacement")
		}
		if got := fx.mgr.Servers()[0].Status; got != "connected" {
			t.Fatalf("status after replacement = %q, want connected", got)
		}
	})

	t.Run("sign-out on degraded conn tears down old session lifetime and observer without sending old token", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const tokenA = "degraded-signout-token-a"
		fx := setupDegraded(t, "degsignout", tokenA)

		// Sign out while conn is degraded and in backoff.
		tm := mcpauth.NewTokenManager(fx.store, mcpauth.ManagerOptions{})
		if _, err := tm.Logout(ctx, fx.endpoint); err != nil {
			t.Fatalf("Logout: %v", err)
		}
		fx.setDropToolCall(false)
		fx.setFailInit(false)
		fx.resetSeenTokens()

		_, err := managerDirectToolCall(ctx, t, fx.reg, "degsignout__echo")
		authErr, ok := errors.AsType[*mcpauth.AuthError](err)
		if !ok || authErr.Kind != mcpauth.ErrKindNeedsAuth {
			t.Fatalf("call after sign-out on degraded conn = %v, want *mcpauth.AuthError(%q)", err, mcpauth.ErrKindNeedsAuth)
		}
		if fx.seenTokenOnCall("Bearer " + tokenA) {
			t.Fatal("logged-out Token A was sent after sign-out on degraded conn")
		}
		if !fx.oldObserverFence.Load() {
			t.Fatal("old degraded auth observer was not fenced after sign-out")
		}
		fx.mgr.conns[0].mu.Lock()
		gotSess := fx.mgr.conns[0].session
		gotObs := fx.mgr.conns[0].authObserver
		gotStatus := fx.mgr.conns[0].status
		fx.mgr.conns[0].mu.Unlock()
		if gotSess != nil || gotObs != nil || gotStatus != "needs_auth" {
			t.Fatalf("post-signout state = (session=%v, observer=%v, status=%q), want (nil, nil, needs_auth)", gotSess, gotObs, gotStatus)
		}
	})

	t.Run("failed replacement on degraded conn bypasses backoff only once per fingerprint", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const (
			tokenA = "degraded-fail-replace-a"
			tokenB = "degraded-fail-replace-b"
		)
		fx := setupDegraded(t, "degfailrep", tokenA)

		recB := managerTokenRecord(fx.oauth.srv.URL, fx.endpoint, tokenB, "refresh-b")
		recB.SignInID = "signin-degraded-fail-b"
		recB.SignInGeneration = 2
		saveManagerAuthToken(t, fx.store, recB)
		fx.setActiveToken(tokenB)
		fx.setDropToolCall(false)
		// Server remains down during replacement dial.
		fx.setFailInit(true)
		dialsBefore := fx.dialCount()

		if _, err := managerDirectToolCall(ctx, t, fx.reg, "degfailrep__echo"); err == nil {
			t.Fatal("replacement against failing server unexpectedly succeeded")
		}
		afterFirst := fx.dialCount()
		if afterFirst != dialsBefore+1 {
			t.Fatalf("first replacement dial count = %d, want %d", afterFirst, dialsBefore+1)
		}
		if !fx.oldObserverFence.Load() {
			t.Fatal("old degraded session observer was not fenced after failed replacement")
		}
		// Second call with unchanged fingerprint during backoff must NOT redial.
		if _, err := managerDirectToolCall(ctx, t, fx.reg, "degfailrep__echo"); err == nil {
			t.Fatal("second call during backoff unexpectedly succeeded")
		}
		if got := fx.dialCount(); got != afterFirst {
			t.Fatalf("second call during backoff redialed: dials=%d, want %d", got, afterFirst)
		}
	})

	t.Run("unchanged fingerprint on degraded conn honors ordinary backoff then reconnects", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const tokenA = "degraded-unchanged-token-a"
		fx := setupDegraded(t, "degunchanged", tokenA)

		// Server recovers on initialize, but keep the tool call dropping once
		// while still inside backoff with unchanged fingerprint.
		fx.setFailInit(false)
		dialsBefore := fx.dialCount()

		if _, err := managerDirectToolCall(ctx, t, fx.reg, "degunchanged__echo"); err == nil {
			t.Fatal("dropped call inside backoff unexpectedly succeeded")
		}
		if got := fx.dialCount(); got != dialsBefore {
			t.Fatalf("unchanged-fingerprint degraded conn dialed during backoff: dials=%d, want %d", got, dialsBefore)
		}

		// Once backoff elapses, one drop triggers ordinary reconnect and heals.
		fx.advanceClock(reconnectBackoff + time.Second)
		fx.setDropToolCall(false)
		fx.setDropOnce()
		out, err := managerDirectToolCall(ctx, t, fx.reg, "degunchanged__echo")
		if err != nil || out != "ok-degunchanged" {
			t.Fatalf("call after backoff elapsed = (%q, %v), want (ok-degunchanged, nil)", out, err)
		}
		if got := fx.dialCount(); got != dialsBefore+1 {
			t.Fatalf("ordinary reconnect after backoff did not redial once: dials=%d, want %d", got, dialsBefore+1)
		}
		if got := fx.mgr.Servers()[0].Status; got != "connected" {
			t.Fatalf("status after recovery = %q, want connected", got)
		}
	})
}

func TestManager_OrdinaryDropReconnectNeedsUserAuthTearsDownOldResources(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const (
		token1 = "drop-auth-token-1"
		token2 = "drop-auth-token-2"
	)

	oauth := newManagerOAuthServer(t)
	oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})

	var activeToken atomic.Value
	activeToken.Store(token1)
	var dropNextCall atomic.Bool

	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("dropauth", "ok-dropauth", nil), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			want, _ := activeToken.Load().(string)
			if r.Header.Get("Authorization") != "Bearer "+want {
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			if r.Method == http.MethodPost {
				body, _ := readBodyAndRestore(r)
				var payload struct {
					Method string `json:"method"`
				}
				_ = json.Unmarshal(body, &payload)
				if payload.Method == "tools/call" && dropNextCall.CompareAndSwap(true, false) {
					// Revoke token1 for the upcoming ordinary reconnect dial, then drop
					// this POST at the transport layer so isDroppedConn triggers reconnect.
					activeToken.Store(token2)
					if hj, ok := w.(http.Hijacker); ok {
						if netConn, _, hijackErr := hj.Hijack(); hijackErr == nil {
							_ = netConn.Close()
							return
						}
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)
	store, auth := newManagerAuth(t, oauth.srv, srv)
	rec1 := managerTokenRecord(oauth.srv.URL, endpoint, token1, "refresh-1")
	rec1.SignInID = "signin-dropauth-1"
	rec1.SignInGeneration = 1
	saveManagerAuthToken(t, store, rec1)

	cfg := mcpconfig.ServerConfig{
		Name:  "dropauth",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
	var dialCount atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		dialCount.Add(1)
		return transportForConfigWithEnvAuth(cfg, os.Environ, auth)
	}
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{cfg},
		[]func(context.Context) (mcpsdk.Transport, error){dial},
		func() time.Time { return fixedNow }, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes = %+v", outcomes)
	}
	defer mgr.Close()

	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools = %+v", regOutcomes)
	}

	var oldFenced atomic.Bool
	mgr.conns[0].mu.Lock()
	oldObs := mgr.conns[0].authObserver
	if oldObs == nil {
		mgr.conns[0].mu.Unlock()
		t.Fatalf("initial conn missing observer: obs=%v", oldObs)
	}
	origFence := oldObs.onFence
	oldObs.onFence = func() {
		oldFenced.Store(true)
		if origFence != nil {
			origFence()
		}
	}
	mgr.conns[0].mu.Unlock()

	// Trigger ordinary drop on tools/call -> ordinary reconnect (authReplacement=false) -> NeedsUserAuth.
	dropNextCall.Store(true)
	_, err := managerDirectToolCall(ctx, t, reg, "dropauth__echo")
	authErr, ok := errors.AsType[*mcpauth.AuthError](err)
	if !ok || !authErr.Kind.NeedsUserAuth() {
		t.Fatalf("tool call err = %v, want needs-user-auth *mcpauth.AuthError", err)
	}
	if got := dialCount.Load(); got != 2 {
		t.Fatalf("dialCount = %d, want 2 (initial + ordinary dropped-conn reconnect)", got)
	}
	if servers := mgr.Servers(); len(servers) != 1 || servers[0].Status != "needs_auth" {
		t.Fatalf("Servers() = %+v, want needs_auth", servers)
	}
	if !oldFenced.Load() {
		t.Fatal("old authObserver was not fenced on ordinary reconnect NeedsUserAuth failure")
	}
	mgr.conns[0].mu.Lock()
	curSess := mgr.conns[0].session
	curLifeCancel := mgr.conns[0].lifeCancel
	curObs := mgr.conns[0].authObserver
	curLatched := mgr.conns[0].latched
	mgr.conns[0].mu.Unlock()
	if curSess != nil || curLifeCancel != nil || curObs != nil || !curLatched {
		t.Fatalf("conn after NeedsUserAuth reconnect = (sess=%v lifeCancel=%v obs=%v latched=%v), want all nil and latched=true",
			curSess != nil, curLifeCancel != nil, curObs != nil, curLatched)
	}

	// Late error from the old stream's observer must NOT overwrite needs_auth.
	oldObs.observe(authRefusal{err: context.Canceled})
	mgr.conns[0].mu.Lock()
	statusAfterLate := mgr.conns[0].status
	needsReplAfterLate := mgr.conns[0].needsReplacement
	mgr.conns[0].mu.Unlock()
	if statusAfterLate != "needs_auth" || needsReplAfterLate {
		t.Fatalf("late old-stream activity corrupted state: status=%q needsReplacement=%v, want needs_auth and false",
			statusAfterLate, needsReplAfterLate)
	}

	// Signing in with token2 recovers on the next call.
	rec2 := managerTokenRecord(oauth.srv.URL, endpoint, token2, "refresh-2")
	rec2.SignInID = "signin-dropauth-2"
	rec2.SignInGeneration = 2
	saveManagerAuthToken(t, store, rec2)
	if out, callErr := managerDirectToolCall(ctx, t, reg, "dropauth__echo"); callErr != nil || out != "ok-dropauth" {
		t.Fatalf("call after sign-in recovery = (%q, %v), want (ok-dropauth, nil)", out, callErr)
	}
	if servers := mgr.Servers(); len(servers) != 1 || servers[0].Status != "connected" {
		t.Fatalf("Servers() after recovery = %+v, want connected", servers)
	}
}

func TestManager_ConcurrentPrepareCallSessionReplacementRaces(t *testing.T) {
	t.Parallel()

	t.Run("stale needs_auth snapshot reuses healthy replacement session instead of returning ErrConnectionClosed", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const (
			token1 = "race-parta-token-1"
			token2 = "race-parta-token-2"
		)
		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})
		var activeToken atomic.Value
		activeToken.Store(token1)
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("racea", "ok-racea", nil), func(next http.Handler) http.Handler {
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
		rec1.SignInID = "signin-racea-1"
		rec1.SignInGeneration = 1
		saveManagerAuthToken(t, store, rec1)

		cfg := mcpconfig.ServerConfig{
			Name:  "racea",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		var dialCount atomic.Int32
		dial := func(context.Context) (mcpsdk.Transport, error) {
			dialCount.Add(1)
			return transportForConfigWithEnvAuth(cfg, os.Environ, auth)
		}
		fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{cfg},
			[]func(context.Context) (mcpsdk.Transport, error){dial},
			func() time.Time { return fixedNow }, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer mgr.Close()
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v", regOutcomes)
		}

		// Trigger needs_auth, then save token2 so concurrent callers race replacement.
		activeToken.Store(token2)
		if _, err := managerDirectToolCall(ctx, t, reg, "racea__echo"); err == nil {
			t.Fatal("expected auth refusal after revoking token1")
		}
		rec2 := managerTokenRecord(oauth.srv.URL, endpoint, token2, "refresh-2")
		rec2.SignInID = "signin-racea-2"
		rec2.SignInGeneration = 2
		saveManagerAuthToken(t, store, rec2)

		// Pause G2 after prepareCallSession snapshots needs_auth so G1 completes
		// replacement and stamps backoffUntil before G2 enters replaceSession.
		g2Snapshotted := make(chan struct{})
		releaseG2 := make(chan struct{})
		var releaseOnce sync.Once
		unblockG2 := func() { releaseOnce.Do(func() { close(releaseG2) }) }
		defer unblockG2()
		var fpCalls atomic.Int32
		origFP := mgr.conns[0].fingerprint
		mgr.conns[0].mu.Lock()
		mgr.conns[0].fingerprint = func() string {
			if fpCalls.Add(1) == 1 {
				close(g2Snapshotted)
				<-releaseG2
			}
			return origFP()
		}
		mgr.conns[0].mu.Unlock()

		type callOut struct {
			out string
			err error
		}
		g2Ch := make(chan callOut, 1)
		go func() {
			out, err := managerDirectToolCall(ctx, t, reg, "racea__echo")
			g2Ch <- callOut{out: out, err: err}
		}()
		select {
		case <-g2Snapshotted:
		case <-time.After(5 * time.Second):
			t.Fatal("G2 never reached prepareCallSession fingerprint check")
		}

		// G1 completes replacement and succeeds on the new healthy session.
		out1, err1 := managerDirectToolCall(ctx, t, reg, "racea__echo")
		if err1 != nil || out1 != "ok-racea" {
			t.Fatalf("G1 call = (%q, %v), want (ok-racea, nil)", out1, err1)
		}

		// Release G2 with its stale needs_auth snapshot; it must succeed on the
		// healthy session without dialing again.
		unblockG2()
		res2 := <-g2Ch
		if res2.err != nil || res2.out != "ok-racea" {
			t.Fatalf("G2 call after G1 replacement = (%q, %v), want (ok-racea, nil)", res2.out, res2.err)
		}
		if got := dialCount.Load(); got != 2 {
			t.Fatalf("dialCount = %d, want 2 (1 initial + 1 replacement)", got)
		}
		if servers := mgr.Servers(); len(servers) != 1 || servers[0].Status != "connected" {
			t.Fatalf("Servers() = %+v, want connected", servers)
		}
	})

	t.Run("retry after abandoned flight re-evaluates healthy session and failed backoff without redundant redial", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			g3FailsDial bool
		}{
			{name: "intervening replacement succeeds", g3FailsDial: false},
			{name: "intervening replacement fails and sets backoff", g3FailsDial: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				const (
					token1 = "race-partb-token-1"
					token2 = "race-partb-token-2"
				)
				oauth := newManagerOAuthServer(t)
				oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
					writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
				})
				var activeToken atomic.Value
				activeToken.Store(token1)
				srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("raceb", "ok-raceb", nil), func(next http.Handler) http.Handler {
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
				rec1.SignInID = "signin-raceb-1"
				rec1.SignInGeneration = 1
				saveManagerAuthToken(t, store, rec1)

				cfg := mcpconfig.ServerConfig{
					Name:  "raceb",
					Type:  "http",
					URL:   srv.URL,
					OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
				}
				dialErr := errors.New("replacement server still down")
				var dialCount atomic.Int32
				dial2Entered := make(chan struct{})
				releaseDial2 := make(chan struct{})
				dial3Started := make(chan struct{})
				var d2EnterOnce, d2RelOnce, d3Once sync.Once
				unblockDial2 := func() { d2RelOnce.Do(func() { close(releaseDial2) }) }

				var allowG3Dial atomic.Bool
				dial := func(dialCtx context.Context) (mcpsdk.Transport, error) {
					n := dialCount.Add(1)
					if n == 2 {
						d2EnterOnce.Do(func() { close(dial2Entered) })
						<-releaseDial2
						return nil, dialCtx.Err()
					}
					if n == 3 {
						d3Once.Do(func() { close(dial3Started) })
						if tc.g3FailsDial {
							return nil, dialErr
						}
					}
					return transportForConfigWithEnvAuth(cfg, os.Environ, auth)
				}

				fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
				mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{cfg},
					[]func(context.Context) (mcpsdk.Transport, error){dial},
					func() time.Time { return fixedNow }, WithMCPAuth(auth))
				if len(outcomes) != 0 {
					t.Fatalf("NewManager outcomes = %+v", outcomes)
				}
				defer mgr.Close()
				defer unblockDial2()
				reg := tool.NewRegistry()
				if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
					t.Fatalf("RegisterTools = %+v", regOutcomes)
				}

				activeToken.Store(token2)
				if _, err := managerDirectToolCall(ctx, t, reg, "raceb__echo"); err == nil {
					t.Fatal("expected auth refusal after revoking token1")
				}
				rec2 := managerTokenRecord(oauth.srv.URL, endpoint, token2, "refresh-2")
				rec2.SignInID = "signin-raceb-2"
				rec2.SignInGeneration = 2
				saveManagerAuthToken(t, store, rec2)

				// Pause G2 in prepareCallSession before G1 starts, then let G2 enter
				// attemptReconnect while G1's abandoned flight is still draining.
				g2PrepareFP := make(chan struct{})
				releaseG2Prepare := make(chan struct{})
				g2RetryFP := make(chan struct{})
				releaseG2Retry := make(chan struct{})
				g2WaitingAbandoned := make(chan struct{})
				var relPrepOnce, relRetryOnce, waitOnce sync.Once
				unblockG2Prepare := func() { relPrepOnce.Do(func() { close(releaseG2Prepare) }) }
				unblockG2Retry := func() { relRetryOnce.Do(func() { close(releaseG2Retry) }) }
				defer unblockG2Prepare()
				defer unblockG2Retry()

				var g2Stage atomic.Int32
				origFP := mgr.conns[0].fingerprint
				mgr.conns[0].mu.Lock()
				mgr.conns[0].fingerprint = func() string {
					if !allowG3Dial.Load() {
						switch g2Stage.Add(1) {
						case 1:
							close(g2PrepareFP)
							<-releaseG2Prepare
						case 2:
							// Initial fingerprint read in replaceSession/attemptReconnect before waiting on abandoned flight.
						case 3:
							// Loop retry fingerprint read after abandoned flight.done closes.
							close(g2RetryFP)
							<-releaseG2Retry
						}
					}
					return origFP()
				}
				mgr.conns[0].onWaitReplacement = func() {
					waitOnce.Do(func() { close(g2WaitingAbandoned) })
				}
				mgr.conns[0].mu.Unlock()

				type callOut struct {
					out string
					err error
				}
				g2Ch := make(chan callOut, 1)
				go func() {
					out, err := managerDirectToolCall(ctx, t, reg, "raceb__echo")
					g2Ch <- callOut{out: out, err: err}
				}()
				<-g2PrepareFP

				// Start G1 (allowing its fingerprint calls through) and cancel it once
				// dial #2 is active so the flight is canceled while still draining.
				allowG3Dial.Store(true)
				ctx1, cancel1 := context.WithCancel(ctx)
				defer cancel1()
				g1ErrCh := make(chan error, 1)
				go func() {
					_, err := managerDirectToolCall(ctx1, t, reg, "raceb__echo")
					g1ErrCh <- err
				}()
				<-dial2Entered
				cancel1()
				testwait.Until(t, "G1 flight to be marked canceled while dial #2 blocks", func() bool {
					mgr.conns[0].mu.Lock()
					f := mgr.conns[0].flight
					mgr.conns[0].mu.Unlock()
					if f == nil {
						return false
					}
					f.mu.Lock()
					defer f.mu.Unlock()
					return f.canceled
				})

				// Release G2 so it enters attemptReconnect, sees tryJoin()==false, and
				// waits on the abandoned flight.done.
				allowG3Dial.Store(false)
				unblockG2Prepare()
				select {
				case <-g2WaitingAbandoned:
				case <-time.After(2 * time.Second):
					t.Fatal("G2 did not wait on abandoned flight in attemptReconnect")
				}

				// Finish dial #2; G2 must loop and re-read state under lock instead of
				// immediately dialing with a stale bypassBackoff boolean.
				unblockDial2()
				if err1 := <-g1ErrCh; !errors.Is(err1, context.Canceled) {
					t.Fatalf("G1 err = %v, want context.Canceled", err1)
				}

				select {
				case <-g2RetryFP:
				case <-dial3Started:
					t.Fatal("G2 dialed immediately after abandoned flight without re-evaluating replacement state")
				case <-time.After(5 * time.Second):
					t.Fatal("G2 neither re-evaluated state nor dialed")
				}

				// Run G3 while G2 is about to re-enter the lock after the abandoned flight.
				allowG3Dial.Store(true)
				out3, err3 := managerDirectToolCall(ctx, t, reg, "raceb__echo")
				if tc.g3FailsDial {
					if !errors.Is(err3, dialErr) {
						t.Fatalf("G3 failed replacement err = %v, want %v", err3, dialErr)
					}
				} else {
					if err3 != nil || out3 != "ok-raceb" {
						t.Fatalf("G3 replacement = (%q, %v), want (ok-raceb, nil)", out3, err3)
					}
				}

				// Release G2; it must NOT issue dial #4.
				unblockG2Retry()
				res2 := <-g2Ch
				if tc.g3FailsDial {
					if !errors.Is(res2.err, dialErr) {
						t.Fatalf("G2 after failed G3 err = %v, want %v", res2.err, dialErr)
					}
				} else {
					if res2.err != nil || res2.out != "ok-raceb" {
						t.Fatalf("G2 after healthy G3 = (%q, %v), want (ok-raceb, nil)", res2.out, res2.err)
					}
				}
				if got := dialCount.Load(); got != 3 {
					t.Fatalf("dialCount = %d, want 3 (init + canceled + single G3 replacement; no redundant redial)", got)
				}
				// Another immediate call inside backoff after failed replacement must not redial either.
				if tc.g3FailsDial {
					if _, err4 := managerDirectToolCall(ctx, t, reg, "raceb__echo"); !errors.Is(err4, dialErr) {
						t.Fatalf("immediate call inside failed-replacement backoff err = %v, want %v", err4, dialErr)
					}
					if got := dialCount.Load(); got != 3 {
						t.Fatalf("dialCount after immediate post-failure call = %d, want 3", got)
					}
				}
			})
		}
	})
}

func TestManager_InitialNeedsAuthDoesNotAttachFailedObserver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const validToken = "init-needs-auth-token"

	oauth := newManagerOAuthServer(t)
	toolsListStarted := make(chan struct{})
	secondGetInFlight := make(chan struct{})
	var toolsOnce, secondGetOnce sync.Once
	var getCount atomic.Int32
	var postSignIn atomic.Bool

	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("initauth", "ok", nil), func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "Bearer "+validToken {
				next.ServeHTTP(w, r)
				return
			}
			if postSignIn.Load() {
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
				return
			}
			if r.Method == http.MethodGet {
				if getCount.Add(1) == 1 {
					// First standalone GET establishes the SSE stream so Connect()
					// succeeds, then ends once tools/list is in flight so the SDK
					// issues a reconnect GET while tools/list is active.
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					select {
					case <-toolsListStarted:
					case <-r.Context().Done():
					}
					return
				}
				// Hold reconnect GET #2 in flight so lifeCancel() after tools/list's
				// 401 aborts it and pushes context.Canceled into observer.pending.
				secondGetOnce.Do(func() { close(secondGetInFlight) })
				<-r.Context().Done()
				return
			}
			if r.Method == http.MethodPost {
				var payload struct {
					Method string `json:"method"`
				}
				body, _ := readBodyAndRestore(r)
				_ = json.Unmarshal(body, &payload)
				if payload.Method == "tools/list" {
					toolsOnce.Do(func() { close(toolsListStarted) })
					select {
					case <-secondGetInFlight:
					case <-r.Context().Done():
						return
					}
					managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	})
	endpoint := managerCanonicalEndpoint(t, srv.URL)
	oauth.serveMetadata(endpoint)
	store, auth := newManagerAuth(t, oauth.srv, srv)

	cfg := mcpconfig.ServerConfig{
		Name:  "initauth",
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
	if mgr == nil {
		t.Fatal("NewManager returned nil manager")
	}
	defer mgr.Close()

	if len(outcomes) != 1 {
		t.Fatalf("NewManager outcomes = %+v, want 1 connect outcome", outcomes)
	}
	authErr, ok := errors.AsType[*mcpauth.AuthError](outcomes[0].Err)
	if !ok || authErr.Kind != mcpauth.ErrKindNeedsAuth {
		t.Fatalf("outcome[0].Err = %v, want *mcpauth.AuthError with Kind=%q", outcomes[0].Err, mcpauth.ErrKindNeedsAuth)
	}
	servers := mgr.Servers()
	if len(servers) != 1 || servers[0].Status != "needs_auth" {
		t.Fatalf("Servers() = %+v, want status needs_auth (must not be corrupted to degraded)", servers)
	}
	mgr.conns[0].mu.Lock()
	attachedObs := mgr.conns[0].authObserver
	mgr.conns[0].mu.Unlock()
	if attachedObs != nil {
		t.Fatalf("failed needs_auth conn retained live authObserver = %p, want nil", attachedObs)
	}

	// Pin fake clock with an active backoff window; signing in must bypass backoff.
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	mgr.conns[0].mu.Lock()
	mgr.conns[0].now = func() time.Time { return fixedNow }
	mgr.conns[0].backoffUntil = fixedNow.Add(reconnectBackoff)
	mgr.conns[0].mu.Unlock()

	rec := managerTokenRecord(oauth.srv.URL, endpoint, validToken, "refresh-1")
	rec.SignInID = "signin-init-recover"
	rec.SignInGeneration = 1
	saveManagerAuthToken(t, store, rec)
	postSignIn.Store(true)

	reg := tool.NewRegistry()
	recovered, retryOutcomes := mgr.RetryFailed(ctx, reg)
	if len(retryOutcomes) != 0 {
		t.Fatalf("RetryFailed outcomes = %+v, want empty", retryOutcomes)
	}
	if len(recovered) != 1 || recovered[0].Name != "initauth" {
		t.Fatalf("RetryFailed recovered = %+v, want [initauth] (sign-in fingerprint change must bypass backoff)", recovered)
	}
	if out, err := managerDirectToolCall(ctx, t, reg, "initauth__echo"); err != nil || out != "ok" {
		t.Fatalf("echo after sign-in recovery = (%q, %v), want (ok, nil)", out, err)
	}
}

func TestManager_RetryFailedDoesNotRecoverClosedConnection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var dialCount atomic.Int32
	dialEntered := make(chan struct{})
	releaseDial := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releaseDial) }) }

	dial := func(dialCtx context.Context) (mcpsdk.Transport, error) {
		if dialCount.Add(1) == 1 {
			return nil, errors.New("initial server offline")
		}
		enterOnce.Do(func() { close(dialEntered) })
		select {
		case <-releaseDial:
		case <-dialCtx.Done():
			return nil, dialCtx.Err()
		}
		ct, st := mcpsdk.NewInMemoryTransports()
		srv := newManagerEchoServer("closing", "ok", nil)
		go func() { _ = srv.Run(context.Background(), st) }()
		return ct, nil
	}

	cfg := mcpconfig.ServerConfig{Name: "closing", Type: "stdio"}
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg},
		[]func(context.Context) (mcpsdk.Transport, error){dial})
	if len(outcomes) != 1 {
		t.Fatalf("NewManager outcomes = %+v, want 1", outcomes)
	}
	defer mgr.Close()
	defer unblock()

	reg := tool.NewRegistry()
	type retryResult struct {
		recovered []ServerRecovery
		outcomes  []ServerOutcome
	}
	done := make(chan retryResult, 1)
	go func() {
		rec, outs := mgr.RetryFailed(ctx, reg)
		done <- retryResult{recovered: rec, outcomes: outs}
	}()

	select {
	case <-dialEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("RetryFailed never started dial #2")
	}

	// Close the manager before dial #2 completes: Close aborts the flight and
	// waits for the dial goroutine, which returns its session for discard.
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		mgr.Close()
	}()
	testwait.Until(t, "manager Close to mark the conn closed", func() bool {
		c := &mgr.conns[0]
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.closed
	})
	unblock()
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Manager.Close did not finish after the dial returned")
	}

	res := <-done
	if len(res.recovered) != 0 {
		t.Fatalf("RetryFailed reported recovery on closed manager: %+v", res.recovered)
	}
	if len(res.outcomes) != 0 {
		t.Fatalf("RetryFailed outcomes on closed manager = %+v, want empty", res.outcomes)
	}
	if reg.Get("closing__echo") != nil {
		t.Fatal("RetryFailed registered tool for discarded closed connection")
	}
	if servers := mgr.Servers(); len(servers) != 1 || servers[0].Status == "connected" {
		t.Fatalf("Servers() after Close = %+v, must not be connected", servers)
	}
}

func TestManager_ExtractAuthErrorsPreservesNestedStorageFailures(t *testing.T) {
	t.Parallel()

	t.Run("extracts nested storage AuthError wrapped inside reauthRefreshError without SDK framing", func(t *testing.T) {
		t.Parallel()
		requireUnwritableDirEnforced(t)
		ctx := context.Background()

		storeRoot := filepath.Join(t.TempDir(), "mcp-oauth")
		store, err := mcpauth.OpenStore(storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		var tokenDir string
		oauth := newManagerOAuthServer(t)
		oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
			// Lock down tokenDir after refresh_pending was written and /token is
			// answering invalid_grant so persistReauthRequired fails with a
			// storage AuthError nested inside reauthRefreshError.Err.
			_ = os.Chmod(tokenDir, 0o500)
			writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		})
		srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("nested", "ok", nil), func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				managerAuthChallenge(w, http.StatusUnauthorized, oauth.prmURL(), "files:read")
			})
		})
		endpoint := managerCanonicalEndpoint(t, srv.URL)
		oauth.serveMetadata(endpoint)

		httpClient := newManagerTestTLSClient(t, oauth.srv, srv)
		auth := mcpauth.NewAuthenticator(store, httpClient)
		rec := managerTokenRecord(oauth.srv.URL, endpoint, "expired-tok", "bad-refresh")
		past := time.Now().Add(-time.Hour)
		rec.Expiry = &past
		rec.SignInID = "signin-nested-storage"
		saveManagerAuthToken(t, store, rec)

		tokenDir = filepath.Join(storeRoot, "tokens", mcpauth.EndpointKey(endpoint))
		t.Cleanup(func() { _ = os.Chmod(tokenDir, 0o700) })

		cfg := mcpconfig.ServerConfig{
			Name:  "nested",
			Type:  "http",
			URL:   srv.URL,
			OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
		}
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if mgr != nil {
			defer mgr.Close()
		}
		if len(outcomes) != 1 {
			t.Fatalf("NewManager outcomes = %+v, want 1", outcomes)
		}
		authErrs := collectAllAuthErrors(outcomes[0].Err)
		var sawReauth, sawConfig bool
		for _, ae := range authErrs {
			if ae.Kind == mcpauth.ErrKindReauthRequired {
				sawReauth = true
			}
			if ae.Kind == mcpauth.ErrKindConfiguration {
				sawConfig = true
			}
		}
		if !sawReauth || !sawConfig {
			t.Fatalf("extracted AuthErrors = %+v (err=%v), want both reauth_required and nested configuration storage error", authErrs, outcomes[0].Err)
		}
		// Verify top-level joined error surfaces both AuthErrors (not hidden behind outer.Error()).
		unwrapped, ok := outcomes[0].Err.(interface{ Unwrap() []error })
		if !ok || len(unwrapped.Unwrap()) < 2 {
			t.Fatalf("outcomes[0].Err (%T: %v) must join nested storage AuthError alongside outer AuthError", outcomes[0].Err, outcomes[0].Err)
		}
	})

	t.Run("cycle guard prevents infinite loop on cyclic AuthError chain", func(t *testing.T) {
		t.Parallel()
		outer := &mcpauth.AuthError{Kind: mcpauth.ErrKindReauthRequired, Message: "outer"}
		inner := &mcpauth.AuthError{Kind: mcpauth.ErrKindConfiguration, Message: "inner", Err: outer}
		outer.Err = inner

		primary, combined := extractAuthErrors(outer)
		if primary != outer {
			t.Fatalf("primary = %v, want outer", primary)
		}
		unwrapped, ok := combined.(interface{ Unwrap() []error })
		if !ok || len(unwrapped.Unwrap()) != 2 {
			t.Fatalf("combined = %v, want 2 joined auth errors", combined)
		}
	})
}

func TestManager_CachedNeedsAuthAndActiveRefusalPreserveJoinedStorageErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	primary := &mcpauth.AuthError{
		Kind:     mcpauth.ErrKindReauthRequired,
		Issuer:   "https://issuer.example.test",
		Resource: "https://mcp.example.test/mcp",
		Message:  "refresh failed",
	}
	storageErr := &mcpauth.AuthError{
		Kind:     mcpauth.ErrKindConfiguration,
		Issuer:   "https://issuer.example.test",
		Resource: "https://mcp.example.test/mcp",
		Message:  "storage write failed",
	}
	joined := errors.Join(primary, storageErr)

	t.Run("prepareCallSession cached needs_auth fast path returns joined storage error", func(t *testing.T) {
		t.Parallel()
		mgr := &Manager{
			conns: []conn{
				{
					name:            "cached",
					status:          "needs_auth",
					authErr:         primary,
					lastErr:         joined,
					authFingerprint: "fp-same",
					fingerprint:     func() string { return "fp-same" },
				},
			},
		}
		_, err := mgr.prepareCallSession(ctx, &mgr.conns[0])
		if !errors.Is(err, primary) || !errors.Is(err, storageErr) {
			t.Fatalf("prepareCallSession cached err = %v, want both primary and joined storage error", err)
		}
	})

	t.Run("markDegraded and recordError preserve joined storage errors via activeAuthRefusalLocked", func(t *testing.T) {
		t.Parallel()
		c := &conn{
			name:    "active",
			status:  "needs_auth",
			authErr: primary,
			lastErr: joined,
			latched: true,
		}
		blocked, degradedErr := c.markDegraded(nil, mcpsdk.ErrConnectionClosed)
		if !blocked {
			t.Fatal("markDegraded blocked = false, want true")
		}
		if !errors.Is(degradedErr, primary) || !errors.Is(degradedErr, storageErr) {
			t.Fatalf("markDegraded err = %v, want both primary and joined storage error", degradedErr)
		}
		recErr := c.recordError(nil, mcpsdk.ErrConnectionClosed)
		if !errors.Is(recErr, primary) || !errors.Is(recErr, storageErr) {
			t.Fatalf("recordError err = %v, want both primary and joined storage error", recErr)
		}
	})

	t.Run("latched insufficient_scope preserves joined storage errors in markDegraded and recordError", func(t *testing.T) {
		t.Parallel()
		scopeErr := &mcpauth.AuthError{
			Kind:     mcpauth.ErrKindInsufficientScope,
			Issuer:   "https://issuer.example.test",
			Resource: "https://mcp.example.test/mcp",
			Scopes:   []string{"files:write"},
		}
		scopeJoined := errors.Join(scopeErr, storageErr)
		c := &conn{
			name:             "scope",
			status:           "connected",
			lastErr:          scopeJoined,
			latched:          true,
			needsReplacement: true,
		}
		blocked, degradedErr := c.markDegraded(nil, mcpsdk.ErrConnectionClosed)
		if !blocked || !errors.Is(degradedErr, scopeErr) || !errors.Is(degradedErr, storageErr) {
			t.Fatalf("markDegraded = (%v, %v), want blocked with both scope and storage errors", degradedErr, blocked)
		}
		recErr := c.recordError(nil, mcpsdk.ErrConnectionClosed)
		if !errors.Is(recErr, scopeErr) || !errors.Is(recErr, storageErr) {
			t.Fatalf("recordError = %v, want both scope and storage errors", recErr)
		}
	})
}

func TestManager_RetryFailedSwapClearsStaleLastErr(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const (
		token1 = "swap-clear-token-1"
		token2 = "swap-clear-token-2"
	)
	oauth := newManagerOAuthServer(t)
	oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})
	var activeToken atomic.Value
	activeToken.Store(token1)
	srv := newManagerTestMCPTLSServer(t, "http", newManagerEchoServer("swapclear", "ok", nil), func(next http.Handler) http.Handler {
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
	rec1.SignInID = "signin-sc-1"
	rec1.SignInGeneration = 1
	saveManagerAuthToken(t, store, rec1)

	cfg := mcpconfig.ServerConfig{
		Name:  "swapclear",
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

	// Revoke token1 so the registered connection enters needs_auth with lastErr set.
	activeToken.Store(token2)
	if _, err := managerDirectToolCall(ctx, t, reg, "swapclear__echo"); err == nil {
		t.Fatal("expected auth refusal after revoking token1")
	}
	if servers := mgr.Servers(); len(servers) != 1 || servers[0].Status != "needs_auth" || servers[0].Error == "" {
		t.Fatalf("Servers() before RetryFailed = %+v, want needs_auth with non-empty error", servers)
	}

	// Sign in with token2 and recover at round boundary via RetryFailed (uses conn.swap).
	rec2 := managerTokenRecord(oauth.srv.URL, endpoint, token2, "refresh-2")
	rec2.SignInID = "signin-sc-2"
	rec2.SignInGeneration = 2
	saveManagerAuthToken(t, store, rec2)

	_, retryOutcomes := mgr.RetryFailed(ctx, reg)
	if len(retryOutcomes) != 0 {
		t.Fatalf("RetryFailed outcomes = %+v, want empty", retryOutcomes)
	}

	// Immediately after RetryFailed (before any subsequent tool call), Servers()
	// must report connected with Error == "" and zero lastErrAt.
	servers := mgr.Servers()
	if len(servers) != 1 || servers[0].Status != "connected" || servers[0].Error != "" {
		t.Fatalf("Servers() after RetryFailed swap = %+v, want connected with empty Error", servers)
	}
	mgr.conns[0].mu.Lock()
	lastErr := mgr.conns[0].lastErr
	lastErrAt := mgr.conns[0].lastErrAt
	mgr.conns[0].mu.Unlock()
	if lastErr != nil || !lastErrAt.IsZero() {
		t.Fatalf("conn after swap has stale lastErr=%v lastErrAt=%v, want nil and zero", lastErr, lastErrAt)
	}
}

func TestManager_RetryFailedSkipsCommittedConnClosedBeforeRegister(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var dialACount, dialBCount atomic.Int32
	dialBEntered := make(chan struct{})
	releaseDialB := make(chan struct{})
	var enterBOnce, releaseBOnce sync.Once
	unblockB := func() { releaseBOnce.Do(func() { close(releaseDialB) }) }

	dialA := func(context.Context) (mcpsdk.Transport, error) {
		if dialACount.Add(1) == 1 {
			return nil, errors.New("initial A offline")
		}
		ct, st := mcpsdk.NewInMemoryTransports()
		srv := newManagerEchoServer("servera", "ok-a", nil)
		go func() { _ = srv.Run(context.Background(), st) }()
		return ct, nil
	}
	dialB := func(dialCtx context.Context) (mcpsdk.Transport, error) {
		if dialBCount.Add(1) == 1 {
			return nil, errors.New("initial B offline")
		}
		enterBOnce.Do(func() { close(dialBEntered) })
		select {
		case <-releaseDialB:
		case <-dialCtx.Done():
			return nil, dialCtx.Err()
		}
		ct, st := mcpsdk.NewInMemoryTransports()
		srv := newManagerEchoServer("serverb", "ok-b", nil)
		go func() { _ = srv.Run(context.Background(), st) }()
		return ct, nil
	}

	cfgs := []mcpconfig.ServerConfig{
		{Name: "servera", Type: "stdio"},
		{Name: "serverb", Type: "stdio"},
	}
	mgr, outcomes := NewManager(ctx, cfgs, []func(context.Context) (mcpsdk.Transport, error){dialA, dialB})
	if len(outcomes) != 2 {
		t.Fatalf("NewManager outcomes = %+v, want 2", outcomes)
	}
	defer mgr.Close()
	defer unblockB()

	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools = %+v, want empty", regOutcomes)
	}

	type retryResult struct {
		recovered []ServerRecovery
		outcomes  []ServerOutcome
	}
	done := make(chan retryResult, 1)
	go func() {
		rec, outs := mgr.RetryFailed(ctx, reg)
		done <- retryResult{recovered: rec, outcomes: outs}
	}()

	select {
	case <-dialBEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("serverb dial #2 never started")
	}
	testwait.Until(t, "servera commit to complete while serverb blocks", func() bool {
		mgr.conns[0].mu.Lock()
		defer mgr.conns[0].mu.Unlock()
		return mgr.conns[0].status == "connected" && !mgr.conns[0].reconnecting
	})

	// Close after servera committed, while serverb is still blocking wg.Wait().
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		mgr.Close()
	}()
	testwait.Until(t, "manager Close to mark serverb closed", func() bool {
		c := &mgr.conns[1]
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.closed
	})
	if defs := mgr.ToolDefinitions(); len(defs) != 0 {
		t.Fatalf("ToolDefinitions after Close = %+v, want empty", defs)
	}

	unblockB()
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Manager.Close did not finish after serverb's dial returned")
	}
	res := <-done
	if len(res.recovered) != 0 {
		t.Fatalf("RetryFailed reported recovery after Close: %+v", res.recovered)
	}
	if len(res.outcomes) != 0 {
		t.Fatalf("RetryFailed outcomes after Close = %+v, want empty", res.outcomes)
	}
	if reg.Get("servera__echo") != nil || reg.Get("serverb__echo") != nil {
		t.Fatalf("RetryFailed registered tools for closed conns: a=%v b=%v",
			reg.Get("servera__echo") != nil, reg.Get("serverb__echo") != nil)
	}
	if defs := mgr.ToolDefinitions(); len(defs) != 0 {
		t.Fatalf("ToolDefinitions after closed RetryFailed = %+v, want empty", defs)
	}
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools on closed manager = %+v, want empty", regOutcomes)
	}
	if reg.Get("servera__echo") != nil || reg.Get("serverb__echo") != nil {
		t.Fatal("RegisterTools registered tools for closed conns")
	}
	mgr.conns[0].mu.Lock()
	aClosed := mgr.conns[0].closed
	aSession := mgr.conns[0].session
	aRegistered := mgr.conns[0].toolsRegistered
	mgr.conns[0].mu.Unlock()
	if !aClosed || aSession != nil || aRegistered {
		t.Fatalf("servera closed state = (closed=%v, sess=%v, registered=%v), want (true, nil, false)",
			aClosed, aSession != nil, aRegistered)
	}
}

func TestManager_RetryFailedPostCommitCancelPreservesRegistration(t *testing.T) {
	t.Parallel()

	t.Run("canceling retry ctx during commit teardown still registers tools and hides unregistered tools", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		var dialCount atomic.Int32
		dial := func(context.Context) (mcpsdk.Transport, error) {
			if dialCount.Add(1) == 1 {
				return nil, errors.New("initial offline")
			}
			ct, st := mcpsdk.NewInMemoryTransports()
			srv := newManagerEchoServer("postcommit", "ok-postcommit", nil)
			go func() { _ = srv.Run(context.Background(), st) }()
			return ct, nil
		}

		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "postcommit", Type: "stdio"}},
			[]func(context.Context) (mcpsdk.Transport, error){dial})
		if len(outcomes) != 1 {
			t.Fatalf("NewManager outcomes = %+v, want 1", outcomes)
		}
		defer mgr.Close()

		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v, want empty", regOutcomes)
		}

		teardownEntered := make(chan struct{})
		releaseTeardown := make(chan struct{})
		var enterOnce, releaseOnce sync.Once
		unblockTeardown := func() { releaseOnce.Do(func() { close(releaseTeardown) }) }
		defer unblockTeardown()
		mgr.conns[0].mu.Lock()
		mgr.conns[0].authObserver = &authRefusalObserver{
			onFence: func() {
				enterOnce.Do(func() { close(teardownEntered) })
				<-releaseTeardown
			},
		}
		mgr.conns[0].mu.Unlock()

		retryCtx, cancelRetry := context.WithCancel(ctx)
		defer cancelRetry()
		type retryResult struct {
			recovered []ServerRecovery
			outcomes  []ServerOutcome
		}
		done := make(chan retryResult, 1)
		go func() {
			rec, outs := mgr.RetryFailed(retryCtx, reg)
			done <- retryResult{recovered: rec, outcomes: outs}
		}()

		select {
		case <-teardownEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("commit never reached old-observer teardown")
		}

		// Commit already flipped status=connected while tools are still unregistered:
		// ToolDefinitions must not advertise unregistered tools.
		if defs := mgr.ToolDefinitions(); len(defs) != 0 {
			t.Fatalf("ToolDefinitions before registration = %+v, want empty", defs)
		}

		// Cancel retryCtx and wait until connectIfRetryable has selected ctx.Done()
		// and abandoned the flight while commit is still finishing.
		cancelRetry()
		testwait.Until(t, "retry caller to observe ctx cancellation during commit", func() bool {
			mgr.conns[0].mu.Lock()
			f := mgr.conns[0].flight
			mgr.conns[0].mu.Unlock()
			if f == nil {
				return false
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.canceled
		})

		unblockTeardown()
		res := <-done
		if len(res.outcomes) != 0 {
			t.Fatalf("RetryFailed outcomes after post-commit cancel = %+v, want empty", res.outcomes)
		}
		if len(res.recovered) != 1 || res.recovered[0].Name != "postcommit" {
			t.Fatalf("RetryFailed recovered after post-commit cancel = %+v, want [postcommit]", res.recovered)
		}
		if reg.Get("postcommit__echo") == nil {
			t.Fatal("postcommit__echo missing from registry after post-commit cancel")
		}
		if defs := mgr.ToolDefinitions(); len(defs) != 1 || defs[0].Name != "postcommit__echo" {
			t.Fatalf("ToolDefinitions after registration = %+v, want [postcommit__echo]", defs)
		}
		if out, err := managerDirectToolCall(ctx, t, reg, "postcommit__echo"); err != nil || out != "ok-postcommit" {
			t.Fatalf("tool call after recovery = (%q, %v), want (ok-postcommit, nil)", out, err)
		}
	})

	t.Run("connected conn left unregistered after abandoned flight is hidden from ToolDefinitions and registered on next RetryFailed without redialing", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()

		var dialCount atomic.Int32
		dial := func(context.Context) (mcpsdk.Transport, error) {
			if dialCount.Add(1) == 1 {
				return nil, errors.New("initial offline")
			}
			ct, st := mcpsdk.NewInMemoryTransports()
			srv := newManagerEchoServer("stranded", "ok-stranded", nil)
			go func() { _ = srv.Run(context.Background(), st) }()
			return ct, nil
		}

		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{{Name: "stranded", Type: "stdio"}},
			[]func(context.Context) (mcpsdk.Transport, error){dial})
		if len(outcomes) != 1 {
			t.Fatalf("NewManager outcomes = %+v, want 1", outcomes)
		}
		defer mgr.Close()

		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v, want empty", regOutcomes)
		}

		teardownEntered := make(chan struct{})
		releaseTeardown := make(chan struct{})
		var enterOnce, releaseOnce sync.Once
		unblockTeardown := func() { releaseOnce.Do(func() { close(releaseTeardown) }) }
		defer unblockTeardown()
		mgr.conns[0].mu.Lock()
		mgr.conns[0].authObserver = &authRefusalObserver{
			onFence: func() {
				enterOnce.Do(func() { close(teardownEntered) })
				<-releaseTeardown
			},
		}
		mgr.conns[0].mu.Unlock()

		retryCtx, cancelRetry := context.WithCancel(ctx)
		defer cancelRetry()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = mgr.RetryFailed(retryCtx, reg)
		}()

		<-teardownEntered
		// Hold an extra live ref on the flight so retryCtx's cancel returns without waiting on commit.
		mgr.conns[0].mu.Lock()
		f := mgr.conns[0].flight
		joined := f.tryJoin()
		mgr.conns[0].mu.Unlock()
		if !joined {
			t.Fatal("could not join active commit flight")
		}
		cancelRetry()
		<-done
		unblockTeardown()
		<-f.done
		f.leave(false)

		if reg.Get("stranded__echo") != nil {
			t.Fatal("stranded__echo unexpectedly registered during canceled retry")
		}
		if defs := mgr.ToolDefinitions(); len(defs) != 0 {
			t.Fatalf("ToolDefinitions advertised unregistered tools: %+v", defs)
		}

		dialsBefore := dialCount.Load()
		recovered, retryOutcomes := mgr.RetryFailed(ctx, reg)
		if len(retryOutcomes) != 0 {
			t.Fatalf("second RetryFailed outcomes = %+v, want empty", retryOutcomes)
		}
		if len(recovered) != 1 || recovered[0].Name != "stranded" {
			t.Fatalf("second RetryFailed recovered = %+v, want [stranded]", recovered)
		}
		if got := dialCount.Load(); got != dialsBefore {
			t.Fatalf("second RetryFailed redialed an already-connected conn: dials=%d, want %d", got, dialsBefore)
		}
		if defs := mgr.ToolDefinitions(); len(defs) != 1 || defs[0].Name != "stranded__echo" {
			t.Fatalf("ToolDefinitions after recovery = %+v, want [stranded__echo]", defs)
		}
		if out, err := managerDirectToolCall(ctx, t, reg, "stranded__echo"); err != nil || out != "ok-stranded" {
			t.Fatalf("tool call after next-round registration = (%q, %v), want (ok-stranded, nil)", out, err)
		}
	})
}

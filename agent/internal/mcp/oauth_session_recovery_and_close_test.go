package mcp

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

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
)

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
		var inits atomic.Int32
		storeRoot := t.TempDir()
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:      name,
			reply:     "ok",
			token:     token,
			refresh:   "refresh-1",
			storeRoot: storeRoot,
			configureRecord: func(record *mcpauth.TokenRecord) {
				record.SignInID = "signin-" + name
				record.SignInGeneration = 1
			},
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Header.Get("Authorization") != "Bearer "+token {
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
							return
						}
						if readManagerJSONRPCMethod(r) == "initialize" {
							inits.Add(1)
						}
						next.ServeHTTP(w, r)
					})
				}
			},
		})
		tokenPath := filepath.Join(storeRoot, "tokens", mcpauth.EndpointKey(f.endpoint), mcpauth.CredentialKey(f.oauth.srv.URL, f.endpoint)+".json")
		t.Cleanup(func() { _ = os.Chmod(tokenPath, 0o600) })

		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{f.cfg}, nil, WithMCPAuth(f.auth))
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

	var rejectToken atomic.Bool
	f := newOAuthSessionFixture(t, oauthSessionOptions{
		name:    "reauthtimeout",
		reply:   "ok",
		token:   token1,
		refresh: "refresh-1",
		tokenHandler: func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		},
		configureAuth: func(f *oauthSessionFixture) {
			f.auth.Manager = mcpauth.NewTokenManager(f.store, mcpauth.ManagerOptions{
				HTTPClient:     f.auth.HTTPClient,
				RefreshTimeout: 50 * time.Millisecond,
			})
			t.Cleanup(func() { _ = f.auth.WaitPendingRefreshes(context.Background()) })
		},
		configureRecord: func(record *mcpauth.TokenRecord) {
			record.SignInID = "signin-timeout-1"
			record.SignInGeneration = 1
		},
		wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
			return func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if rejectToken.Load() || r.Header.Get("Authorization") != "Bearer "+token1 {
						managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
						return
					}
					next.ServeHTTP(w, r)
				})
			}
		},
	})

	var dialCount atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		if dialCount.Add(1) > 1 {
			return nil, errors.New("spurious replacement redial attempted")
		}
		return transportForConfigWithEnvAuth(f.cfg, os.Environ, f.auth)
	}

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{f.cfg},
		[]func(context.Context) (mcpsdk.Transport, error){dial}, WithMCPAuth(f.auth))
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
	stored, found, loadErr := f.store.LoadToken(f.oauth.srv.URL, f.endpoint)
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

			var (
				mu            sync.Mutex
				failToolCalls bool
				rotated       = make(map[string]bool, len(tc.rotate))
				lastRejected  bool
				seenToolAuths []string
			)

			f := newOAuthSessionFixture(t, oauthSessionOptions{
				name:    tc.serverName,
				reply:   tc.reply,
				token:   "t1-access",
				refresh: "r1-refresh",
				configureAuth: func(f *oauthSessionFixture) {
					f.auth.Now = func() time.Time { return fixedNow }
				},
				configureRecord: func(record *mcpauth.TokenRecord) {
					record.SignInID = tc.signInID
					record.Expiry = &futureExpiry
				},
				wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
					return func(next http.Handler) http.Handler {
						return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							authz := r.Header.Get("Authorization")
							body, _ := readBodyAndRestore(r)
							isToolCall := r.Method == http.MethodPost && bytes.Contains(body, []byte(`"tools/call"`))
							mu.Lock()
							shouldFail := failToolCalls
							mu.Unlock()

							if isToolCall {
								mu.Lock()
								seenToolAuths = append(seenToolAuths, authz)
								mu.Unlock()
								mu.Lock()
								accessToken, ok := strings.CutPrefix(authz, "Bearer ")
								rotateIdx := -1
								if ok {
									rotateIdx = slices.Index(tc.rotate, accessToken)
								}
								last := len(tc.rotate) - 1
								switch {
								case shouldFail && rotateIdx >= 0 && rotateIdx < last && !rotated[accessToken]:
									rotated[accessToken] = true
									nextAccess, nextRefresh := tc.rotate[rotateIdx+1], fmt.Sprintf("r%d-refresh", rotateIdx+2)
									mu.Unlock()
									rec := managerTokenRecord(f.oauth.srv.URL, f.endpoint, nextAccess, nextRefresh)
									rec.SignInID = tc.signInID
									rec.Expiry = &futureExpiry
									saveManagerAuthToken(t, f.store, rec)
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
									managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
									return
								}
							} else if authz == "" {
								managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
								return
							}
							next.ServeHTTP(w, r)
						})
					}
				},
			})

			mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{f.cfg}, nil, WithMCPAuth(f.auth))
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
			if got := f.oauth.countPath("/token"); got != 0 {
				t.Fatalf("/token requests = %d, want 0", got)
			}
			stored, found, loadErr := f.store.LoadToken(f.oauth.srv.URL, f.endpoint)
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

}

func TestManager_DisableOAuthWithholdsHostToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const hostToken = "host-secret-oauth-token"
	requests := &managerRequestLog{}
	f := newOAuthSessionFixture(t, oauthSessionOptions{
		name:                 "disableoauth",
		reply:                "ok",
		token:                hostToken,
		refresh:              "refresh-host",
		withoutTokenEndpoint: true,
		withoutConfig:        true,
		wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
			return func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.record(r, readManagerJSONRPCMethod(r))
					if r.Header.Get("Authorization") != "Bearer "+hostToken {
						managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
						return
					}
					next.ServeHTTP(w, r)
				})
			}
		},
	})
	auth := f.auth

	// Unauthorized project entry has DisableOAuth=true: must not attach host OAuth token.
	unauthzCfg := oauthSessionConfig("unauthz", f.srv)
	unauthzCfg.DisableOAuth = true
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
	authzCfg := oauthSessionConfig("authz", f.srv)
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

	var expireInitial atomic.Bool
	f := newOAuthSessionFixture(t, oauthSessionOptions{
		name:            "drain",
		reply:           "ok",
		token:           initialToken,
		refresh:         "close-drain-refresh",
		beforeMCPServer: func() { t.Cleanup(unblockToken) },
		tokenHandler: func(w http.ResponseWriter, r *http.Request) {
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
		},
		wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
			return func(next http.Handler) http.Handler {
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
					managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
				})
			}
		},
	})
	oauth, endpoint, store, auth, cfg := f.oauth, f.endpoint, f.store, f.auth, f.cfg
	auth.Manager = mcpauth.NewTokenManager(store, mcpauth.ManagerOptions{
		HTTPClient:     auth.HTTPClient,
		RefreshTimeout: 2 * time.Second,
	})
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

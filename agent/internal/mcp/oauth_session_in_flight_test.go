package mcp

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
)

func TestManager_InFlightLogoutAndAccountSwitch(t *testing.T) {
	t.Parallel()

	t.Run("200 response arriving after logout does not resurrect token A", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const tokenA = "inflight-logout-token-a"

		heldCall := newManagerHold(t)

		requests := &managerRequestLog{}
		var holdFirstCall atomic.Bool
		holdFirstCall.Store(true)
		var tokenMgr *mcpauth.TokenManager
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:    "logout",
			reply:   "ok-a",
			token:   tokenA,
			refresh: "refresh-a",
			configureAuth: func(f *oauthSessionFixture) {
				tokenMgr = mcpauth.NewTokenManager(f.store, mcpauth.ManagerOptions{HTTPClient: f.auth.HTTPClient})
				f.auth.Manager = tokenMgr
			},
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						method := readManagerJSONRPCMethod(r)
						requests.record(r, method)
						if r.Header.Get("Authorization") != "Bearer "+tokenA {
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
							return
						}
						if r.Method == http.MethodPost && method == "tools/call" && holdFirstCall.CompareAndSwap(true, false) {
							heldCall.hold()
						}
						next.ServeHTTP(w, r)
					})
				}
			},
		})
		mgr, reg := newManagerWithRegisteredTools(ctx, t, f.cfg, f.auth)
		defer mgr.Close()

		type res struct {
			out string
			err error
		}
		firstCh := make(chan res, 1)
		go func() {
			out, err := managerDirectToolCall(ctx, t, reg, "logout__echo")
			firstCh <- res{out: out, err: err}
		}()

		heldCall.wait(t, "first tool call never reached server")

		if _, err := tokenMgr.LogoutWithConfig(ctx, f.endpoint, *f.cfg.OAuth); err != nil {
			t.Fatalf("LogoutWithConfig: %v", err)
		}
		heldCall.releaseHold()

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

		heldCall := newManagerHold(t)

		requests := &managerRequestLog{}
		var holdFirstCall atomic.Bool
		holdFirstCall.Store(true)
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:    "switch",
			reply:   "ok",
			token:   tokenA,
			refresh: "refresh-a",
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						method := readManagerJSONRPCMethod(r)
						requests.record(r, method)
						authz := r.Header.Get("Authorization")
						if authz != "Bearer "+tokenA && authz != "Bearer "+tokenB {
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
							return
						}
						if r.Method == http.MethodPost && method == "tools/call" && holdFirstCall.CompareAndSwap(true, false) {
							heldCall.hold()
						}
						next.ServeHTTP(w, r)
					})
				}
			},
		})
		mgr, reg := newManagerWithRegisteredTools(ctx, t, f.cfg, f.auth)
		defer mgr.Close()

		firstCh := make(chan error, 1)
		go func() {
			_, err := managerDirectToolCall(ctx, t, reg, "switch__echo")
			firstCh <- err
		}()

		heldCall.wait(t, "first tool call never reached server")

		recB := managerTokenRecord(f.oauth.srv.URL, f.endpoint, tokenB, "refresh-b")
		recB.SignInGeneration = 2
		saveManagerAuthToken(t, f.store, recB)
		heldCall.releaseHold()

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

		heldCall := newManagerHold(t)

		requests := &managerRequestLog{}
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:    "sw403",
			reply:   "ok-b",
			token:   tokenA,
			refresh: "refresh-a",
			configureRecord: func(record *mcpauth.TokenRecord) {
				record.RequestedScopes = []string{"files:read", "files:write"}
				record.GrantedScopes = []string{"files:read"}
			},
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						method := readManagerJSONRPCMethod(r)
						requests.record(r, method)
						authz := r.Header.Get("Authorization")
						if authz != "Bearer "+tokenA && authz != "Bearer "+tokenB {
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
							return
						}
						if r.Method == http.MethodPost && method == "tools/call" && authz == "Bearer "+tokenA {
							heldCall.hold()
							managerAuthChallenge(w, http.StatusForbidden, f.oauth.prmURL(), "files:write")
							return
						}
						next.ServeHTTP(w, r)
					})
				}
			},
		})
		mgr, reg := newManagerWithRegisteredTools(ctx, t, f.cfg, f.auth)
		defer mgr.Close()

		firstCh := make(chan error, 1)
		go func() {
			_, err := managerDirectToolCall(ctx, t, reg, "sw403__echo")
			firstCh <- err
		}()

		heldCall.wait(t, "first tool call never reached server")

		recB := managerTokenRecord(f.oauth.srv.URL, f.endpoint, tokenB, "refresh-b")
		recB.RequestedScopes = []string{"files:read", "files:write"}
		recB.GrantedScopes = []string{"files:read", "files:write"}
		recB.SignInGeneration = 2
		saveManagerAuthToken(t, f.store, recB)
		heldCall.releaseHold()

		firstErr := <-firstCh
		if authErr, ok := errors.AsType[*mcpauth.AuthError](firstErr); !ok || authErr.Kind != mcpauth.ErrKindInsufficientScope {
			t.Fatalf("first call error = %v, want insufficient_scope", firstErr)
		}

		storedB, found, err := f.store.LoadToken(f.oauth.srv.URL, f.endpoint)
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
		registerOAuthSessionRefreshRejection(oauthA)
		oauthB := newManagerOAuthServer(t)
		registerOAuthSessionRefreshRejection(oauthB)

		heldCall := newManagerHold(t)

		var activeIssuer atomic.Value
		activeIssuer.Store(oauthA.srv.URL)
		requests := &managerRequestLog{}
		var tokenMgr *mcpauth.TokenManager
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:              "sw401",
			reply:             "ok-issuer-b",
			oauth:             oauthA,
			extraOAuthServers: []*managerOAuthServer{oauthB},
			token:             tokenA,
			refresh:           "refresh-a",
			configureAuth: func(f *oauthSessionFixture) {
				tokenMgr = mcpauth.NewTokenManager(f.store, mcpauth.ManagerOptions{HTTPClient: f.auth.HTTPClient})
				f.auth.Manager = tokenMgr
			},
			wrap: func(_ *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						method := readManagerJSONRPCMethod(r)
						requests.record(r, method)
						authz := r.Header.Get("Authorization")
						if r.Method == http.MethodPost && method == "tools/call" && authz == "Bearer "+tokenA {
							heldCall.hold()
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
				}
			},
		})
		mgr, reg := newManagerWithRegisteredTools(ctx, t, f.cfg, f.auth)
		defer mgr.Close()

		firstCh := make(chan error, 1)
		go func() {
			_, err := managerDirectToolCall(ctx, t, reg, "sw401__echo")
			firstCh <- err
		}()

		heldCall.wait(t, "first tool call never reached server")

		// Log out issuer A and switch to issuer B while call 1 is held.
		if _, err := tokenMgr.LogoutWithConfig(ctx, f.endpoint, *f.cfg.OAuth); err != nil {
			t.Fatalf("LogoutWithConfig: %v", err)
		}
		activeIssuer.Store(oauthB.srv.URL)
		saveManagerAuthToken(t, f.store, managerTokenRecord(oauthB.srv.URL, f.endpoint, tokenB, "refresh-b"))
		heldCall.releaseHold()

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

func TestManager_ConcurrentInFlightCallsAcrossAccountSwitch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const (
		tokenA = "concurrent-account-a-token"
		tokenB = "concurrent-account-b-token"
	)
	var switched atomic.Bool
	var (
		mu            sync.Mutex
		sessionA      string
		crossTokenHit bool
	)
	f := newOAuthSessionFixture(t, oauthSessionOptions{
		name:                 "acct",
		reply:                "ok",
		token:                tokenA,
		refresh:              "refresh-a",
		withoutTokenEndpoint: true,
		configureRecord: func(rec *mcpauth.TokenRecord) {
			rec.SignInID = "signin-concurrent-a"
			rec.SignInGeneration = 1
		},
		wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
			return func(next http.Handler) http.Handler {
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
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
							return
						}
						next.ServeHTTP(w, r)
						return
					}
					if authHdr != "Bearer "+tokenA {
						managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
						return
					}
					next.ServeHTTP(w, r)
				})
			}
		},
	})
	oauth, endpoint, store, auth, cfg := f.oauth, f.endpoint, f.store, f.auth, f.cfg
	mgr, reg := newManagerWithRegisteredTools(ctx, t, cfg, auth)
	t.Cleanup(mgr.Close)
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
	registerOAuthSessionRefreshRejection(issuerA)
	issuerB := newManagerOAuthServer(t)

	heldCall := newManagerHold(t)

	var (
		holdCall   atomic.Bool
		switchedTo atomic.Bool
	)
	holdCall.Store(true)

	f := newOAuthSessionFixture(t, oauthSessionOptions{
		name:              "multi",
		reply:             "ok",
		oauth:             issuerA,
		extraOAuthServers: []*managerOAuthServer{issuerB},
		token:             tokenA,
		refresh:           "refresh-a",
		configureRecord: func(rec *mcpauth.TokenRecord) {
			rec.SignInID = "signin-multi-a"
			rec.SignInGeneration = 1
		},
		wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
			return func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					method := readManagerJSONRPCMethod(r)
					if r.URL.Path == "/prm" {
						writeManagerJSON(w, http.StatusOK, map[string]any{
							"resource":              f.endpoint,
							"authorization_servers": []string{issuerB.srv.URL, f.oauth.srv.URL},
							"scopes_supported":      []string{"files:read"},
						})
						return
					}
					authHdr := r.Header.Get("Authorization")
					if switchedTo.Load() {
						if authHdr != "Bearer "+tokenB {
							managerAuthChallenge(w, http.StatusUnauthorized, f.endpoint+"/prm", "files:read")
							return
						}
						next.ServeHTTP(w, r)
						return
					}
					if authHdr != "Bearer "+tokenA {
						managerAuthChallenge(w, http.StatusUnauthorized, f.endpoint+"/prm", "files:read")
						return
					}
					if r.Method == http.MethodPost && method == "tools/call" && holdCall.CompareAndSwap(true, false) {
						heldCall.hold()
						managerAuthChallenge(w, http.StatusUnauthorized, f.endpoint+"/prm", "files:read")
						return
					}
					next.ServeHTTP(w, r)
				})
			}
		},
	})
	endpoint, store, auth, cfg := f.endpoint, f.store, f.auth, f.cfg
	mgr, reg := newManagerWithRegisteredTools(ctx, t, cfg, auth)
	t.Cleanup(mgr.Close)

	firstErrCh := make(chan error, 1)
	go func() {
		_, err := managerDirectToolCall(ctx, t, reg, "multi__echo")
		firstErrCh <- err
	}()
	heldCall.wait(t, "first call never reached server")

	// Cross-issuer sign-in while Issuer A's call is in flight; server now expects Issuer B.
	recB := managerTokenRecord(issuerB.srv.URL, endpoint, tokenB, "refresh-b")
	recB.SignInID = "signin-multi-b"
	recB.SignInGeneration = 2
	saveManagerAuthToken(t, store, recB)
	switchedTo.Store(true)
	heldCall.releaseHold()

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

func TestManager_ConcurrentFlightUnaffectedByOneCallerCancellation(t *testing.T) {
	t.Parallel()

	t.Run("canceling initiating caller does not abort shared replacement flight for coalesced live caller", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const (
			token1 = "shared-flight-token-1"
			token2 = "shared-flight-token-2"
		)
		var activeToken atomic.Value
		activeToken.Store(token1)
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:    "sharedflight",
			reply:   "ok",
			token:   token1,
			refresh: "refresh-1",
			configureRecord: func(record *mcpauth.TokenRecord) {
				record.SignInID = "signin-sf-1"
				record.SignInGeneration = 1
			},
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						want, _ := activeToken.Load().(string)
						if r.Header.Get("Authorization") != "Bearer "+want {
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
							return
						}
						next.ServeHTTP(w, r)
					})
				}
			},
		})

		dial, dialCount, replacement := managerReplacementDial(t, f.cfg, f.auth)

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

		// Trigger needs_auth, then sign in with token2 so next calls trigger replacement.
		activeToken.Store(token2)
		if _, err := managerDirectToolCall(ctx, t, reg, "sharedflight__echo"); err == nil {
			t.Fatal("expected auth refusal after server revoked token1")
		}
		rec2 := managerTokenRecord(f.oauth.srv.URL, f.endpoint, token2, "refresh-2")
		rec2.SignInID = "signin-sf-2"
		rec2.SignInGeneration = 2
		saveManagerAuthToken(t, f.store, rec2)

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
		replacement.wait(t, "caller 1 never entered replacement dial")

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
		var activeToken atomic.Value
		activeToken.Store(token1)
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:    "allcancel",
			reply:   "ok",
			token:   token1,
			refresh: "refresh-1",
			configureRecord: func(record *mcpauth.TokenRecord) {
				record.SignInID = "signin-ac-1"
				record.SignInGeneration = 1
			},
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						want, _ := activeToken.Load().(string)
						if r.Header.Get("Authorization") != "Bearer "+want {
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
							return
						}
						next.ServeHTTP(w, r)
					})
				}
			},
		})

		dial, dialCount, replacement := managerReplacementDial(t, f.cfg, f.auth)

		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{f.cfg},
			[]func(context.Context) (mcpsdk.Transport, error){dial}, WithMCPAuth(f.auth))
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
		rec2 := managerTokenRecord(f.oauth.srv.URL, f.endpoint, token2, "refresh-2")
		rec2.SignInID = "signin-ac-2"
		rec2.SignInGeneration = 2
		saveManagerAuthToken(t, f.store, rec2)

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
		<-replacement.entered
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

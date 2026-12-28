package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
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

func TestManager_AnonymousSessionReplacementTeardownDELETENeverColdAttaches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const postLoginToken = "post-login-secret-bearer"

	var (
		mu                sync.Mutex
		anonSessionID     string
		deleteAuthHeaders []string
	)
	deleteObserved := make(chan struct{})
	var deleteOnce sync.Once

	f := newOAuthSessionFixture(t, oauthSessionOptions{
		name:                 "anondel",
		reply:                "ok",
		withoutTokenEndpoint: true,
		wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
			return func(next http.Handler) http.Handler {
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
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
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
			}
		},
	})
	mgr, reg := newManagerWithRegisteredTools(ctx, t, f.cfg, f.auth)
	defer mgr.Close()

	// Proactive sign-in after anonymous session connected.
	rec := managerTokenRecord(f.oauth.srv.URL, f.endpoint, postLoginToken, "post-login-refresh")
	rec.SignInID = "signin-post-login"
	rec.SignInGeneration = 1
	saveManagerAuthToken(t, f.store, rec)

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

			streamOpen := make(chan struct{})
			streamClosed := make(chan struct{})
			var openOnce, closeOnce sync.Once
			var failReplacement atomic.Bool

			f := newOAuthSessionFixture(t, oauthSessionOptions{
				name:    "teardown",
				reply:   "ok",
				token:   tokenA,
				refresh: "refresh-a",
				wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
					return func(next http.Handler) http.Handler {
						return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							if failReplacement.Load() && tc.nonAuthFailure {
								w.WriteHeader(http.StatusServiceUnavailable)
								return
							}
							if r.Header.Get("Authorization") != "Bearer "+tokenA {
								managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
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
					}
				},
			})
			endpoint, cfg := f.endpoint, f.cfg
			tokenMgr := mcpauth.NewTokenManager(f.store, mcpauth.ManagerOptions{HTTPClient: f.auth.HTTPClient})
			f.auth.Manager = tokenMgr
			mgr, reg := newManagerWithRegisteredTools(ctx, t, cfg, f.auth)
			defer mgr.Close()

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
		var serverDown atomic.Bool
		var initCount atomic.Int32
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:    "bo",
			reply:   "ok",
			token:   token1,
			refresh: "refresh-1",
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if readManagerJSONRPCMethod(r) == "initialize" {
							initCount.Add(1)
						}
						if serverDown.Load() {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						if r.Header.Get("Authorization") == "" {
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
							return
						}
						next.ServeHTTP(w, r)
					})
				}
			},
		})
		oauth, endpoint, store, auth, cfg := f.oauth, f.endpoint, f.store, f.auth, f.cfg

		var clockMu sync.Mutex
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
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
		var serverDown atomic.Bool
		var initCount atomic.Int32
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:                 "lbo",
			reply:                "ok",
			token:                token1,
			refresh:              "refresh-1",
			withoutTokenEndpoint: true,
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if readManagerJSONRPCMethod(r) == "initialize" {
							initCount.Add(1)
						}
						if serverDown.Load() {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						if r.Header.Get("Authorization") != "Bearer "+token1 {
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
							return
						}
						next.ServeHTTP(w, r)
					})
				}
			},
		})
		auth, cfg := f.auth, f.cfg

		var clockMu sync.Mutex
		now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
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

		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:    serverName,
			reply:   "ok-" + serverName,
			token:   tokenA,
			refresh: "refresh-a",
			configureRecord: func(record *mcpauth.TokenRecord) {
				record.SignInID = "signin-degraded-a"
				record.SignInGeneration = 1
			},
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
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
			store:    f.store,
			oauth:    f.oauth,
			endpoint: f.endpoint,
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

	var activeToken atomic.Value
	activeToken.Store(token1)
	var dropNextCall atomic.Bool

	f := newOAuthSessionFixture(t, oauthSessionOptions{
		name:    "dropauth",
		reply:   "ok-dropauth",
		token:   token1,
		refresh: "refresh-1",
		configureRecord: func(record *mcpauth.TokenRecord) {
			record.SignInID = "signin-dropauth-1"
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
			}
		},
	})
	var dialCount atomic.Int32
	dial := func(context.Context) (mcpsdk.Transport, error) {
		dialCount.Add(1)
		return transportForConfigWithEnvAuth(f.cfg, os.Environ, f.auth)
	}
	fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{f.cfg},
		[]func(context.Context) (mcpsdk.Transport, error){dial},
		func() time.Time { return fixedNow }, WithMCPAuth(f.auth))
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
	rec2 := managerTokenRecord(f.oauth.srv.URL, f.endpoint, token2, "refresh-2")
	rec2.SignInID = "signin-dropauth-2"
	rec2.SignInGeneration = 2
	saveManagerAuthToken(t, f.store, rec2)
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
		var activeToken atomic.Value
		activeToken.Store(token1)
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:    "racea",
			reply:   "ok-racea",
			token:   token1,
			refresh: "refresh-1",
			configureRecord: func(record *mcpauth.TokenRecord) {
				record.SignInID = "signin-racea-1"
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

		var dialCount atomic.Int32
		dial := func(context.Context) (mcpsdk.Transport, error) {
			dialCount.Add(1)
			return transportForConfigWithEnvAuth(f.cfg, os.Environ, f.auth)
		}
		fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{f.cfg},
			[]func(context.Context) (mcpsdk.Transport, error){dial},
			func() time.Time { return fixedNow }, WithMCPAuth(f.auth))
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
		rec2 := managerTokenRecord(f.oauth.srv.URL, f.endpoint, token2, "refresh-2")
		rec2.SignInID = "signin-racea-2"
		rec2.SignInGeneration = 2
		saveManagerAuthToken(t, f.store, rec2)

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
				var activeToken atomic.Value
				activeToken.Store(token1)
				f := newOAuthSessionFixture(t, oauthSessionOptions{
					name:    "raceb",
					reply:   "ok-raceb",
					token:   token1,
					refresh: "refresh-1",
					configureRecord: func(record *mcpauth.TokenRecord) {
						record.SignInID = "signin-raceb-1"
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

				dialErr := errors.New("replacement server still down")
				var dialCount atomic.Int32
				dial2Hold := newManagerHold(t)
				dial3Started := make(chan struct{})
				var d3Once sync.Once

				var allowG3Dial atomic.Bool
				dial := func(dialCtx context.Context) (mcpsdk.Transport, error) {
					n := dialCount.Add(1)
					if n == 2 {
						dial2Hold.hold()
						return nil, dialCtx.Err()
					}
					if n == 3 {
						d3Once.Do(func() { close(dial3Started) })
						if tc.g3FailsDial {
							return nil, dialErr
						}
					}
					return transportForConfigWithEnvAuth(f.cfg, os.Environ, f.auth)
				}

				fixedNow := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
				mgr, outcomes := newManagerWithClock(ctx, []mcpconfig.ServerConfig{f.cfg},
					[]func(context.Context) (mcpsdk.Transport, error){dial},
					func() time.Time { return fixedNow }, WithMCPAuth(f.auth))
				if len(outcomes) != 0 {
					t.Fatalf("NewManager outcomes = %+v", outcomes)
				}
				defer mgr.Close()
				defer dial2Hold.releaseHold()
				reg := tool.NewRegistry()
				if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
					t.Fatalf("RegisterTools = %+v", regOutcomes)
				}

				activeToken.Store(token2)
				if _, err := managerDirectToolCall(ctx, t, reg, "raceb__echo"); err == nil {
					t.Fatal("expected auth refusal after revoking token1")
				}
				rec2 := managerTokenRecord(f.oauth.srv.URL, f.endpoint, token2, "refresh-2")
				rec2.SignInID = "signin-raceb-2"
				rec2.SignInGeneration = 2
				saveManagerAuthToken(t, f.store, rec2)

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
				<-dial2Hold.entered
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
				dial2Hold.releaseHold()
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

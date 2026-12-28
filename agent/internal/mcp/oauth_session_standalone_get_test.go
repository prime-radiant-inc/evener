package mcp

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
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

func TestManager_StandaloneGETHeaderSetupDeadline(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("headerless standalone GET fails when setup ends instead of hanging", func(t *testing.T) {
		t.Parallel()
		const accessToken = "headerless-get-token"
		getHold := newManagerHold(t)

		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:                 "hangget",
			reply:                "unused",
			token:                accessToken,
			refresh:              "refresh",
			withoutTokenEndpoint: true,
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Header.Get("Authorization") != "Bearer "+accessToken {
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
							return
						}
						if r.Method == http.MethodGet {
							// Accept GET but never send response headers until client cancels or cleanup runs.
							getHold.holdContext(r.Context())
							return
						}
						next.ServeHTTP(w, r)
					})
				}
			},
		})
		cfg, auth := f.cfg, f.auth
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

		getHold.wait(t, "streamable standalone GET never reached server")
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			getHold.releaseHold()
			t.Fatal("NewManager hung past the end of setup waiting on standalone GET response headers")
		}
		getHold.releaseHold()
		defer mgr.Close()
		if len(outcomes) != 1 || outcomes[0].Stage != "connect" || outcomes[0].Err == nil {
			t.Fatalf("NewManager outcomes = %+v, want 1 connect-stage failure", outcomes)
		}
	})

	t.Run("healthy standalone GET stream survives setup context cancellation without total timeout", func(t *testing.T) {
		t.Parallel()
		const accessToken = "healthy-get-token"
		getClosed := make(chan struct{})
		var closedOnce sync.Once
		getHold := newManagerHold(t)

		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:                 "healthyget",
			reply:                "alive",
			token:                accessToken,
			refresh:              "refresh",
			withoutTokenEndpoint: true,
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Header.Get("Authorization") != "Bearer "+accessToken {
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
							return
						}
						if r.Method == http.MethodGet {
							w.Header().Set("Content-Type", "text/event-stream")
							w.WriteHeader(http.StatusOK)
							if flusher, ok := w.(http.Flusher); ok {
								flusher.Flush()
							}
							if !getHold.holdContext(r.Context()) {
								closedOnce.Do(func() { close(getClosed) })
							}
							return
						}
						next.ServeHTTP(w, r)
					})
				}
			},
		})
		cfg, auth := f.cfg, f.auth
		setupCtx, setupCancel := context.WithTimeout(ctx, 2*time.Second)
		mgr, outcomes := NewManager(setupCtx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		if len(outcomes) != 0 {
			setupCancel()
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer func() {
			getHold.releaseHold()
			mgr.Close()
		}()
		if !getHold.enteredWithin(5 * time.Second) {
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

func TestManager_NonLoopbackAnonymousHTTP(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	server := newManagerEchoServer("anon-http", "pong-http", nil)
	handler := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server {
		return server
	}, &mcpsdk.StreamableHTTPOptions{
		JSONResponse:               true,
		DisableLocalhostProtection: true,
	})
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

	cfg := mcpconfig.ServerConfig{Name: "anon", Type: "http", URL: endpoint}
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager(http, non-loopback anonymous) outcomes = %+v", outcomes)
	}
	defer mgr.Close()
	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		t.Fatalf("RegisterTools = %+v", regOutcomes)
	}
	if out, err := managerDirectToolCall(ctx, t, reg, "anon__echo"); err != nil || out != "pong-http" {
		t.Fatalf("tool call = (%q, %v), want pong-http", out, err)
	}
}

func TestManager_StandaloneGET403SingleAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const accessToken = "single-get-403-token"

	var firstSessionID sync.Map
	var oldSession403s atomic.Int32
	firstGETOpen := make(chan struct{})
	releaseFirstGET := make(chan struct{})
	var openOnce, releaseFirstOnce sync.Once
	releaseFirst := func() { releaseFirstOnce.Do(func() { close(releaseFirstGET) }) }
	releaseLater := make(chan struct{})
	var releaseLaterOnce sync.Once
	closeLater := func() { releaseLaterOnce.Do(func() { close(releaseLater) }) }

	f := newOAuthSessionFixture(t, oauthSessionOptions{
		name:    "singleget",
		reply:   "ran",
		token:   accessToken,
		refresh: "refresh",
		beforeMCPServer: func() {
			t.Cleanup(releaseFirst)
			t.Cleanup(closeLater)
		},
		wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
			return func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
					if token != accessToken {
						managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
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
								managerAuthChallenge(w, http.StatusForbidden, f.oauth.prmURL(), "files:write")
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
			}
		},
	})
	cfg, auth := f.cfg, f.auth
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

func TestManager_AttemptReconnectRejectsStandaloneGETAuthRefusal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const (
		token1 = "reconnect-get-token-1"
		token2 = "reconnect-get-token-2"
	)
	var rejectReplacementGET atomic.Bool
	f := newOAuthSessionFixture(t, oauthSessionOptions{
		name:    "reget",
		reply:   "ok",
		token:   token1,
		refresh: "refresh-1",
		wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
			return func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if rejectReplacementGET.Load() && r.Method == http.MethodGet {
						w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="stream:read", resource_metadata="`+f.oauth.prmURL()+`"`)
						w.WriteHeader(http.StatusForbidden)
						return
					}
					if r.Header.Get("Authorization") != "Bearer "+token1 && r.Header.Get("Authorization") != "Bearer "+token2 {
						managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
						return
					}
					next.ServeHTTP(w, r)
				})
			}
		},
	})
	oauth, endpoint, store, auth, cfg := f.oauth, f.endpoint, f.store, f.auth, f.cfg
	mgr, _ := newManagerWithRegisteredTools(ctx, t, cfg, auth)
	defer mgr.Close()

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

	setupCtx := deadlineOnSignal{context.Background(), getReached}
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
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:            "cfgget",
			reply:           "ok",
			oauth:           oauth,
			withoutMetadata: true,
			withoutConfig:   true,
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Method == http.MethodGet {
							getAttempts.Add(1)
							managerAuthChallenge(w, http.StatusUnauthorized, oauth.srv.URL+"/bad-prm", "files:read")
							return
						}
						next.ServeHTTP(w, r)
					})
				}
			},
		})
		auth := f.auth
		cfg := mcpconfig.ServerConfig{Name: "cfgget", Type: "http", URL: f.srv.URL}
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
		// Runs before the server closes, which waits for the held GET.
		t.Cleanup(unblock)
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

		res := testwait.Receive(t, "NewManager to end once setup is canceled", resCh)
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
		// Runs before the server closes, which waits for the held GET.
		t.Cleanup(unblock)
		_, auth := newManagerAuth(t, srv)
		cfg := mcpconfig.ServerConfig{Name: "dlget", Type: "http", URL: srv.URL}

		var (
			mgr      *Manager
			outcomes []ServerOutcome
		)
		done := make(chan struct{})
		go func() {
			defer close(done)
			mgr, outcomes = NewManager(deadlineOnSignal{context.Background(), getReached}, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
		}()
		testwait.Receive(t, "NewManager to end at the setup deadline", done)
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
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:            "bgcfg",
			reply:           "ok",
			oauth:           oauth,
			withoutMetadata: true,
			withoutConfig:   true,
			beforeMCPServer: func() { t.Cleanup(releaseFirstGet) },
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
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
				}
			},
		})
		auth := f.auth
		cfg := mcpconfig.ServerConfig{Name: "bgcfg", Type: "http", URL: f.srv.URL}
		mgr, reg := newManagerWithRegisteredTools(ctx, t, cfg, auth)
		defer mgr.Close()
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

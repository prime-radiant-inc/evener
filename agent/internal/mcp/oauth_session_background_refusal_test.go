package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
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

func TestManager_BackgroundRefusalBeforeRegistration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	type fixture struct {
		*oauthSessionFixture
		acceptToken2 *atomic.Bool
		releaseFirst func()
		closeLater   func()
	}
	newFixture := func(t *testing.T, name, reply, token1, token2 string) fixture {
		t.Helper()
		var getCount atomic.Int32
		var acceptToken2 atomic.Bool
		releaseFirstGET := make(chan struct{})
		var releaseFirstOnce sync.Once
		releaseFirst := func() { releaseFirstOnce.Do(func() { close(releaseFirstGET) }) }
		releaseLater := make(chan struct{})
		var releaseLaterOnce sync.Once
		closeLater := func() { releaseLaterOnce.Do(func() { close(releaseLater) }) }
		base := newOAuthSessionFixture(t, oauthSessionOptions{
			name:    name,
			reply:   reply,
			token:   token1,
			refresh: "refresh-1",
			beforeMCPServer: func() {
				t.Cleanup(releaseFirst)
				t.Cleanup(closeLater)
			},
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						authz := r.Header.Get("Authorization")
						if acceptToken2.Load() {
							if authz != "Bearer "+token2 {
								managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
								return
							}
						} else if authz != "Bearer "+token1 {
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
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
								managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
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
				}
			},
		})
		return fixture{
			oauthSessionFixture: base,
			acceptToken2:        &acceptToken2,
			releaseFirst:        releaseFirst,
			closeLater:          closeLater,
		}
	}

	t.Run("background 401 before RegisterTools still registers tools and recovers on credential change", func(t *testing.T) {
		t.Parallel()
		const (
			token1 = "bg-refusal-token-1"
			token2 = "bg-refusal-token-2"
		)
		f := newFixture(t, "bg", "recovered-bg", token1, token2)
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{f.cfg}, nil, WithMCPAuth(f.auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer func() {
			f.closeLater()
			mgr.Close()
		}()

		// Trigger background 401 BEFORE RegisterTools is called.
		f.releaseFirst()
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
		f.acceptToken2.Store(true)
		saveManagerAuthToken(t, f.store, managerTokenRecord(f.oauth.srv.URL, f.endpoint, token2, "refresh-2"))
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
		f := newFixture(t, "bgretry", "ok-retry", token1, token2)
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{f.cfg}, nil, WithMCPAuth(f.auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer func() {
			f.closeLater()
			mgr.Close()
		}()

		f.releaseFirst()
		testwait.Until(t, "background 401 to mark conn needs_auth", func() bool {
			servers := mgr.Servers()
			return len(servers) == 1 && servers[0].Status == "needs_auth"
		})

		// First test when RegisterTools WAS called: RetryFailed after credential change must reconnect without collision.
		reg := tool.NewRegistry()
		if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
			t.Fatalf("RegisterTools = %+v", regOutcomes)
		}
		f.acceptToken2.Store(true)
		saveManagerAuthToken(t, f.store, managerTokenRecord(f.oauth.srv.URL, f.endpoint, token2, "refresh-2"))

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
		f := newFixture(t, "bgunreg", "ok-unreg", token1, token2)
		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{f.cfg}, nil, WithMCPAuth(f.auth))
		if len(outcomes) != 0 {
			t.Fatalf("NewManager outcomes = %+v", outcomes)
		}
		defer func() {
			f.closeLater()
			mgr.Close()
		}()

		f.releaseFirst()
		testwait.Until(t, "background 401 to mark conn needs_auth", func() bool {
			servers := mgr.Servers()
			return len(servers) == 1 && servers[0].Status == "needs_auth"
		})

		// RegisterTools was NOT called yet; after credential change, RetryFailed must reconnect AND register tools.
		reg := tool.NewRegistry()
		f.acceptToken2.Store(true)
		saveManagerAuthToken(t, f.store, managerTokenRecord(f.oauth.srv.URL, f.endpoint, token2, "refresh-2"))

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

func TestManager_InitialNeedsAuthDoesNotAttachFailedObserver(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const validToken = "init-needs-auth-token"

	toolsListStarted := make(chan struct{})
	secondGetInFlight := make(chan struct{})
	var toolsOnce, secondGetOnce sync.Once
	var getCount atomic.Int32
	var postSignIn atomic.Bool

	f := newOAuthSessionFixture(t, oauthSessionOptions{
		name:                 "initauth",
		reply:                "ok",
		withoutTokenEndpoint: true,
		wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
			return func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("Authorization") == "Bearer "+validToken {
						next.ServeHTTP(w, r)
						return
					}
					if postSignIn.Load() {
						managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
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
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
							return
						}
					}
					next.ServeHTTP(w, r)
				})
			}
		},
	})

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{f.cfg}, nil, WithMCPAuth(f.auth))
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

	rec := managerTokenRecord(f.oauth.srv.URL, f.endpoint, validToken, "refresh-1")
	rec.SignInID = "signin-init-recover"
	rec.SignInGeneration = 1
	saveManagerAuthToken(t, f.store, rec)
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

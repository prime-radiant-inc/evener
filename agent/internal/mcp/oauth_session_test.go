package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"primeradiant.com/evener/internal/testperm"
	"primeradiant.com/evener/internal/testwait"
)

// registerOAuthSessionRefreshRejection makes oauth reject token refreshes with
// invalid_grant.
func registerOAuthSessionRefreshRejection(oauth *managerOAuthServer) {
	oauth.handle("/token", func(w http.ResponseWriter, _ *http.Request) {
		writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
	})
}

// oauthSessionConfig returns the OAuth HTTP ServerConfig for srv.
func oauthSessionConfig(name string, srv *httptest.Server) mcpconfig.ServerConfig {
	return mcpconfig.ServerConfig{
		Name:  name,
		Type:  "http",
		URL:   srv.URL,
		OAuth: &mcpauth.Config{ClientID: managerAuthClientID},
	}
}

// oauthSessionFixture bundles the authorization server, TLS MCP echo server,
// credential store and server config shared by the OAuth session scenarios.
type oauthSessionFixture struct {
	oauth    *managerOAuthServer
	srv      *httptest.Server
	endpoint string
	store    *mcpauth.Store
	auth     *mcpauth.Authenticator
	cfg      mcpconfig.ServerConfig
}

// oauthSessionOptions configures the shared OAuth session fixture. By default
// the authorization server rejects token refresh with invalid_grant and the
// store holds one valid token record for token and refresh.
type oauthSessionOptions struct {
	// name names the MCP echo server and its ServerConfig entry.
	name  string
	reply string
	// oauth is the authorization server for scenarios that need multiple
	// issuers or pre-registered handlers. Nil creates a server and registers
	// its /token handler from tokenHandler or the default invalid_grant
	// rejection.
	oauth *managerOAuthServer
	// extraOAuthServers are additional authorization servers given metadata for
	// the same endpoint and trusted by the fixture's TLS client.
	extraOAuthServers []*managerOAuthServer
	// token and refresh seed the credential store when token is non-empty.
	token   string
	refresh string
	// configureRecord adjusts the seeded token record before it is saved.
	configureRecord func(*mcpauth.TokenRecord)
	// configureAuth runs after the store and authenticator are created and
	// before the token record is saved, so scenarios can bind their token
	// manager before the manager builds its HTTP transport.
	configureAuth func(*oauthSessionFixture)
	// storeRoot overrides the credential store directory; empty keeps the
	// newManagerAuth store under t.TempDir()/mcp-oauth.
	storeRoot string
	// tokenHandler replaces the invalid_grant /token handler on a
	// fixture-created authorization server.
	tokenHandler http.HandlerFunc
	// withoutTokenEndpoint leaves /token unregistered on a fixture-created
	// authorization server.
	withoutTokenEndpoint bool
	// withoutMetadata skips registering the /prm and authorization-server
	// metadata handlers when the scenario serves its own metadata routes.
	withoutMetadata bool
	// withoutConfig skips building the default OAuth ServerConfig when the
	// scenario builds its own configurations.
	withoutConfig bool
	// beforeMCPServer runs after the authorization servers are created and
	// before the MCP echo server is created, so scenarios can register cleanup
	// callbacks in the order their inline setup used.
	beforeMCPServer func()
	// wrap builds the middleware around the MCP echo server. Its handler runs
	// after the fixture is built, so it may read f.endpoint and other fields
	// while serving requests.
	wrap func(*oauthSessionFixture) func(http.Handler) http.Handler
}

func newOAuthSessionFixture(t *testing.T, opts oauthSessionOptions) *oauthSessionFixture {
	t.Helper()
	oauth := opts.oauth
	if oauth == nil {
		oauth = newManagerOAuthServer(t)
		switch {
		case opts.tokenHandler != nil:
			oauth.handle("/token", opts.tokenHandler)
		case !opts.withoutTokenEndpoint:
			registerOAuthSessionRefreshRejection(oauth)
		}
	}
	if opts.beforeMCPServer != nil {
		opts.beforeMCPServer()
	}
	f := &oauthSessionFixture{oauth: oauth}
	f.srv = newManagerTestMCPTLSServer(t, "http", newManagerEchoServer(opts.name, opts.reply, nil), opts.wrap(f))
	f.endpoint = managerCanonicalEndpoint(t, f.srv.URL)
	if !opts.withoutMetadata {
		oauth.serveMetadata(f.endpoint)
	}
	authServers := []*httptest.Server{oauth.srv}
	for _, extra := range opts.extraOAuthServers {
		if !opts.withoutMetadata {
			extra.serveMetadata(f.endpoint)
		}
		authServers = append(authServers, extra.srv)
	}
	authServers = append(authServers, f.srv)
	if opts.storeRoot != "" {
		store, err := mcpauth.OpenStore(opts.storeRoot)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		f.store = store
		f.auth = mcpauth.NewAuthenticator(store, newManagerTestTLSClient(t, authServers...))
	} else {
		f.store, f.auth = newManagerAuth(t, authServers...)
	}
	if opts.configureAuth != nil {
		opts.configureAuth(f)
	}
	if opts.token != "" {
		record := managerTokenRecord(oauth.srv.URL, f.endpoint, opts.token, opts.refresh)
		if opts.configureRecord != nil {
			opts.configureRecord(&record)
		}
		saveManagerAuthToken(t, f.store, record)
	}
	if !opts.withoutConfig {
		f.cfg = oauthSessionConfig(opts.name, f.srv)
	}
	return f
}

// newManagerWithRegisteredTools starts an auth-backed manager for cfg and
// registers its tools. The caller owns closing the returned manager.
func newManagerWithRegisteredTools(ctx context.Context, t *testing.T, cfg mcpconfig.ServerConfig, auth *mcpauth.Authenticator) (*Manager, *tool.Registry) {
	t.Helper()
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg}, nil, WithMCPAuth(auth))
	if len(outcomes) != 0 {
		t.Fatalf("NewManager outcomes = %+v", outcomes)
	}
	reg := tool.NewRegistry()
	if regOutcomes := mgr.RegisterTools(reg); len(regOutcomes) != 0 {
		mgr.Close()
		t.Fatalf("RegisterTools outcomes = %+v", regOutcomes)
	}
	return mgr, reg
}

// deadlineOnSignal is a context whose deadline passes when passed is closed. A
// setup limit covers connecting and the handshake too, so a short real one can run
// out before the step a test is about.
type deadlineOnSignal struct {
	context.Context
	passed <-chan struct{}
}

func (c deadlineOnSignal) Done() <-chan struct{} { return c.passed }

func (c deadlineOnSignal) Err() error {
	select {
	case <-c.passed:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func readBodyAndRestore(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, err
}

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

		testwait.Receive(t, "the loser standalone GET stream to open", getOpened)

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
		testwait.Receive(t, "the loser standalone GET stream to close", getClosed)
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

		testwait.Receive(t, "the background standalone GET refusal to reach the server", secondGetServed)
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
							_, _ = io.WriteString(w, "retry: 1\n\n")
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
	testwait.Receive(t, "the teardown DELETE for the old anonymous session", deleteObserved)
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
						// The flight marks itself abandoned before canceling the dial.
						<-dialCtx.Done()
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
				testwait.Receive(t, "the retrying caller to wait on the abandoned replacement flight", g2WaitingAbandoned)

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

func TestManager_RetryFailedToolsRegisteredCtxCancelAndInFlight(t *testing.T) {
	t.Parallel()

	t.Run("canceled ctx aborts replacement dial without stamping backoff", func(t *testing.T) {
		t.Parallel()
		ctx := context.Background()
		const (
			token1 = "retry-cancel-token-1"
			token2 = "retry-cancel-token-2"
		)
		var activeToken atomic.Value
		activeToken.Store(token1)
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:    "retrycancel",
			reply:   "ok",
			token:   token1,
			refresh: "refresh-1",
			configureRecord: func(rec *mcpauth.TokenRecord) {
				rec.SignInID = "signin-rc-1"
				rec.SignInGeneration = 1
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
		oauth, endpoint, store, auth, cfg := f.oauth, f.endpoint, f.store, f.auth, f.cfg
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
		var activeToken atomic.Value
		activeToken.Store(token1)
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:    "retryflight",
			reply:   "ok",
			token:   token1,
			refresh: "refresh-1",
			configureRecord: func(rec *mcpauth.TokenRecord) {
				rec.SignInID = "signin-if-1"
				rec.SignInGeneration = 1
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
		oauth, endpoint, store, auth, cfg := f.oauth, f.endpoint, f.store, f.auth, f.cfg
		dial, _, replacement := managerReplacementDial(t, cfg, auth)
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
		replacement.wait(t, "concurrent tool call did not start replacement dial")
		close(releaseFP)

		select {
		case <-retryWaiting:
		case <-time.After(5 * time.Second):
			t.Fatal("RetryFailed did not wait on in-flight replacement")
		}
		replacement.releaseHold()

		if callErr := <-callErrCh; callErr != nil {
			t.Fatalf("concurrent tool call failed: %v", callErr)
		}
		if retryOutcomes := <-retryOutcomesCh; len(retryOutcomes) != 0 {
			t.Fatalf("RetryFailed returned stale error while replacement succeeded: %+v", retryOutcomes)
		}
	})
}

func TestManager_RetryFailedDoesNotRecoverClosedConnection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var dialCount atomic.Int32
	dialHold := newManagerHold(t)

	dial := func(dialCtx context.Context) (mcpsdk.Transport, error) {
		if dialCount.Add(1) == 1 {
			return nil, errors.New("initial server offline")
		}
		if !dialHold.holdContext(dialCtx) {
			return nil, dialCtx.Err()
		}
		return newManagerRunningEchoTransport("closing", "ok"), nil
	}

	cfg := mcpconfig.ServerConfig{Name: "closing", Type: "stdio"}
	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{cfg},
		[]func(context.Context) (mcpsdk.Transport, error){dial})
	if len(outcomes) != 1 {
		t.Fatalf("NewManager outcomes = %+v, want 1", outcomes)
	}
	defer mgr.Close()
	defer dialHold.releaseHold()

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

	dialHold.wait(t, "RetryFailed never started dial #2")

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
	dialHold.releaseHold()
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

func TestManager_RetryFailedSwapClearsStaleLastErr(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const (
		token1 = "swap-clear-token-1"
		token2 = "swap-clear-token-2"
	)
	var activeToken atomic.Value
	activeToken.Store(token1)
	f := newOAuthSessionFixture(t, oauthSessionOptions{
		name:    "swapclear",
		reply:   "ok",
		token:   token1,
		refresh: "refresh-1",
		configureRecord: func(record *mcpauth.TokenRecord) {
			record.SignInID = "signin-sc-1"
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

	mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{f.cfg}, nil, WithMCPAuth(f.auth))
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
	rec2 := managerTokenRecord(f.oauth.srv.URL, f.endpoint, token2, "refresh-2")
	rec2.SignInID = "signin-sc-2"
	rec2.SignInGeneration = 2
	saveManagerAuthToken(t, f.store, rec2)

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
	dialBHold := newManagerHold(t)

	dialA := func(context.Context) (mcpsdk.Transport, error) {
		if dialACount.Add(1) == 1 {
			return nil, errors.New("initial A offline")
		}
		return newManagerRunningEchoTransport("servera", "ok-a"), nil
	}
	dialB := func(dialCtx context.Context) (mcpsdk.Transport, error) {
		if dialBCount.Add(1) == 1 {
			return nil, errors.New("initial B offline")
		}
		if !dialBHold.holdContext(dialCtx) {
			return nil, dialCtx.Err()
		}
		return newManagerRunningEchoTransport("serverb", "ok-b"), nil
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
	defer dialBHold.releaseHold()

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

	dialBHold.wait(t, "serverb dial #2 never started")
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

	dialBHold.releaseHold()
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
			return newManagerRunningEchoTransport("postcommit", "ok-postcommit"), nil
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

		teardown := newManagerHold(t)
		defer teardown.releaseHold()
		mgr.conns[0].mu.Lock()
		mgr.conns[0].authObserver = &authRefusalObserver{
			onFence: teardown.hold,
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

		teardown.wait(t, "commit never reached old-observer teardown")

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

		teardown.releaseHold()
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
			return newManagerRunningEchoTransport("stranded", "ok-stranded"), nil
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

		teardown := newManagerHold(t)
		defer teardown.releaseHold()
		mgr.conns[0].mu.Lock()
		mgr.conns[0].authObserver = &authRefusalObserver{
			onFence: teardown.hold,
		}
		mgr.conns[0].mu.Unlock()

		retryCtx, cancelRetry := context.WithCancel(ctx)
		defer cancelRetry()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = mgr.RetryFailed(retryCtx, reg)
		}()

		<-teardown.entered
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
		teardown.releaseHold()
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

	testwait.Receive(t, "the standalone GET stream to open", firstGETOpen)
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
		testwait.Receive(t, "the background standalone GET reconnect to reach the server", secondGetServed)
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
		root := t.TempDir()
		var chPath string
		var rejectCall atomic.Bool
		var blockOnce sync.Once
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:                 "scoperr",
			reply:                "ok",
			token:                token,
			refresh:              "refresh-1",
			withoutTokenEndpoint: true,
			storeRoot:            root,
			configureRecord: func(record *mcpauth.TokenRecord) {
				record.SignInID = "signin-scope-err"
			},
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						method := readManagerJSONRPCMethod(r)
						if r.Header.Get("Authorization") != "Bearer "+token {
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
							return
						}
						if method == "tools/call" && rejectCall.Load() {
							blockOnce.Do(func() {
								_ = os.Remove(chPath)
								_ = os.MkdirAll(chPath, 0o700)
							})
							w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+f.oauth.prmURL()+`", error="insufficient_scope", scope="files:write"`)
							w.WriteHeader(http.StatusForbidden)
							return
						}
						next.ServeHTTP(w, r)
					})
				}
			},
		})
		chPath = filepath.Join(root, "challenges", mcpauth.EndpointKey(f.endpoint)+".json")
		mgr, reg := newManagerWithRegisteredTools(ctx, t, f.cfg, f.auth)
		defer mgr.Close()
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
		var rejectCall atomic.Bool
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:                 "scopelock",
			reply:                "ok",
			token:                token,
			refresh:              "refresh-1",
			withoutTokenEndpoint: true,
			configureRecord: func(record *mcpauth.TokenRecord) {
				record.SignInID = "signin-scope-lock"
			},
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						method := readManagerJSONRPCMethod(r)
						if r.Header.Get("Authorization") != "Bearer "+token {
							managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
							return
						}
						if method == "tools/call" && rejectCall.Load() {
							w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+f.oauth.prmURL()+`", error="insufficient_scope", scope="files:admin"`)
							w.WriteHeader(http.StatusForbidden)
							return
						}
						next.ServeHTTP(w, r)
					})
				}
			},
		})
		f.auth.Manager = mcpauth.NewTokenManager(f.store, mcpauth.ManagerOptions{
			HTTPClient:      f.auth.HTTPClient,
			LockWaitTimeout: 40 * time.Millisecond,
		})
		mgr, reg := newManagerWithRegisteredTools(ctx, t, f.cfg, f.auth)
		defer mgr.Close()

		holder, err := f.store.AcquireTokenLock(ctx, f.oauth.srv.URL, f.endpoint)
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

func TestManager_ExtractAuthErrorsPreservesNestedStorageFailures(t *testing.T) {
	t.Parallel()

	t.Run("extracts nested storage AuthError wrapped inside reauthRefreshError without SDK framing", func(t *testing.T) {
		t.Parallel()
		testperm.RequireUnwritableDirEnforced(t)
		ctx := context.Background()

		storeRoot := filepath.Join(t.TempDir(), "mcp-oauth")
		var tokenDir string
		f := newOAuthSessionFixture(t, oauthSessionOptions{
			name:      "nested",
			reply:     "ok",
			token:     "expired-tok",
			refresh:   "bad-refresh",
			storeRoot: storeRoot,
			tokenHandler: func(w http.ResponseWriter, _ *http.Request) {
				// Lock down tokenDir after refresh_pending was written and /token is
				// answering invalid_grant so persistReauthRequired fails with a
				// storage AuthError nested inside reauthRefreshError.Err.
				_ = os.Chmod(tokenDir, 0o500)
				writeManagerJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
			},
			configureRecord: func(record *mcpauth.TokenRecord) {
				past := time.Now().Add(-time.Hour)
				record.Expiry = &past
				record.SignInID = "signin-nested-storage"
			},
			wrap: func(f *oauthSessionFixture) func(http.Handler) http.Handler {
				return func(http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						managerAuthChallenge(w, http.StatusUnauthorized, f.oauth.prmURL(), "files:read")
					})
				}
			},
		})

		tokenDir = filepath.Join(storeRoot, "tokens", mcpauth.EndpointKey(f.endpoint))
		t.Cleanup(func() { _ = os.Chmod(tokenDir, 0o700) })

		mgr, outcomes := NewManager(ctx, []mcpconfig.ServerConfig{f.cfg}, nil, WithMCPAuth(f.auth))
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

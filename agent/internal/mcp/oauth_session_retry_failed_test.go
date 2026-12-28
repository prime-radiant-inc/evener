package mcp

import (
	"context"
	"errors"
	"net/http"
	"os"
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

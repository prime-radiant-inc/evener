package mcp

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
)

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
		requireUnwritableDirEnforced(t)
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

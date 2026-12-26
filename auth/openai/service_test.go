package openai

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/auth/openai/oaitest"
)

func TestLoginSucceedsViaCallbackPath(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 5, 7, 23, 15, 0, 0, time.UTC)
	var gotPort int

	server := &stubCallbackServer{
		redirectURI: "http://localhost:1455/auth/callback",
		waitResult:  CallbackResult{Code: "callback-code", State: "expected-state"},
	}

	svc := newTestService(now)
	svc.startCallbackServer = func(_ context.Context, _ Config, port int, _ string) (callbackServer, error) {
		gotPort = port
		return server, nil
	}
	svc.exchangeCode = func(ctx context.Context, client *http.Client, cfg Config, req TokenExchangeRequest) (TokenSet, error) {
		if req.Code != "callback-code" {
			t.Fatalf("Code = %q, want %q", req.Code, "callback-code")
		}
		if req.RedirectURI != server.redirectURI {
			t.Fatalf("RedirectURI = %q, want %q", req.RedirectURI, server.redirectURI)
		}
		if strings.TrimSpace(req.CodeVerifier) == "" {
			t.Fatal("CodeVerifier = empty, want generated verifier")
		}
		return TokenSet{
			AccessToken:  "access-token",
			RefreshToken: "refresh-token",
			IDToken: testJWT(t, map[string]any{
				"email":        "user@example.com",
				"account_id":   "acct_123",
				"workspace_id": "ws_123",
			}),
			TokenType: "Bearer",
			Scope:     "openid profile email offline_access",
			Expiry:    now.Add(time.Hour),
		}, nil
	}

	status, err := svc.Login(context.Background(), stateDir, "openai")
	if err != nil {
		t.Fatalf("Login() error = %v", err)
	}
	if !status.SignedIn {
		t.Fatal("SignedIn = false, want true")
	}
	if status.Source != AuthSourceOAuth {
		t.Fatalf("Source = %q, want %q", status.Source, AuthSourceOAuth)
	}
	if status.Email != "user@example.com" {
		t.Fatalf("Email = %q, want %q", status.Email, "user@example.com")
	}
	if gotPort != DefaultCallbackPort {
		t.Fatalf("callback port = %d, want %d", gotPort, DefaultCallbackPort)
	}

	record, err := LoadAuth(stateDir, "openai")
	if err != nil {
		t.Fatalf("LoadAuth() error = %v", err)
	}
	if record.Email != "user@example.com" || record.AccountID != "acct_123" || record.WorkspaceID != "ws_123" {
		t.Fatalf("stored record = %+v", record)
	}
}

func TestLoginSucceedsViaManualPastebackPath(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 5, 7, 23, 20, 0, 0, time.UTC)
	var expectedState string
	var gotPort int

	server := &stubCallbackServer{
		redirectURI: "http://localhost:1455/auth/callback",
		waitErr:     context.DeadlineExceeded,
	}

	svc := newTestService(now)
	svc.startCallbackServer = func(_ context.Context, _ Config, port int, state string) (callbackServer, error) {
		expectedState = state
		gotPort = port
		return server, nil
	}
	svc.readRedirectURL = func(context.Context) (string, error) {
		return server.redirectURI + "?code=manual-code&state=" + expectedState, nil
	}
	svc.exchangeCode = func(ctx context.Context, client *http.Client, cfg Config, req TokenExchangeRequest) (TokenSet, error) {
		if req.Code != "manual-code" {
			t.Fatalf("Code = %q, want %q", req.Code, "manual-code")
		}
		return TokenSet{
			AccessToken:  "manual-access-token",
			RefreshToken: "manual-refresh-token",
			TokenType:    "Bearer",
			Scope:        "openid profile email offline_access",
			Expiry:       now.Add(2 * time.Hour),
		}, nil
	}

	status, err := svc.Login(context.Background(), stateDir, "openai")
	if err != nil {
		t.Fatalf("Login() error = %v", err)
	}
	if !status.SignedIn {
		t.Fatal("SignedIn = false, want true")
	}
	if gotPort != DefaultCallbackPort {
		t.Fatalf("callback port = %d, want %d", gotPort, DefaultCallbackPort)
	}

	record, err := LoadAuth(stateDir, "openai")
	if err != nil {
		t.Fatalf("LoadAuth() error = %v", err)
	}
	if record.AccessToken != "manual-access-token" {
		t.Fatalf("stored AccessToken = %q, want %q", record.AccessToken, "manual-access-token")
	}
}

func TestLoginManualPastebackDoesNotWaitForCallbackTimeout(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 5, 7, 23, 22, 0, 0, time.UTC)
	var expectedState string

	svc := newTestService(now)
	// The callback timeout Login must NOT wait for sits far beyond this
	// test's own deadline: a Login that waits for it can only return via the
	// watchdog ctx below, as an error. That makes the regression a hard
	// failure instead of a slow success, so no wall-clock bound is needed on
	// the correct path — an elapsed-time assertion here flaked under fleet
	// load (50ms bound, 50.4ms observed) for a path whose real duration is
	// microseconds.
	svc.cfg = Config{CallbackTimeout: time.Hour}
	svc.startCallbackServer = func(_ context.Context, _ Config, _ int, state string) (callbackServer, error) {
		expectedState = state
		return &stubCallbackServer{
			redirectURI: "http://localhost:1455/auth/callback",
			waitFunc: func(ctx context.Context) (CallbackResult, error) {
				<-ctx.Done()
				return CallbackResult{}, ctx.Err()
			},
		}, nil
	}
	svc.readRedirectURL = func(context.Context) (string, error) {
		return "http://localhost:1455/auth/callback?code=manual-code&state=" + expectedState, nil
	}
	svc.exchangeCode = func(context.Context, *http.Client, Config, TokenExchangeRequest) (TokenSet, error) {
		return TokenSet{
			AccessToken:  "manual-access-token",
			RefreshToken: "manual-refresh-token",
			TokenType:    "Bearer",
			Scope:        "openid profile email offline_access",
			Expiry:       now.Add(time.Hour),
		}, nil
	}

	// Watchdog, not a performance bound: correct Login returns via the
	// pasteback in microseconds; a Login that waits for the hour-long
	// callback timeout hits this deadline and fails on err instead.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	status, err := svc.Login(ctx, stateDir, "openai")
	if err != nil {
		t.Fatalf("Login() error = %v, want manual fallback without waiting for callback timeout", err)
	}
	if !status.SignedIn {
		t.Fatal("SignedIn = false, want true")
	}
}

func TestLoginBrowserOpenFailureIsNonFatal(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 5, 7, 23, 25, 0, 0, time.UTC)

	svc := newTestService(now)
	svc.openBrowser = func(string) error { return errors.New("browser unavailable") }
	svc.startCallbackServer = func(context.Context, Config, int, string) (callbackServer, error) {
		return &stubCallbackServer{
			redirectURI: "http://localhost:1455/auth/callback",
			waitResult:  CallbackResult{Code: "callback-code", State: "expected-state"},
		}, nil
	}
	svc.exchangeCode = func(context.Context, *http.Client, Config, TokenExchangeRequest) (TokenSet, error) {
		return TokenSet{
			AccessToken:  "access-token",
			RefreshToken: "refresh-token",
			TokenType:    "Bearer",
			Scope:        "openid profile email offline_access",
			Expiry:       now.Add(time.Hour),
		}, nil
	}

	if _, err := svc.Login(context.Background(), stateDir, "openai"); err != nil {
		t.Fatalf("Login() error = %v", err)
	}
}

func TestStatusSignedOutWhenNoEnvOrStoredAuth(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	svc := newTestService(time.Date(2026, 5, 7, 23, 30, 0, 0, time.UTC))

	status, err := svc.Status(t.TempDir(), "openai")
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if status.SignedIn {
		t.Fatal("SignedIn = true, want false")
	}
	if status.Source != AuthSourceSignedOut {
		t.Fatalf("Source = %q, want %q", status.Source, AuthSourceSignedOut)
	}
}

func TestStatusUsesEnvWhenNoStoredAuth(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	t.Setenv("OPENAI_API_KEY", "sk-env")
	stateDir := t.TempDir()

	svc := newTestService(time.Date(2026, 5, 7, 23, 35, 0, 0, time.UTC))
	status, err := svc.Status(stateDir, "openai")
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if !status.SignedIn {
		t.Fatal("SignedIn = false, want true")
	}
	if status.Source != AuthSourceEnv {
		t.Fatalf("Source = %q, want %q", status.Source, AuthSourceEnv)
	}
}

func TestStatusPrefersStoredOAuthOverEnv(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	t.Setenv("OPENAI_API_KEY", "sk-env")
	stateDir := t.TempDir()
	if err := SaveAuth(stateDir, "openai", sampleAuthRecord()); err != nil {
		t.Fatalf("SaveAuth() error = %v", err)
	}

	svc := newTestService(time.Date(2026, 5, 7, 23, 35, 0, 0, time.UTC))
	status, err := svc.Status(stateDir, "openai")
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if !status.SignedIn {
		t.Fatal("SignedIn = false, want true")
	}
	if status.Source != AuthSourceOAuth {
		t.Fatalf("Source = %q, want %q", status.Source, AuthSourceOAuth)
	}
}

func TestStatusReflectsStoredOAuthState(t *testing.T) {
	stateDir := t.TempDir()
	record := sampleAuthRecord()
	if err := SaveAuth(stateDir, "openai", record); err != nil {
		t.Fatalf("SaveAuth() error = %v", err)
	}

	svc := newTestService(time.Date(2026, 5, 7, 23, 40, 0, 0, time.UTC))
	status, err := svc.Status(stateDir, "openai")
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if !status.SignedIn {
		t.Fatal("SignedIn = false, want true")
	}
	if status.Source != AuthSourceOAuth {
		t.Fatalf("Source = %q, want %q", status.Source, AuthSourceOAuth)
	}
	if status.Email != record.Email {
		t.Fatalf("Email = %q, want %q", status.Email, record.Email)
	}
}

// TestStatusExpiredAccessTokenWithRefreshTokenIsRefreshableNotLoginRequired
// is the production-reachable case issue #2468 was filed for: evener openai
// status (and login/logout, which share formatOpenAIStatus) must not tell
// the user to sign in again just because the access token aged out while a
// perfectly good refresh token sits on file - ResolveRuntimeCredentials
// refreshes it on the next use.
func TestStatusExpiredAccessTokenWithRefreshTokenIsRefreshableNotLoginRequired(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 5, 7, 23, 40, 0, 0, time.UTC)
	record := sampleAuthRecord()
	record.Expiry = now.Add(-time.Minute)
	if err := SaveAuth(stateDir, "openai", record); err != nil {
		t.Fatalf("SaveAuth() error = %v", err)
	}

	svc := newTestService(now)
	status, err := svc.Status(stateDir, "openai")
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if status.NeedsLogin {
		t.Fatal("NeedsLogin = true, want false: a refresh token is on file and ResolveRuntimeCredentials refreshes it on next use")
	}
	if !status.NeedsRefresh {
		t.Fatal("NeedsRefresh = false, want true")
	}
}

// TestStatusExpiredAccessTokenWithBlankRefreshTokenNeedsLogin covers the
// other half through the same real path: a record whose refresh token is
// unusable (blank/whitespace - the same trick
// TestResolveRuntimeCredentialsBlankRefreshTokenRequiresRelogin uses to pass
// Validate while carrying nothing ResolveRuntimeCredentials can use) genuinely
// needs a fresh login once its access token expires.
func TestStatusExpiredAccessTokenWithBlankRefreshTokenNeedsLogin(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 5, 7, 23, 40, 0, 0, time.UTC)
	record := sampleAuthRecord()
	record.RefreshToken = "   "
	record.Expiry = now.Add(-time.Minute)
	if err := SaveAuth(stateDir, "openai", record); err != nil {
		t.Fatalf("SaveAuth() error = %v", err)
	}

	svc := newTestService(now)
	status, err := svc.Status(stateDir, "openai")
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if !status.NeedsLogin {
		t.Fatal("NeedsLogin = false, want true: no usable refresh token to recover the session with")
	}
}

func TestLogoutDeletesStoredAuth(t *testing.T) {
	stateDir := t.TempDir()
	if err := SaveAuth(stateDir, "openai", sampleAuthRecord()); err != nil {
		t.Fatalf("SaveAuth() error = %v", err)
	}

	svc := newTestService(time.Date(2026, 5, 7, 23, 45, 0, 0, time.UTC))
	deleted, err := svc.Logout(stateDir, "openai")
	if err != nil {
		t.Fatalf("Logout() error = %v", err)
	}
	if !deleted {
		t.Fatal("Logout() deleted = false, want true")
	}
	if _, err := LoadAuth(stateDir, "openai"); !errors.Is(err, ErrAuthNotFound) {
		t.Fatalf("LoadAuth() error = %v, want ErrAuthNotFound", err)
	}
}

func TestRuntimeCredentialsStoredAuthWinsOverEnv(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	t.Setenv("OPENAI_API_KEY", "sk-env")
	stateDir := t.TempDir()
	record := sampleAuthRecord()
	record.AccessToken = "stored-access-token"
	if err := SaveAuth(stateDir, "openai", record); err != nil {
		t.Fatalf("SaveAuth() error = %v", err)
	}

	svc := newTestService(time.Date(2026, 5, 7, 23, 50, 0, 0, time.UTC))
	creds, err := svc.ResolveRuntimeCredentials(context.Background(), stateDir, "openai")
	if err != nil {
		t.Fatalf("ResolveRuntimeCredentials() error = %v", err)
	}
	if creds.BearerToken != "stored-access-token" {
		t.Fatalf("BearerToken = %q, want %q", creds.BearerToken, "stored-access-token")
	}
	if creds.Source != AuthSourceOAuth {
		t.Fatalf("Source = %q, want %q", creds.Source, AuthSourceOAuth)
	}
}

func TestRuntimeCredentialsFallsBackToEnvWhenNoStoredAuth(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	t.Setenv("OPENAI_API_KEY", "sk-env")
	stateDir := t.TempDir()

	svc := newTestService(time.Date(2026, 5, 7, 23, 50, 0, 0, time.UTC))
	creds, err := svc.ResolveRuntimeCredentials(context.Background(), stateDir, "openai")
	if err != nil {
		t.Fatalf("ResolveRuntimeCredentials() error = %v", err)
	}
	if creds.BearerToken != "sk-env" {
		t.Fatalf("BearerToken = %q, want %q", creds.BearerToken, "sk-env")
	}
	if creds.Source != AuthSourceEnv {
		t.Fatalf("Source = %q, want %q", creds.Source, AuthSourceEnv)
	}
}

func TestRuntimeCredentialsReturnsStoredTokenWhenFresh(t *testing.T) {
	stateDir := t.TempDir()
	record := sampleAuthRecord()
	record.AccessToken = "stored-access-token"
	record.Expiry = time.Date(2026, 5, 8, 1, 0, 0, 0, time.UTC)
	if err := SaveAuth(stateDir, "openai", record); err != nil {
		t.Fatalf("SaveAuth() error = %v", err)
	}

	svc := newTestService(time.Date(2026, 5, 7, 23, 55, 0, 0, time.UTC))
	creds, err := svc.ResolveRuntimeCredentials(context.Background(), stateDir, "openai")
	if err != nil {
		t.Fatalf("ResolveRuntimeCredentials() error = %v", err)
	}
	if creds.BearerToken != "stored-access-token" {
		t.Fatalf("BearerToken = %q, want %q", creds.BearerToken, "stored-access-token")
	}
	if creds.Source != AuthSourceOAuth {
		t.Fatalf("Source = %q, want %q", creds.Source, AuthSourceOAuth)
	}
}

func TestRuntimeCredentialsRefreshesNearExpiryToken(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 5, 8, 0, 0, 0, 0, time.UTC)
	record := sampleAuthRecord()
	record.AccessToken = "stale-access-token"
	record.RefreshToken = "refresh-token"
	record.Expiry = now.Add(2 * time.Minute)
	if err := SaveAuth(stateDir, "openai", record); err != nil {
		t.Fatalf("SaveAuth() error = %v", err)
	}

	svc := newTestService(now)
	svc.refreshToken = func(ctx context.Context, client *http.Client, cfg Config, req RefreshTokenRequest) (TokenSet, error) {
		if req.RefreshToken != "refresh-token" {
			t.Fatalf("RefreshToken = %q, want %q", req.RefreshToken, "refresh-token")
		}
		return TokenSet{
			AccessToken:  "fresh-access-token",
			RefreshToken: "",
			IDToken: testJWT(t, map[string]any{
				"email": "fresh@example.com",
			}),
			TokenType: "Bearer",
			Scope:     "openid profile email offline_access",
			Expiry:    now.Add(time.Hour),
		}, nil
	}

	creds, err := svc.ResolveRuntimeCredentials(context.Background(), stateDir, "openai")
	if err != nil {
		t.Fatalf("ResolveRuntimeCredentials() error = %v", err)
	}
	if creds.BearerToken != "fresh-access-token" {
		t.Fatalf("BearerToken = %q, want %q", creds.BearerToken, "fresh-access-token")
	}

	record, err = LoadAuth(stateDir, "openai")
	if err != nil {
		t.Fatalf("LoadAuth() error = %v", err)
	}
	if record.AccessToken != "fresh-access-token" {
		t.Fatalf("stored AccessToken = %q, want %q", record.AccessToken, "fresh-access-token")
	}
	if record.RefreshToken != "refresh-token" {
		t.Fatalf("stored RefreshToken = %q, want preserved refresh token", record.RefreshToken)
	}
	if record.Email != "fresh@example.com" {
		t.Fatalf("stored Email = %q, want %q", record.Email, "fresh@example.com")
	}
}

func TestRuntimeCredentialsRefreshFailureRequiresRelogin(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 5, 8, 0, 5, 0, 0, time.UTC)
	record := sampleAuthRecord()
	record.Expiry = now.Add(time.Minute)
	if err := SaveAuth(stateDir, "openai", record); err != nil {
		t.Fatalf("SaveAuth() error = %v", err)
	}

	svc := newTestService(now)
	svc.refreshToken = func(context.Context, *http.Client, Config, RefreshTokenRequest) (TokenSet, error) {
		return TokenSet{}, errors.New("token endpoint returned status 400: invalid_grant")
	}

	_, err := svc.ResolveRuntimeCredentials(context.Background(), stateDir, "openai")
	if !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("ResolveRuntimeCredentials() error = %v, want ErrLoginRequired", err)
	}
}

// TestRuntimeCredentialsNoStoredAuthUnwrapsToErrAuthNotFound verifies that with
// no stored auth and no env key, the login-required error stays errors.Is
// reachable to BOTH ErrLoginRequired and its ErrAuthNotFound cause (the %w
// wrapping), so callers like the openai env-adapter factory can match either.
func TestRuntimeCredentialsNoStoredAuthUnwrapsToErrAuthNotFound(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("OPENAI_API_KEY", "")
	svc := newTestService(time.Date(2026, 5, 8, 0, 0, 0, 0, time.UTC))

	_, err := svc.ResolveRuntimeCredentials(context.Background(), stateDir, "openai")
	if !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("ResolveRuntimeCredentials() error = %v, want ErrLoginRequired", err)
	}
	if !errors.Is(err, ErrAuthNotFound) {
		t.Fatalf("ResolveRuntimeCredentials() error = %v, want errors.Is ErrAuthNotFound (the %%w cause)", err)
	}
}

func TestRuntimeCredentialsTransientRefreshFailureDoesNotRequireRelogin(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 5, 8, 0, 10, 0, 0, time.UTC)
	record := sampleAuthRecord()
	record.Expiry = now.Add(time.Minute)
	if err := SaveAuth(stateDir, "openai", record); err != nil {
		t.Fatalf("SaveAuth() error = %v", err)
	}

	svc := newTestService(now)
	svc.refreshToken = func(context.Context, *http.Client, Config, RefreshTokenRequest) (TokenSet, error) {
		return TokenSet{}, errors.New("token endpoint returned status 503")
	}

	_, err := svc.ResolveRuntimeCredentials(context.Background(), stateDir, "openai")
	if err == nil {
		t.Fatal("ResolveRuntimeCredentials() error = nil, want error")
	}
	if errors.Is(err, ErrLoginRequired) {
		t.Fatalf("ResolveRuntimeCredentials() error = %v, should not require re-login", err)
	}
}

// TestResolveRuntimeCredentialsRefreshGuardReappliedToRereadRecord pins the
// other #2370 review finding: the blank-refresh-token guard must hold for the
// record re-read under the lock, not only for the record loaded before it. The
// first now lookup happens after the outer load and before the re-read, so it
// is where the test simulates a concurrent writer replacing the record with one
// that is still near expiry but carries no usable refresh token.
func TestResolveRuntimeCredentialsRefreshGuardReappliedToRereadRecord(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 5, 8, 0, 0, 0, 0, time.UTC)
	stale := sampleAuthRecord()
	stale.Expiry = now.Add(time.Minute)
	if err := SaveAuth(stateDir, "openai", stale); err != nil {
		t.Fatalf("SaveAuth() error = %v", err)
	}

	svc := newTestService(now)
	var rewrite sync.Once
	svc.now = func() time.Time {
		rewrite.Do(func() {
			replaced := sampleAuthRecord()
			replaced.Expiry = now.Add(time.Minute)
			replaced.RefreshToken = "   "
			if err := SaveAuth(stateDir, "openai", replaced); err != nil {
				t.Fatalf("SaveAuth(replaced) error = %v", err)
			}
		})
		return now
	}
	var redemptions atomic.Int32
	svc.refreshToken = func(context.Context, *http.Client, Config, RefreshTokenRequest) (TokenSet, error) {
		redemptions.Add(1)
		return TokenSet{}, nil
	}

	_, err := svc.ResolveRuntimeCredentials(context.Background(), stateDir, "openai")
	if !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("ResolveRuntimeCredentials() error = %v, want ErrLoginRequired", err)
	}
	if got := redemptions.Load(); got != 0 {
		t.Fatalf("refresh redemptions = %d, want 0: an unusable re-read refresh token must not be redeemed", got)
	}
}

// TestResolveRuntimeCredentialsRefreshLockHonorsCancellation pins the review
// finding on #2370's per-record lock: a caller canceled while another refresh
// holds the record must return promptly with its context error instead of
// blocking behind the in-flight refresh and later handing back credentials it
// no longer wants. The owner holds the lock open until the test releases it, so
// the canceled caller's outcome cannot be confused with a completed refresh.
func TestResolveRuntimeCredentialsRefreshLockHonorsCancellation(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 5, 8, 0, 0, 0, 0, time.UTC)
	stale := sampleAuthRecord()
	stale.AccessToken = "stale-access-token"
	stale.RefreshToken = "refresh-token"
	stale.Expiry = now.Add(time.Minute)
	if err := SaveAuth(stateDir, "openai", stale); err != nil {
		t.Fatalf("SaveAuth() error = %v", err)
	}

	ownerStarted := make(chan struct{})
	releaseOwner := make(chan struct{})
	secondLoaded := make(chan struct{})
	var redemptions atomic.Int32

	transport := func(context.Context, *http.Client, Config, RefreshTokenRequest) (TokenSet, error) {
		if redemptions.Add(1) == 1 {
			close(ownerStarted)
			<-releaseOwner
		}
		return TokenSet{
			AccessToken:  "fresh-access-token",
			RefreshToken: "refresh-token-2",
			TokenType:    "Bearer",
			Scope:        "openid profile email offline_access",
			Expiry:       now.Add(time.Hour),
		}, nil
	}

	owner := newTestService(now)
	owner.refreshToken = transport

	second := newTestService(now)
	second.refreshToken = transport
	second.now = func() time.Time {
		select {
		case <-secondLoaded:
		default:
			close(secondLoaded)
		}
		return now
	}

	type result struct {
		creds RuntimeCredentials
		err   error
	}
	ownerResult := make(chan result, 1)
	secondResult := make(chan result, 1)

	go func() {
		creds, err := owner.ResolveRuntimeCredentials(context.Background(), stateDir, "openai")
		ownerResult <- result{creds, err}
	}()
	select {
	case <-ownerStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("owner never reached the refresh transport")
	}

	secondCtx, cancelSecond := context.WithCancel(context.Background())
	defer cancelSecond()
	go func() {
		creds, err := second.ResolveRuntimeCredentials(secondCtx, stateDir, "openai")
		secondResult <- result{creds, err}
	}()
	select {
	case <-secondLoaded:
	case <-time.After(10 * time.Second):
		t.Fatal("second caller never loaded the stale record")
	}
	cancelSecond()

	select {
	case r := <-secondResult:
		if !errors.Is(r.err, context.Canceled) {
			t.Fatalf("canceled caller error = %v, want context.Canceled", r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("canceled caller did not return after its context was canceled")
	}

	close(releaseOwner)
	select {
	case r := <-ownerResult:
		if r.err != nil {
			t.Fatalf("owner ResolveRuntimeCredentials() error = %v", r.err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the owner result")
	}

	if got := redemptions.Load(); got != 1 {
		t.Fatalf("refresh redemptions = %d, want 1: the canceled caller must not redeem", got)
	}
}

// TestResolveRuntimeCredentialsCoalescesConcurrentRefresh pins issue #2370:
// when two callers observe the same near-expiry record, only one redemption of
// the rotating refresh token may happen, and both must observe the persisted
// rotation. The owner's refresh transport is held open until the test knows the
// second caller has loaded the stale record, so the two calls overlap
// deterministically without a wall-clock sleep. The second caller's first now
// lookup happens only after its load, so closing secondLoaded proves it read
// the pre-rotation record while the owner is still redeeming.
func TestResolveRuntimeCredentialsCoalescesConcurrentRefresh(t *testing.T) {
	stateDir := t.TempDir()
	now := time.Date(2026, 5, 8, 0, 0, 0, 0, time.UTC)
	stale := sampleAuthRecord()
	stale.AccessToken = "stale-access-token"
	stale.RefreshToken = "refresh-token"
	stale.Expiry = now.Add(time.Minute)
	if err := SaveAuth(stateDir, "openai", stale); err != nil {
		t.Fatalf("SaveAuth() error = %v", err)
	}

	ownerStarted := make(chan struct{})
	releaseOwner := make(chan struct{})
	secondLoaded := make(chan struct{})
	var redemptions atomic.Int32

	transport := func(context.Context, *http.Client, Config, RefreshTokenRequest) (TokenSet, error) {
		if redemptions.Add(1) == 1 {
			close(ownerStarted)
			<-releaseOwner
		}
		return TokenSet{
			AccessToken:  "fresh-access-token",
			RefreshToken: "refresh-token-2",
			TokenType:    "Bearer",
			Scope:        "openid profile email offline_access",
			Expiry:       now.Add(time.Hour),
		}, nil
	}

	owner := newTestService(now)
	owner.refreshToken = transport

	second := newTestService(now)
	second.refreshToken = transport
	second.now = func() time.Time {
		select {
		case <-secondLoaded:
		default:
			close(secondLoaded)
		}
		return now
	}

	type result struct {
		creds RuntimeCredentials
		err   error
	}
	results := make(chan result, 2)
	ctx := context.Background()

	go func() {
		creds, err := owner.ResolveRuntimeCredentials(ctx, stateDir, "openai")
		results <- result{creds, err}
	}()
	select {
	case <-ownerStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("owner never reached the refresh transport")
	}

	go func() {
		creds, err := second.ResolveRuntimeCredentials(ctx, stateDir, "openai")
		results <- result{creds, err}
	}()
	select {
	case <-secondLoaded:
	case <-time.After(10 * time.Second):
		t.Fatal("second caller never loaded the stale record")
	}
	close(releaseOwner)

	for range 2 {
		select {
		case r := <-results:
			if r.err != nil {
				t.Fatalf("ResolveRuntimeCredentials() error = %v", r.err)
			}
			if r.creds.BearerToken != "fresh-access-token" {
				t.Fatalf("BearerToken = %q, want %q", r.creds.BearerToken, "fresh-access-token")
			}
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for a ResolveRuntimeCredentials result")
		}
	}

	if got := redemptions.Load(); got != 1 {
		t.Fatalf("refresh redemptions = %d, want 1: concurrent callers must not each redeem the rotating refresh token", got)
	}
	persisted, err := LoadAuth(stateDir, "openai")
	if err != nil {
		t.Fatalf("LoadAuth() error = %v", err)
	}
	if persisted.RefreshToken != "refresh-token-2" {
		t.Fatalf("persisted RefreshToken = %q, want the newest rotation %q", persisted.RefreshToken, "refresh-token-2")
	}
}

func TestNewServiceAppliesDefaultHTTPTimeoutForPartialConfig(t *testing.T) {
	svc := NewService(Config{ClientID: "client-id"}, nil)
	if svc.client == nil {
		t.Fatal("client = nil")
	}
	if svc.client.Timeout != DefaultConfig().HTTPTimeout {
		t.Fatalf("client timeout = %v, want %v", svc.client.Timeout, DefaultConfig().HTTPTimeout)
	}
}

func TestLoginSuccessPaths(t *testing.T) {
	callbackNow := time.Date(2026, 5, 7, 23, 15, 0, 0, time.UTC)
	manualNow := time.Date(2026, 5, 7, 23, 20, 0, 0, time.UTC)
	browserFailureNow := time.Date(2026, 5, 7, 23, 25, 0, 0, time.UTC)
	const redirectURI = "http://localhost:1455/auth/callback"
	callbackResult := CallbackResult{Code: "callback-code", State: "expected-state"}
	callbackTokens := TokenSet{
		AccessToken:  "access-token",
		RefreshToken: "refresh-token",
		IDToken: testJWT(t, map[string]any{
			"email":        "user@example.com",
			"account_id":   "acct_123",
			"workspace_id": "ws_123",
		}),
		TokenType: "Bearer",
		Scope:     "openid profile email offline_access",
		Expiry:    callbackNow.Add(time.Hour),
	}
	browserFailureTokens := TokenSet{
		AccessToken:  "access-token",
		RefreshToken: "refresh-token",
		TokenType:    "Bearer",
		Scope:        "openid profile email offline_access",
		Expiry:       browserFailureNow.Add(time.Hour),
	}
	tests := []struct {
		name             string
		now              time.Time
		waitResult       CallbackResult
		waitErr          error
		openBrowserErr   error
		manualCode       string
		wantExchangeCode string
		checkExchangeURI bool
		exchange         TokenSet
		check            func(t *testing.T, status AuthStatus, gotPort int, stateDir string)
	}{
		{
			name:             "callback path",
			now:              callbackNow,
			waitResult:       callbackResult,
			wantExchangeCode: "callback-code",
			checkExchangeURI: true,
			exchange:         callbackTokens,
			check: func(t *testing.T, status AuthStatus, gotPort int, stateDir string) {
				if !status.SignedIn {
					t.Fatal("SignedIn = false, want true")
				}
				if status.Source != AuthSourceOAuth {
					t.Fatalf("Source = %q, want %q", status.Source, AuthSourceOAuth)
				}
				if status.Email != "user@example.com" {
					t.Fatalf("Email = %q, want %q", status.Email, "user@example.com")
				}
				if gotPort != DefaultCallbackPort {
					t.Fatalf("callback port = %d, want %d", gotPort, DefaultCallbackPort)
				}
				record, err := LoadAuth(stateDir, "openai")
				if err != nil {
					t.Fatalf("LoadAuth() error = %v", err)
				}
				if record.Email != "user@example.com" || record.AccountID != "acct_123" || record.WorkspaceID != "ws_123" {
					t.Fatalf("stored record = %+v", record)
				}
			},
		},
		{
			name:             "manual pasteback path",
			now:              manualNow,
			waitErr:          context.DeadlineExceeded,
			manualCode:       "manual-code",
			wantExchangeCode: "manual-code",
			exchange: TokenSet{
				AccessToken:  "manual-access-token",
				RefreshToken: "manual-refresh-token",
				TokenType:    "Bearer",
				Scope:        "openid profile email offline_access",
				Expiry:       manualNow.Add(2 * time.Hour),
			},
			check: func(t *testing.T, status AuthStatus, gotPort int, stateDir string) {
				if !status.SignedIn {
					t.Fatal("SignedIn = false, want true")
				}
				if gotPort != DefaultCallbackPort {
					t.Fatalf("callback port = %d, want %d", gotPort, DefaultCallbackPort)
				}
				record, err := LoadAuth(stateDir, "openai")
				if err != nil {
					t.Fatalf("LoadAuth() error = %v", err)
				}
				if record.AccessToken != "manual-access-token" {
					t.Fatalf("stored AccessToken = %q, want %q", record.AccessToken, "manual-access-token")
				}
			},
		},
		{
			name:           "browser open failure is non-fatal",
			now:            browserFailureNow,
			waitResult:     callbackResult,
			openBrowserErr: errors.New("browser unavailable"),
			exchange:       browserFailureTokens,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stateDir := t.TempDir()
			var expectedState string
			var gotPort int
			server := &stubCallbackServer{
				redirectURI: redirectURI,
				waitResult:  tt.waitResult,
				waitErr:     tt.waitErr,
			}

			svc := newTestService(tt.now)
			if tt.openBrowserErr != nil {
				svc.openBrowser = func(string) error { return tt.openBrowserErr }
			}
			svc.startCallbackServer = func(_ context.Context, _ Config, port int, state string) (callbackServer, error) {
				expectedState = state
				gotPort = port
				return server, nil
			}
			if tt.manualCode != "" {
				svc.readRedirectURL = func(context.Context) (string, error) {
					return server.redirectURI + "?code=" + tt.manualCode + "&state=" + expectedState, nil
				}
			}
			svc.exchangeCode = func(ctx context.Context, client *http.Client, cfg Config, req TokenExchangeRequest) (TokenSet, error) {
				if tt.wantExchangeCode != "" && req.Code != tt.wantExchangeCode {
					t.Fatalf("Code = %q, want %q", req.Code, tt.wantExchangeCode)
				}
				if tt.checkExchangeURI {
					if req.RedirectURI != server.redirectURI {
						t.Fatalf("RedirectURI = %q, want %q", req.RedirectURI, server.redirectURI)
					}
					if strings.TrimSpace(req.CodeVerifier) == "" {
						t.Fatal("CodeVerifier = empty, want generated verifier")
					}
				}
				return tt.exchange, nil
			}

			status, err := svc.Login(context.Background(), stateDir, "openai")
			if err != nil {
				t.Fatalf("Login() error = %v", err)
			}
			if tt.check != nil {
				tt.check(t, status, gotPort, stateDir)
			}
		})
	}
}

func TestStatusReportsAuthSourceAndExpiry(t *testing.T) {
	now := time.Date(2026, 5, 7, 23, 40, 0, 0, time.UTC)
	tests := []struct {
		name   string
		envKey string
		record func() AuthRecord
		check  func(t *testing.T, status AuthStatus)
	}{
		{
			name: "signed out without env or stored auth",
			check: func(t *testing.T, status AuthStatus) {
				if status.SignedIn {
					t.Fatal("SignedIn = true, want false")
				}
				if status.Source != AuthSourceSignedOut {
					t.Fatalf("Source = %q, want %q", status.Source, AuthSourceSignedOut)
				}
			},
		},
		{
			name:   "env key without stored auth",
			envKey: "sk-env",
			check: func(t *testing.T, status AuthStatus) {
				if !status.SignedIn {
					t.Fatal("SignedIn = false, want true")
				}
				if status.Source != AuthSourceEnv {
					t.Fatalf("Source = %q, want %q", status.Source, AuthSourceEnv)
				}
			},
		},
		{
			name:   "stored oauth takes precedence over env key",
			envKey: "sk-env",
			record: func() AuthRecord { return sampleAuthRecord() },
			check: func(t *testing.T, status AuthStatus) {
				if !status.SignedIn {
					t.Fatal("SignedIn = false, want true")
				}
				if status.Source != AuthSourceOAuth {
					t.Fatalf("Source = %q, want %q", status.Source, AuthSourceOAuth)
				}
			},
		},
		{
			name:   "stored oauth reports email",
			record: func() AuthRecord { return sampleAuthRecord() },
			check: func(t *testing.T, status AuthStatus) {
				if !status.SignedIn {
					t.Fatal("SignedIn = false, want true")
				}
				if status.Source != AuthSourceOAuth {
					t.Fatalf("Source = %q, want %q", status.Source, AuthSourceOAuth)
				}
				if status.Email != "user@example.com" {
					t.Fatalf("Email = %q, want %q", status.Email, "user@example.com")
				}
			},
		},
		{
			name: "expired access token with refresh token is refreshable",
			record: func() AuthRecord {
				record := sampleAuthRecord()
				record.Expiry = now.Add(-time.Minute)
				return record
			},
			check: func(t *testing.T, status AuthStatus) {
				if status.NeedsLogin {
					t.Fatal("NeedsLogin = true, want false: a refresh token is on file and ResolveRuntimeCredentials refreshes it on next use")
				}
				if !status.NeedsRefresh {
					t.Fatal("NeedsRefresh = false, want true")
				}
			},
		},
		{
			name: "expired access token with blank refresh token needs login",
			record: func() AuthRecord {
				record := sampleAuthRecord()
				record.RefreshToken = "   "
				record.Expiry = now.Add(-time.Minute)
				return record
			},
			check: func(t *testing.T, status AuthStatus) {
				if !status.NeedsLogin {
					t.Fatal("NeedsLogin = false, want true: no usable refresh token to recover the session with")
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oaitest.IsolateOpenAIAuth(t)
			if tt.envKey != "" {
				t.Setenv("OPENAI_API_KEY", tt.envKey)
			}
			stateDir := t.TempDir()
			if tt.record != nil {
				if err := SaveAuth(stateDir, "openai", tt.record()); err != nil {
					t.Fatalf("SaveAuth() error = %v", err)
				}
			}

			svc := newTestService(now)
			status, err := svc.Status(stateDir, "openai")
			if err != nil {
				t.Fatalf("Status() error = %v", err)
			}
			tt.check(t, status)
		})
	}
}

func TestRuntimeCredentialsResolvesFromStoreOrEnv(t *testing.T) {
	now := time.Date(2026, 5, 7, 23, 50, 0, 0, time.UTC)
	tests := []struct {
		name       string
		envKey     string
		record     func() AuthRecord
		wantBearer string
		wantSource string
	}{
		{
			name:   "stored oauth wins over env key",
			envKey: "sk-env",
			record: func() AuthRecord {
				record := sampleAuthRecord()
				record.AccessToken = "stored-access-token"
				return record
			},
			wantBearer: "stored-access-token",
			wantSource: AuthSourceOAuth,
		},
		{
			name:       "env key when no stored auth",
			envKey:     "sk-env",
			wantBearer: "sk-env",
			wantSource: AuthSourceEnv,
		},
		{
			name: "fresh stored token",
			record: func() AuthRecord {
				record := sampleAuthRecord()
				record.AccessToken = "stored-access-token"
				record.Expiry = time.Date(2026, 5, 8, 1, 0, 0, 0, time.UTC)
				return record
			},
			wantBearer: "stored-access-token",
			wantSource: AuthSourceOAuth,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oaitest.IsolateOpenAIAuth(t)
			if tt.envKey != "" {
				t.Setenv("OPENAI_API_KEY", tt.envKey)
			}
			stateDir := t.TempDir()
			if tt.record != nil {
				if err := SaveAuth(stateDir, "openai", tt.record()); err != nil {
					t.Fatalf("SaveAuth() error = %v", err)
				}
			}

			svc := newTestService(now)
			creds, err := svc.ResolveRuntimeCredentials(context.Background(), stateDir, "openai")
			if err != nil {
				t.Fatalf("ResolveRuntimeCredentials() error = %v", err)
			}
			if creds.BearerToken != tt.wantBearer {
				t.Fatalf("BearerToken = %q, want %q", creds.BearerToken, tt.wantBearer)
			}
			if creds.Source != tt.wantSource {
				t.Fatalf("Source = %q, want %q", creds.Source, tt.wantSource)
			}
		})
	}
}

func newTestService(now time.Time) *Service {
	tokens := TokenSet{
		AccessToken:  "access-token",
		RefreshToken: "refresh-token",
		TokenType:    "Bearer",
		Scope:        "openid profile email offline_access",
		Expiry:       now.Add(time.Hour),
	}

	return &Service{
		cfg: DefaultConfig(),
		client: &http.Client{
			Timeout: time.Second,
		},
		now:         func() time.Time { return now },
		openBrowser: func(string) error { return nil },
		readRedirectURL: func(ctx context.Context) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		},
		startCallbackServer: func(context.Context, Config, int, string) (callbackServer, error) {
			return &stubCallbackServer{
				redirectURI: "http://localhost:1455/auth/callback",
				waitResult:  CallbackResult{Code: "callback-code", State: "expected-state"},
			}, nil
		},
		exchangeCode: func(context.Context, *http.Client, Config, TokenExchangeRequest) (TokenSet, error) {
			return tokens, nil
		},
		refreshToken: func(context.Context, *http.Client, Config, RefreshTokenRequest) (TokenSet, error) {
			return TokenSet{}, errors.New("unexpected refresh")
		},
	}
}

type stubCallbackServer struct {
	redirectURI string
	waitResult  CallbackResult
	waitErr     error
	waitFunc    func(context.Context) (CallbackResult, error)
	closed      bool
}

func (s *stubCallbackServer) RedirectURI() string {
	return s.redirectURI
}

func (s *stubCallbackServer) Wait(ctx context.Context) (CallbackResult, error) {
	if s.waitFunc != nil {
		return s.waitFunc(ctx)
	}
	return s.waitResult, s.waitErr
}

func (s *stubCallbackServer) Close() error {
	s.closed = true
	return nil
}

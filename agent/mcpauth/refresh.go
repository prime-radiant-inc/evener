package mcpauth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/execsupport/fsatomic"
)

const (
	defaultRefreshRequestTimeout  = 15 * time.Second
	defaultManagerLockWaitTimeout = tokenLockWaitTimeout
)

// ManagerOptions configures a TokenManager. Zero values use production
// defaults: the default HTTP client, the wall clock, a bounded refresh request
// timeout, and the bounded token lock wait.
type ManagerOptions struct {
	HTTPClient      *http.Client
	Now             func() time.Time
	RefreshTimeout  time.Duration
	LockWaitTimeout time.Duration
}

// TokenManager owns locked credential refresh, scope updates, lock-free status
// summaries, and logout against a Store.
type TokenManager struct {
	Store           *Store
	httpClient      *http.Client
	now             func() time.Time
	refreshTimeout  time.Duration
	lockWaitTimeout time.Duration
}

// NewTokenManager constructs a TokenManager over store with opts.
func NewTokenManager(store *Store, opts ManagerOptions) *TokenManager {
	return &TokenManager{
		Store:           store,
		httpClient:      opts.HTTPClient,
		now:             opts.Now,
		refreshTimeout:  opts.RefreshTimeout,
		lockWaitTimeout: opts.LockWaitTimeout,
	}
}

func waitGroupContext(ctx context.Context, wg *sync.WaitGroup) error {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *TokenManager) requireStore() (*Store, error) {
	if m == nil || m.Store == nil {
		return nil, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "credential store is required",
		}
	}
	return m.Store, nil
}

func (m *TokenManager) client() *http.Client {
	if m != nil && m.httpClient != nil {
		return m.httpClient
	}
	return http.DefaultClient
}

func (m *TokenManager) nowTime() time.Time {
	if m != nil && m.now != nil {
		return m.now()
	}
	return time.Now()
}

func (m *TokenManager) requestTimeout() time.Duration {
	if m != nil && m.refreshTimeout > 0 {
		return m.refreshTimeout
	}
	return defaultRefreshRequestTimeout
}

func (m *TokenManager) lockTimeout() time.Duration {
	if m != nil && m.lockWaitTimeout > 0 {
		return m.lockWaitTimeout
	}
	return defaultManagerLockWaitTimeout
}

func (m *TokenManager) acquireLock(ctx context.Context, store *Store, issuer, canonicalEndpoint string) (*TokenLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, lockWaitAuthError(issuer, canonicalEndpoint, err)
	}
	waitCtx := ctx
	if timeout := m.lockTimeout(); timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	lock, err := store.AcquireTokenLock(waitCtx, issuer, canonicalEndpoint)
	if err != nil {
		return nil, lockWaitAuthError(issuer, canonicalEndpoint, err)
	}
	return lock, nil
}

func (m *TokenManager) acquireClientLock(ctx context.Context, store *Store, issuer, resource, redirectURI string) (*ClientLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, lockWaitAuthError(issuer, resource, err)
	}
	waitCtx := ctx
	if timeout := m.lockTimeout(); timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	lock, err := store.AcquireClientLock(waitCtx, issuer, redirectURI)
	if err != nil {
		return nil, lockWaitAuthError(issuer, resource, err)
	}
	return lock, nil
}

func (m *TokenManager) acquireManualClientLock(ctx context.Context, store *Store, issuer, endpoint, redirectURI string) (*ClientLock, error) {
	if err := ctx.Err(); err != nil {
		return nil, lockWaitAuthError(issuer, endpoint, err)
	}
	waitCtx := ctx
	if timeout := m.lockTimeout(); timeout > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	lock, err := store.AcquireManualClientLock(waitCtx, issuer, endpoint, redirectURI)
	if err != nil {
		return nil, lockWaitAuthError(issuer, endpoint, err)
	}
	return lock, nil
}

func lockWaitAuthError(issuer, resource string, cause error) *AuthError {
	if errors.Is(cause, context.DeadlineExceeded) || errors.Is(cause, context.Canceled) {
		return &AuthError{
			Kind:     ErrKindTransient,
			Issuer:   issuer,
			Resource: resource,
			Message:  "token lock wait failed",
			Err:      cause,
		}
	}
	if isUnsafeStoreFileError(cause) {
		return unsafeStoreAuthError(issuer, resource, cause)
	}
	return &AuthError{
		Kind:     ErrKindConfiguration,
		Issuer:   issuer,
		Resource: resource,
		Message:  "token lock could not be acquired",
		Err:      cause,
	}
}

func unsafeStoreAuthError(issuer, resource string, cause error) *AuthError {
	return &AuthError{
		Kind:     ErrKindConfiguration,
		Issuer:   issuer,
		Resource: resource,
		Message:  "credential store file has unsafe permissions or type",
		Err:      cause,
	}
}

func challengeGenAuthError(issuer, endpoint string, cause error) *AuthError {
	if isUnsafeStoreFileError(cause) {
		return unsafeStoreAuthError(issuer, endpoint, cause)
	}
	if errors.Is(cause, context.DeadlineExceeded) || errors.Is(cause, context.Canceled) {
		return &AuthError{
			Kind:     ErrKindTransient,
			Issuer:   issuer,
			Resource: endpoint,
			Message:  "challenge state wait failed",
			Err:      cause,
		}
	}
	return storageAuthError(issuer, endpoint, "challenge generation could not be read", cause)
}

func challengeGenUpdateAuthError(endpoint string, cause error) *AuthError {
	if isUnsafeStoreFileError(cause) {
		return unsafeStoreAuthError("", endpoint, cause)
	}
	return storageAuthError("", endpoint, "challenge generation could not be updated", cause)
}

func storageAuthError(issuer, resource, message string, cause error) *AuthError {
	return &AuthError{
		Kind:     ErrKindConfiguration,
		Issuer:   issuer,
		Resource: resource,
		Message:  message,
		Err:      cause,
	}
}

func tokenLoadAuthError(issuer, resource string, cause error) *AuthError {
	if isUnsafeStoreFileError(cause) {
		return unsafeStoreAuthError(issuer, resource, cause)
	}
	return storageAuthError(issuer, resource, "stored credential could not be read", cause)
}

func configuredClientMatches(cfg Config, record TokenRecord) bool {
	return configuredClientMismatch(cfg, record) == nil
}

func configuredClientMismatch(cfg Config, record TokenRecord) *AuthError {
	if cfg.ClientID != "" {
		if cfg.ClientID == record.ClientID {
			return nil
		}
		return &AuthError{
			Kind:     ErrKindNeedsAuth,
			Issuer:   record.Issuer,
			Resource: record.Resource,
			Message:  "stored credential does not match the configured OAuth client",
		}
	}
	if cfg.ClientMetadataURL != "" && record.ClientSource != ClientSourceManual && cfg.ClientMetadataURL != record.ClientID {
		return &AuthError{
			Kind:     ErrKindNeedsAuth,
			Issuer:   record.Issuer,
			Resource: record.Resource,
			Message:  "stored credential does not match the configured OAuth client",
		}
	}
	return nil
}

type refreshOptions struct {
	checkSignIn      bool
	expectedSignInID string
	expectedGen      int64
	challengeScopes  []string
	prmScopes        []string
	onDetached       func()
}

// matchesExpectedSignIn reports whether record belongs to the same sign-in as
// (expectedSignInID, expectedGen, expectedAccessToken), requiring an exact
// access-token match for legacy records that carry neither SignInID nor
// SignInGeneration.
func matchesExpectedSignIn(record TokenRecord, expectedSignInID string, expectedGen int64, expectedAccessToken string) bool {
	if record.SignInID != expectedSignInID {
		return false
	}
	if (expectedGen > 0 || record.SignInGeneration > 0) && record.SignInGeneration != expectedGen {
		return false
	}
	if expectedSignInID == "" && expectedGen <= 0 && expectedAccessToken != "" && record.AccessToken != expectedAccessToken {
		return false
	}
	return true
}

// Refresh rotates the stored credential for (issuer, canonicalEndpoint) under
// the per-record lock. A newer token written by another holder while this
// caller waited for the lock is reused without dispatching a second request;
// when failedAccessToken is non-empty, any ok record on disk with a different
// unexpired access token is reused even if rotation completed before Refresh
// ran, while an expired newer record is refreshed.
func (m *TokenManager) Refresh(ctx context.Context, canonicalEndpoint, issuer, failedAccessToken string, cfg Config) (TokenRecord, error) {
	record, _, err := m.refresh(ctx, canonicalEndpoint, issuer, failedAccessToken, cfg, refreshOptions{})
	return record, err
}

func (m *TokenManager) refresh(ctx context.Context, canonicalEndpoint, issuer, failedAccessToken string, cfg Config, opts refreshOptions) (TokenRecord, bool, error) {
	store, err := m.requireStore()
	if err != nil {
		return TokenRecord{}, false, err
	}
	if strings.TrimSpace(issuer) == "" || strings.TrimSpace(canonicalEndpoint) == "" {
		return TokenRecord{}, false, &AuthError{
			Kind:     ErrKindConfiguration,
			Issuer:   issuer,
			Resource: canonicalEndpoint,
			Message:  "issuer and endpoint are required",
		}
	}
	if err := ValidateConfig(&cfg); err != nil {
		return TokenRecord{}, false, &AuthError{
			Kind:     ErrKindConfiguration,
			Issuer:   issuer,
			Resource: canonicalEndpoint,
			Message:  "OAuth configuration is invalid",
			Err:      err,
		}
	}

	var (
		snapshot      TokenRecord
		snapshotFound bool
	)
	if !opts.checkSignIn || failedAccessToken == "" {
		snapshot, snapshotFound, err = store.LoadToken(issuer, canonicalEndpoint)
		if err != nil {
			return TokenRecord{}, false, &AuthError{
				Kind:     ErrKindConfiguration,
				Issuer:   issuer,
				Resource: canonicalEndpoint,
				Message:  "stored credential could not be read",
				Err:      err,
			}
		}
	}
	lock, err := m.acquireLock(ctx, store, issuer, canonicalEndpoint)
	if err != nil {
		return TokenRecord{}, false, err
	}
	defer lock.Unlock()

	current, found, err := lock.Load()
	if err != nil {
		return TokenRecord{}, false, &AuthError{
			Kind:     ErrKindConfiguration,
			Issuer:   issuer,
			Resource: canonicalEndpoint,
			Message:  "stored credential could not be read",
			Err:      err,
		}
	}
	if !found {
		return TokenRecord{}, false, &AuthError{
			Kind:     ErrKindNeedsAuth,
			Issuer:   issuer,
			Resource: canonicalEndpoint,
			Message:  "no stored credential for this server",
		}
	}
	signInMatches := true
	if opts.checkSignIn {
		signInMatches = matchesExpectedSignIn(current, opts.expectedSignInID, opts.expectedGen, failedAccessToken)
	} else if !snapshotFound || !matchesExpectedSignIn(current, snapshot.SignInID, snapshot.SignInGeneration, snapshot.AccessToken) {
		signInMatches = false
	}
	if !signInMatches {
		return TokenRecord{}, false, &AuthError{
			Kind:     ErrKindNeedsAuth,
			Issuer:   issuer,
			Resource: canonicalEndpoint,
			Message:  "stored credential changed while request was in flight",
		}
	}
	if err := configuredClientMismatch(cfg, current); err != nil {
		return TokenRecord{}, false, err
	}
	switch current.State {
	case TokenStateRefreshPending:
		saveErr := m.persistReauthRequired(lock, current)
		return TokenRecord{}, false, reauthRefreshError(current, saveErr)
	case TokenStateReauthRequired:
		return TokenRecord{}, false, reauthRefreshError(current, nil)
	case TokenStateOK:
	default:
		return TokenRecord{}, false, &AuthError{
			Kind:     ErrKindConfiguration,
			Issuer:   issuer,
			Resource: current.Resource,
			Message:  "stored credential state is unsupported",
		}
	}
	if failedAccessToken != "" {
		if current.AccessToken != failedAccessToken && !tokenRecordExpired(current, m.nowTime()) {
			return current, false, nil
		}
	} else {
		if snapshotFound && tokenRecordRotated(snapshot, current) && !tokenRecordExpired(current, m.nowTime()) {
			return current, false, nil
		}
	}
	if current.RefreshToken == "" {
		saveErr := m.persistReauthRequired(lock, current)
		return TokenRecord{}, false, reauthRefreshError(current, saveErr)
	}
	clientRecord, cachedClient, expiredSecret, err := m.storedClientRecord(ctx, current, &cfg)
	if err != nil {
		return TokenRecord{}, false, err
	}
	if expiredSecret {
		saveErr := m.persistReauthRequired(lock, current)
		return TokenRecord{}, false, reauthRefreshError(current, saveErr)
	}
	clientAuth, err := ClientAuthFor(AuthServerMeta{
		Issuer:             issuer,
		TokenEndpoint:      current.TokenEndpoint,
		RevocationEndpoint: current.RevocationEndpoint,
	}, clientRecord, cfg)
	if err != nil {
		return TokenRecord{}, false, err
	}
	if clientAuthRequiresSecret(clientAuth.TokenEndpointAuthMethod) && clientAuth.ClientSecret == "" {
		saveErr := m.persistReauthRequired(lock, current)
		cause := error(&AuthError{
			Kind:     ErrKindReauthRequired,
			Issuer:   issuer,
			Resource: current.Resource,
			Message:  "token endpoint client secret is required",
		})
		if saveErr != nil {
			cause = errors.Join(cause, saveErr)
		}
		return TokenRecord{}, false, reauthRefreshError(current, cause)
	}
	scopes, err := refreshRequestScopes(current.GrantedScopes, opts.challengeScopes, opts.prmScopes, cfg)
	if err != nil {
		return TokenRecord{}, false, &AuthError{
			Kind:     ErrKindConfiguration,
			Issuer:   issuer,
			Resource: current.Resource,
			Message:  "requested scopes are invalid",
			Err:      err,
		}
	}

	if err := ctx.Err(); err != nil {
		return TokenRecord{}, false, lockWaitAuthError(issuer, current.Resource, err)
	}
	pending := current
	pending.State = TokenStateRefreshPending
	if err := lock.Save(pending); err != nil {
		if errors.Is(err, fsatomic.ErrPublished) {
			warnRecordDurability(pending)
		} else {
			return TokenRecord{}, false, storageAuthError(issuer, current.Resource, "refresh state could not be persisted", err)
		}
	}

	requestClient, tracker := trackedRefreshClient(m.client())
	requestCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.requestTimeout())
	defer cancel()
	if opts.onDetached != nil {
		opts.onDetached()
	}
	response, refreshErr := RefreshToken(requestCtx, requestClient, current.TokenEndpoint, current.Resource, current.RefreshToken, scopes, clientAuth)
	if refreshErr != nil {
		record, err := m.handleRefreshFailure(ctx, lock, current, cachedClient, tracker, refreshErr)
		return record, tracker.dispatched.Load(), err
	}
	updated, err := m.buildRefreshedRecord(current, response, scopes)
	if err != nil {
		saveErr := m.persistReauthRequired(lock, current)
		if saveErr != nil {
			err = errors.Join(err, saveErr)
		}
		return TokenRecord{}, true, reauthRefreshError(current, err)
	}
	if err := lock.Save(updated); err != nil {
		if errors.Is(err, fsatomic.ErrPublished) {
			warnRecordDurability(current)
			return updated, true, nil
		}
		saveErr := m.persistReauthRequired(lock, current)
		var cause error = &AuthError{
			Kind:     ErrKindReauthRequired,
			Issuer:   issuer,
			Resource: current.Resource,
			Message:  "refreshed credential could not be saved",
			Err:      err,
		}
		if saveErr != nil {
			cause = errors.Join(cause, saveErr)
		}
		return TokenRecord{}, true, reauthRefreshError(current, cause)
	}
	return updated, true, nil
}

// refreshRequestScopes chooses the optional RFC 6749 §6 refresh scope list.
// A refresh request must never ask for scopes outside the token's original
// grant: a candidate wholly covered by grantedScopes is sent as requested,
// otherwise the refresh stays at grantedScopes (or omits scope when no grant
// is recorded).
func refreshRequestScopes(grantedScopes, challengeScopes, prmScopes []string, cfg Config) ([]string, error) {
	if len(cfg.Scopes) > 0 {
		if _, err := normalizeRequestedScopes(cfg.Scopes); err != nil {
			return nil, err
		}
	}
	var (
		candidate []string
		err       error
	)
	switch {
	case len(challengeScopes) > 0:
		candidate, err = normalizeRequestedScopes(challengeScopes)
	case len(cfg.Scopes) > 0:
		candidate, err = normalizeRequestedScopes(cfg.Scopes)
	case len(prmScopes) > 0:
		candidate, err = normalizeRequestedScopes(sanitizeChallengeScopes(prmScopes))
	default:
		return nil, nil
	}
	if err != nil || len(candidate) == 0 {
		return nil, err
	}
	granted := sanitizeChallengeScopes(grantedScopes)
	if len(granted) == 0 {
		return nil, nil
	}
	if scopesSubset(candidate, granted) {
		return candidate, nil
	}
	return granted, nil
}

func scopesSubset(candidate, granted []string) bool {
	for _, scope := range candidate {
		if !slices.Contains(granted, scope) {
			return false
		}
	}
	return true
}

func (m *TokenManager) handleRefreshFailure(ctx context.Context, lock *TokenLock, current TokenRecord, cachedClient *ClientRecord, tracker *refreshRoundTripper, cause error) (TokenRecord, error) {
	if !tracker.dispatched.Load() {
		restoreErr := lock.Save(current)
		if restoreErr == nil {
			return TokenRecord{}, cause
		}
		if errors.Is(restoreErr, fsatomic.ErrPublished) {
			warnRecordDurability(current)
			return TokenRecord{}, cause
		}
		return TokenRecord{}, reauthRefreshError(current, errors.Join(cause, storageAuthError(current.Issuer, current.Resource, "stored credential could not be restored", restoreErr)))
	}
	evictDeadClient := shouldEvictCachedClientOnRefreshError(cachedClient, cause)
	saveErr := m.persistReauthRequired(lock, current)
	if saveErr != nil {
		cause = errors.Join(cause, saveErr)
	}
	if evictDeadClient {
		if evictErr := m.evictCachedClient(context.WithoutCancel(ctx), current.Resource, *cachedClient); evictErr != nil {
			cause = errors.Join(cause, evictErr)
		}
	}
	return TokenRecord{}, reauthRefreshError(current, cause)
}

func shouldEvictCachedClientOnRefreshError(cachedClient *ClientRecord, cause error) bool {
	if cachedClient == nil {
		return false
	}
	if cachedClient.Source != ClientSourceDCR && cachedClient.Source != ClientSourceManual {
		return false
	}
	authErr, ok := errors.AsType[*AuthError](cause)
	return ok && authErr.Kind == ErrKindClientRequired
}

func (m *TokenManager) evictCachedClient(ctx context.Context, resource string, rejected ClientRecord) error {
	store, err := m.requireStore()
	if err != nil {
		return err
	}
	var clientLock *ClientLock
	if rejected.Source == ClientSourceManual {
		clientLock, err = m.acquireManualClientLock(ctx, store, rejected.Issuer, rejected.Endpoint, rejected.RedirectURI)
	} else {
		clientLock, err = m.acquireClientLock(ctx, store, rejected.Issuer, resource, rejected.RedirectURI)
	}
	if err != nil {
		return err
	}
	defer clientLock.Unlock()
	cached, found, err := clientLock.Load()
	if err != nil {
		return storageAuthError(rejected.Issuer, resource, "cached client registration could not be read", err)
	}
	if !found || !sameCachedClientRecord(cached, rejected) {
		return nil
	}
	if err := clientLock.Delete(); err != nil {
		return storageAuthError(rejected.Issuer, resource, "cached client registration could not be deleted", err)
	}
	return nil
}

func (m *TokenManager) buildRefreshedRecord(current TokenRecord, response TokenResponse, requestedScopes []string) (TokenRecord, error) {
	updated := current
	updated.AccessToken = response.AccessToken
	if response.RefreshToken != "" {
		updated.RefreshToken = response.RefreshToken
	}
	if response.TokenType != "" {
		updated.TokenType = response.TokenType
	}
	if response.ExpiresIn != nil {
		expiry := m.nowTime().Add(*response.ExpiresIn)
		updated.Expiry = &expiry
	} else {
		updated.Expiry = nil
	}
	if strings.TrimSpace(response.Scope) != "" {
		scopes, err := normalizeRequestedScopes(strings.Fields(response.Scope))
		if err != nil {
			return TokenRecord{}, &AuthError{
				Kind:     ErrKindReauthRequired,
				Issuer:   current.Issuer,
				Resource: current.Resource,
				Message:  "token endpoint response contained invalid scopes",
				Err:      err,
			}
		}
		updated.GrantedScopes = scopes
	} else if len(requestedScopes) > 0 {
		updated.GrantedScopes = slices.Clone(requestedScopes)
	}
	updated.State = TokenStateOK
	return updated, nil
}

func (m *TokenManager) persistReauthRequired(lock *TokenLock, record TokenRecord) error {
	updated := record
	updated.State = TokenStateReauthRequired
	if err := lock.Save(updated); err != nil {
		if errors.Is(err, fsatomic.ErrPublished) {
			warnRecordDurability(record)
			return nil
		}
		return storageAuthError(record.Issuer, record.Resource, "stored credential could not be updated", err)
	}
	return nil
}

func reauthRefreshError(record TokenRecord, cause error) *AuthError {
	message := "token refresh requires sign-in again"
	if cause != nil {
		if authErr, ok := errors.AsType[*AuthError](cause); ok && authErr.Message != "" {
			message = authErr.Message
		}
	}
	return &AuthError{
		Kind:     ErrKindReauthRequired,
		Issuer:   record.Issuer,
		Resource: record.Resource,
		Message:  message,
		Err:      cause,
	}
}

func warnRecordDurability(record TokenRecord) {
	slog.Warn("MCP OAuth credential record published without confirmed durability",
		"issuer", SanitizeURLForDisplay(record.Issuer),
		"endpoint", SanitizeURLForDisplay(record.Endpoint),
	)
}

func tokenRecordExpired(record TokenRecord, now time.Time) bool {
	return record.Expiry != nil && !record.Expiry.After(now)
}

func clientAuthRequiresSecret(method string) bool {
	return method == authMethodClientSecretBasic || method == authMethodClientSecretPost
}

func tokenRecordRotated(previous, current TokenRecord) bool {
	if previous.SignInID != current.SignInID || previous.SignInGeneration != current.SignInGeneration {
		return false
	}
	if previous.AccessToken != current.AccessToken || previous.RefreshToken != current.RefreshToken {
		return true
	}
	switch {
	case previous.Expiry == nil && current.Expiry == nil:
		return false
	case previous.Expiry == nil || current.Expiry == nil:
		return true
	default:
		return !previous.Expiry.Equal(*current.Expiry)
	}
}

func (m *TokenManager) storedClientRecord(ctx context.Context, record TokenRecord, cfg *Config) (ClientRecord, *ClientRecord, bool, error) {
	clientRecord := ClientRecord{
		Version:                 recordVersion,
		Issuer:                  record.Issuer,
		Source:                  record.ClientSource,
		ClientID:                record.ClientID,
		RedirectURI:             record.RedirectURI,
		TokenEndpointAuthMethod: record.TokenEndpointAuthMethod,
		RevocationAuthMethod:    record.RevocationAuthMethod,
	}
	if record.ClientSource == ClientSourceManual {
		clientRecord.Endpoint = record.Endpoint
	}
	if cfg != nil && record.ClientSource == ClientSourceConfig && cfg.ClientID != "" && cfg.ClientID == record.ClientID {
		clientRecord.ClientSecret = cfg.ClientSecret
	}
	if record.RedirectURI == "" || (record.ClientSource != ClientSourceDCR && record.ClientSource != ClientSourceManual) {
		return clientRecord, nil, false, nil
	}
	store, err := m.requireStore()
	if err != nil {
		return ClientRecord{}, nil, false, err
	}
	var clientLock *ClientLock
	if record.ClientSource == ClientSourceManual {
		clientLock, err = m.acquireManualClientLock(ctx, store, record.Issuer, record.Endpoint, record.RedirectURI)
	} else {
		clientLock, err = m.acquireClientLock(ctx, store, record.Issuer, record.Resource, record.RedirectURI)
	}
	if err != nil {
		return ClientRecord{}, nil, false, err
	}
	defer clientLock.Unlock()
	cached, found, err := clientLock.Load()
	if err != nil {
		return ClientRecord{}, nil, false, &AuthError{
			Kind:     ErrKindConfiguration,
			Issuer:   record.Issuer,
			Resource: record.Resource,
			Message:  "cached client registration could not be read",
			Err:      err,
		}
	}
	if !found || cached.ClientID != record.ClientID {
		return clientRecord, nil, false, nil
	}
	if cached.Source == ClientSourceDCR && clientSecretExpired(cached, m.nowTime()) {
		return ClientRecord{}, nil, true, nil
	}
	clientRecord.Source = cached.Source
	clientRecord.ClientSecret = cached.ClientSecret
	clientRecord.RegistrationAccessToken = cached.RegistrationAccessToken
	clientRecord.RegistrationClientURI = cached.RegistrationClientURI
	clientRecord.ClientSecretExpiresAt = cached.ClientSecretExpiresAt
	if clientRecord.TokenEndpointAuthMethod == "" {
		clientRecord.TokenEndpointAuthMethod = cached.TokenEndpointAuthMethod
	}
	if clientRecord.RevocationAuthMethod == "" {
		clientRecord.RevocationAuthMethod = cached.RevocationAuthMethod
	}
	loaded := cached
	return clientRecord, &loaded, false, nil
}

type refreshRoundTripper struct {
	base       http.RoundTripper
	dispatched atomic.Bool
}

func (t *refreshRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	markDispatched := func() { t.dispatched.Store(true) }
	trace := &httptrace.ClientTrace{
		WroteHeaderField: func(string, []string) { markDispatched() },
		WroteHeaders:     markDispatched,
		WroteRequest:     func(httptrace.WroteRequestInfo) { markDispatched() },
	}
	traced := request.Clone(httptrace.WithClientTrace(request.Context(), trace))
	response, err := t.base.RoundTrip(traced)
	if response != nil {
		markDispatched()
	}
	return response, err
}

func trackedRefreshClient(base *http.Client) (*http.Client, *refreshRoundTripper) {
	if base == nil {
		base = http.DefaultClient
	}
	transport := base.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	tracker := &refreshRoundTripper{base: transport}
	client := *base
	client.Transport = tracker
	return &client, tracker
}

// MarkReauthRequired transitions the stored credential for (issuer,
// canonicalEndpoint) to reauth_required under the per-record lock. When
// rejectedAccessToken is non-empty or rejectedGeneration is positive, a newer
// on-disk access token or sign-in generation is left untouched so a stale 401
// cannot clobber freshly rotated or re-signed-in credentials.
func (m *TokenManager) MarkReauthRequired(ctx context.Context, canonicalEndpoint, issuer, rejectedAccessToken string, rejectedGeneration int64) error {
	return m.markReauthRequired(ctx, canonicalEndpoint, issuer, rejectedAccessToken, rejectedGeneration, false, "")
}

func (m *TokenManager) markReauthRequired(ctx context.Context, canonicalEndpoint, issuer, rejectedAccessToken string, rejectedGeneration int64, checkSignInID bool, rejectedSignInID string) error {
	store, err := m.requireStore()
	if err != nil {
		return err
	}
	if strings.TrimSpace(issuer) == "" || strings.TrimSpace(canonicalEndpoint) == "" {
		return &AuthError{
			Kind:     ErrKindConfiguration,
			Issuer:   issuer,
			Resource: canonicalEndpoint,
			Message:  "issuer and endpoint are required",
		}
	}
	lock, err := m.acquireLock(ctx, store, issuer, canonicalEndpoint)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	record, found, err := lock.Load()
	if err != nil {
		return &AuthError{
			Kind:     ErrKindConfiguration,
			Issuer:   issuer,
			Resource: canonicalEndpoint,
			Message:  "stored credential could not be read",
			Err:      err,
		}
	}
	if !found || record.State == TokenStateReauthRequired {
		return nil
	}
	if rejectedAccessToken != "" && record.AccessToken != rejectedAccessToken {
		return nil
	}
	if rejectedGeneration > 0 && record.SignInGeneration != rejectedGeneration {
		return nil
	}
	if checkSignInID && record.SignInID != rejectedSignInID {
		return nil
	}
	return m.persistReauthRequired(lock, record)
}

// AddPendingScopes records required scopes from an insufficient-scope 403 on
// the stored credential under the per-record lock. It preserves rotated tokens
// and records a persistent denied scope set when the refused scopes were
// already part of the current sign-in generation's requested scopes.
func (m *TokenManager) AddPendingScopes(ctx context.Context, canonicalEndpoint, issuer string, required []string) (TokenRecord, error) {
	record, _, err := m.AddPendingScopesForCredential(ctx, canonicalEndpoint, issuer, "", 0, required)
	return record, err
}

// AddPendingScopesForCredential is AddPendingScopes guarded by the presented
// credential's access token and sign-in generation. When expectedAccessToken
// is non-empty or expectedGeneration is positive and the locked on-disk record
// no longer matches, the record is left untouched and applied is false so a
// late 403 after logout or account switch cannot contaminate another grant.
func (m *TokenManager) AddPendingScopesForCredential(ctx context.Context, canonicalEndpoint, issuer, expectedAccessToken string, expectedGeneration int64, required []string) (TokenRecord, bool, error) {
	return m.addPendingScopesForCredential(ctx, canonicalEndpoint, issuer, expectedAccessToken, expectedGeneration, false, "", required)
}

func (m *TokenManager) addPendingScopesForCredential(ctx context.Context, canonicalEndpoint, issuer, expectedAccessToken string, expectedGeneration int64, checkSignInID bool, expectedSignInID string, required []string) (TokenRecord, bool, error) {
	store, err := m.requireStore()
	if err != nil {
		return TokenRecord{}, false, err
	}
	if strings.TrimSpace(issuer) == "" || strings.TrimSpace(canonicalEndpoint) == "" {
		return TokenRecord{}, false, &AuthError{
			Kind:     ErrKindConfiguration,
			Issuer:   issuer,
			Resource: canonicalEndpoint,
			Message:  "issuer and endpoint are required",
		}
	}
	normalized, err := normalizeRequestedScopes(required)
	if err != nil {
		return TokenRecord{}, false, &AuthError{
			Kind:     ErrKindConfiguration,
			Issuer:   issuer,
			Resource: canonicalEndpoint,
			Message:  "required scopes are invalid",
			Err:      err,
		}
	}
	lock, err := m.acquireLock(ctx, store, issuer, canonicalEndpoint)
	if err != nil {
		return TokenRecord{}, false, err
	}
	defer lock.Unlock()
	record, found, err := lock.Load()
	if err != nil {
		return TokenRecord{}, false, &AuthError{
			Kind:     ErrKindConfiguration,
			Issuer:   issuer,
			Resource: canonicalEndpoint,
			Message:  "stored credential could not be read",
			Err:      err,
		}
	}
	if !found {
		return TokenRecord{}, false, &AuthError{
			Kind:     ErrKindNeedsAuth,
			Issuer:   issuer,
			Resource: canonicalEndpoint,
			Message:  "no stored credential for this server",
		}
	}
	if checkSignInID {
		if !matchesExpectedSignIn(record, expectedSignInID, expectedGeneration, expectedAccessToken) {
			return record, false, nil
		}
	} else {
		if expectedAccessToken != "" && record.AccessToken != expectedAccessToken {
			return record, false, nil
		}
		if expectedGeneration > 0 && record.SignInGeneration != expectedGeneration {
			return record, false, nil
		}
	}
	updated := record
	changed := false
	if record.State == TokenStateRefreshPending {
		updated.State = TokenStateReauthRequired
		changed = true
	}
	merged := sanitizeChallengeScopes(mergeScopeLists(record.PendingRequiredScopes, normalized))
	if !slices.Equal(merged, record.PendingRequiredScopes) {
		updated.PendingRequiredScopes = merged
		changed = true
	}
	if len(normalized) > 0 && scopeSetIncluded(normalized, record.RequestedScopes) {
		deniedSet := canonicalScopeSet(normalized)
		if !containsScopeSet(updated.DeniedScopeSets, deniedSet) {
			updated.DeniedScopeSets = append(cloneScopeSets(updated.DeniedScopeSets), deniedSet)
			changed = true
		}
	}
	if !changed {
		return record, true, nil
	}
	if err := lock.Save(updated); err != nil {
		if errors.Is(err, fsatomic.ErrPublished) {
			warnRecordDurability(updated)
			return updated, true, nil
		}
		return TokenRecord{}, false, storageAuthError(issuer, record.Resource, "stored credential could not be updated", err)
	}
	return updated, true, nil
}

func mergeScopeLists(existing, added []string) []string {
	if len(added) == 0 {
		return existing
	}
	merged := slices.Clone(existing)
	for _, scope := range added {
		if !slices.Contains(merged, scope) {
			merged = append(merged, scope)
		}
	}
	return merged
}

func scopeSetIncluded(required, requested []string) bool {
	if len(required) == 0 {
		return false
	}
	for _, scope := range required {
		if !slices.Contains(requested, scope) {
			return false
		}
	}
	return true
}

func canonicalScopeSet(scopes []string) []string {
	set := slices.Clone(scopes)
	slices.Sort(set)
	return slices.Compact(set)
}

func containsScopeSet(existing [][]string, candidate []string) bool {
	for _, set := range existing {
		if slices.Equal(canonicalScopeSet(set), candidate) {
			return true
		}
	}
	return false
}

func cloneScopeSets(sets [][]string) [][]string {
	cloned := make([][]string, len(sets))
	for i, set := range sets {
		cloned[i] = slices.Clone(set)
	}
	return cloned
}

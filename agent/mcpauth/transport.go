package mcpauth

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/execsupport/fsatomic"
)

const (
	maxAuthRedirects          = 10
	maxReplayRequestBodyBytes = 4 << 20
)

var (
	errAuthInsecureRedirect = errors.New("oauth: insecure redirect refused")
	errAuthTooManyRedirects = errors.New("oauth: too many redirects")
)

// Authenticator owns origin-scoped request authentication over a Store. Now
// defaults to the wall clock when nil.
type Authenticator struct {
	Store            *Store
	HTTPClient       *http.Client
	Now              func() time.Time
	Manager          *TokenManager
	pendingRefreshes sync.WaitGroup
}

// NewAuthenticator constructs an Authenticator over store using httpClient for
// metadata, token, and refresh requests.
func NewAuthenticator(store *Store, httpClient *http.Client) *Authenticator {
	return &Authenticator{
		Store:      store,
		HTTPClient: httpClient,
		Now:        time.Now,
	}
}

// WaitPendingRefreshes waits until all detached background refresh rotations
// started by clients created from this authenticator have settled, or ctx
// finishes first.
func (a *Authenticator) WaitPendingRefreshes(ctx context.Context) error {
	if a == nil {
		return nil
	}
	return waitGroupContext(ctx, &a.pendingRefreshes)
}

// RefreshDrainTimeout returns a bounded wait duration that covers the longest
// detached refresh request plus local publication so callers can drain pending
// rotations cleanly before process exit or manager shutdown.
func (a *Authenticator) RefreshDrainTimeout() time.Duration {
	timeout := defaultRefreshRequestTimeout
	if a != nil && a.Manager != nil {
		timeout = a.Manager.requestTimeout()
	}
	return timeout + 2*time.Second
}

// ClientOptions configures clients returned by NewHTTPClient.
type ClientOptions struct {
	// RequestTimeout optionally returns a finite per-request deadline for
	// selected requests. A zero or negative duration imposes no deadline so
	// healthy streaming GET responses retain the caller's lifetime.
	RequestTimeout func(*http.Request) time.Duration
	// OnCredentialFingerprint, when set, is notified with the endpoint's store
	// CredentialFingerprint whenever this transport binds a credential or
	// updates store state for its bound credential, so callers never stamp a
	// session with a post-logout or post-switch fingerprint.
	OnCredentialFingerprint func(string)
}

// NewHTTPClient returns a clone of base whose transport performs MCP OAuth
// authentication for canonicalEndpoint's origin and whose CheckRedirect
// enforces origin and downgrade policy. base is never mutated; when base is
// nil, a.HTTPClient is used, falling back to a default transport clone.
func (a *Authenticator) NewHTTPClient(base *http.Client, canonicalEndpoint string, cfg Config, opts ClientOptions) (*http.Client, error) {
	if a == nil || a.Store == nil {
		return nil, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "credential store is required",
		}
	}
	endpoint, err := CanonicalEndpoint(canonicalEndpoint)
	if err != nil {
		return nil, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "MCP endpoint is invalid for OAuth",
			Err:     err,
		}
	}
	endpointURL, err := url.Parse(endpoint)
	if err != nil {
		return nil, &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: endpoint,
			Message:  "MCP endpoint is invalid for OAuth",
			Err:      err,
		}
	}
	if err := ValidateConfig(&cfg); err != nil {
		return nil, &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: endpoint,
			Message:  "OAuth configuration is invalid",
			Err:      err,
		}
	}

	effectiveBase := base
	if effectiveBase == nil {
		effectiveBase = a.HTTPClient
	}
	var inner http.RoundTripper
	if effectiveBase != nil && effectiveBase.Transport != nil {
		inner = effectiveBase.Transport
	} else {
		inner = defaultTransportClone()
	}
	discoveryClient := a.HTTPClient
	if discoveryClient == nil {
		discoveryClient = effectiveBase
	}
	if discoveryClient == nil {
		discoveryClient = http.DefaultClient
	}
	manager := a.Manager
	if manager == nil {
		manager = NewTokenManager(a.Store, ManagerOptions{
			HTTPClient: discoveryClient,
			Now:        a.nowTime,
		})
	}

	authenticated := &authenticatingTransport{
		auth:            a,
		base:            inner,
		discoveryClient: discoveryClient,
		manager:         manager,
		endpoint:        endpoint,
		endpointURL:     endpointURL,
		cfg:             cfg,
		onFingerprint:   opts.OnCredentialFingerprint,
	}
	var transport http.RoundTripper = authenticated
	if opts.RequestTimeout != nil {
		transport = &requestTimeoutTransport{
			base:    transport,
			timeout: opts.RequestTimeout,
		}
	}

	var client http.Client
	var inheritedCheckRedirect func(*http.Request, []*http.Request) error
	if effectiveBase != nil {
		client = *effectiveBase
		inheritedCheckRedirect = effectiveBase.CheckRedirect
	}
	if opts.RequestTimeout != nil || base == nil {
		client.Timeout = 0
	}
	client.Transport = transport
	client.CheckRedirect = authRedirectPolicy(inheritedCheckRedirect)
	return &client, nil
}

// ObserveCredentialFingerprint attaches observe to the authenticating
// transport inside client, if client was created by NewHTTPClient. Any already
// bound fingerprint on that transport is delivered immediately.
func ObserveCredentialFingerprint(client *http.Client, observe func(string)) {
	if client == nil || observe == nil {
		return
	}
	for rt := client.Transport; rt != nil; {
		if authRT, ok := rt.(*authenticatingTransport); ok {
			authRT.setFingerprintObserver(observe)
			return
		}
		unwrapper, ok := rt.(interface{ Unwrap() http.RoundTripper })
		if !ok {
			return
		}
		rt = unwrapper.Unwrap()
	}
}

// FenceClientTeardown marks the authenticating transport inside client (if
// created by NewHTTPClient) as tearing down so its cleanup DELETE can never
// cold-attach a newly signed-in credential onto a dying anonymous session.
func FenceClientTeardown(client *http.Client) {
	if client == nil {
		return
	}
	for rt := client.Transport; rt != nil; {
		if authRT, ok := rt.(*authenticatingTransport); ok {
			authRT.fenceTeardown()
			return
		}
		unwrapper, ok := rt.(interface{ Unwrap() http.RoundTripper })
		if !ok {
			return
		}
		rt = unwrapper.Unwrap()
	}
}

func defaultTransportClone() http.RoundTripper {
	if transport, ok := http.DefaultTransport.(*http.Transport); ok {
		return transport.Clone()
	}
	return http.DefaultTransport
}

func authRedirectPolicy(inherited func(*http.Request, []*http.Request) error) func(*http.Request, []*http.Request) error {
	return func(request *http.Request, via []*http.Request) error {
		if inherited != nil {
			if err := inherited(request, via); err != nil {
				return err
			}
		}
		if len(via) >= maxAuthRedirects {
			return errAuthTooManyRedirects
		}
		if len(via) == 0 || request == nil || request.URL == nil {
			return nil
		}
		originChanged := false
		for _, prior := range via {
			if prior == nil || prior.URL == nil {
				continue
			}
			if strings.EqualFold(prior.URL.Scheme, "https") && !strings.EqualFold(request.URL.Scheme, "https") {
				return errAuthInsecureRedirect
			}
			if !sameOrigin(prior.URL, request.URL) {
				originChanged = true
			}
		}
		if originChanged {
			request.Header.Del("Authorization")
			*request = *request.WithContext(context.WithValue(request.Context(), authRedirectBlockedKey{}, true))
		}
		return nil
	}
}

type authRedirectBlockedKey struct{}

func authRedirectBlocked(ctx context.Context) bool {
	blocked, _ := ctx.Value(authRedirectBlockedKey{}).(bool)
	return blocked
}

func (a *Authenticator) nowTime() time.Time {
	if a != nil && a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

type authCredential struct {
	issuer           string
	accessToken      string
	signInGeneration int64
	signInID         string
	expiry           *time.Time
}

func credentialFromRecord(record TokenRecord) *authCredential {
	var expiry *time.Time
	if record.Expiry != nil {
		copied := *record.Expiry
		expiry = &copied
	}
	return &authCredential{
		issuer:           record.Issuer,
		accessToken:      record.AccessToken,
		signInGeneration: record.SignInGeneration,
		signInID:         record.SignInID,
		expiry:           expiry,
	}
}

func (c *authCredential) clone() *authCredential {
	if c == nil {
		return nil
	}
	copied := *c
	if c.expiry != nil {
		expiry := *c.expiry
		copied.expiry = &expiry
	}
	return &copied
}

func (c *authCredential) expired(now time.Time) bool {
	return c != nil && c.expiry != nil && !c.expiry.After(now)
}

func sameSignInRecord(presented *authCredential, record TokenRecord) bool {
	if presented == nil {
		return false
	}
	return matchesExpectedSignIn(record, presented.signInID, presented.signInGeneration, presented.accessToken)
}

func sameSignInCredential(a, b *authCredential) bool {
	if a == nil || b == nil {
		return false
	}
	if a.signInID != b.signInID {
		return false
	}
	if (a.signInGeneration > 0 || b.signInGeneration > 0) && b.signInGeneration != a.signInGeneration {
		return false
	}
	if a.signInID == "" && a.signInGeneration <= 0 && a.accessToken != "" && b.accessToken != a.accessToken {
		return false
	}
	return true
}

func sameBoundSignIn(a, b *authCredential) bool {
	return a != nil && b != nil && a.issuer == b.issuer && sameSignInCredential(a, b)
}

type authenticatingTransport struct {
	auth            *Authenticator
	base            http.RoundTripper
	discoveryClient *http.Client
	manager         *TokenManager
	endpoint        string
	endpointURL     *url.URL
	cfg             Config

	mu                   sync.Mutex
	credential           *authCredential
	credentialCleared    bool
	clearedIssuer        string
	clearedKind          AuthErrorKind
	boundFingerprint     string
	boundOtherTokensFP   string
	hadAnonymousResponse bool
	teardownFenced       bool
	prmScopes            []string
	onFingerprint        func(string)
}

// CloseIdleConnections forwards idle-connection cleanup to base when supported
// so http.Client.CloseIdleConnections works on OAuth clients.
func (t *authenticatingTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (t *authenticatingTransport) setPRMScopes(scopes []string) {
	t.mu.Lock()
	t.prmScopes = slices.Clone(scopes)
	t.mu.Unlock()
}

func (t *authenticatingTransport) currentPRMScopes() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.prmScopes)
}

func (t *authenticatingTransport) currentCredential() *authCredential {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.credential.clone()
}

func (t *authenticatingTransport) credentialState() (*authCredential, bool, string, AuthErrorKind) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.credential.clone(), t.credentialCleared, t.clearedIssuer, t.clearedKind
}

type credentialSetResult int

const (
	credentialSetOK credentialSetResult = iota
	credentialSetCleared
	credentialSetConflict
)

func (t *authenticatingTransport) setCredential(credential *authCredential, otherTokensFP string) (credentialSetResult, *authCredential, string, AuthErrorKind) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.credentialCleared {
		return credentialSetCleared, nil, t.clearedIssuer, t.clearedKind
	}
	if t.credential != nil && !sameBoundSignIn(t.credential, credential) {
		return credentialSetConflict, t.credential.clone(), "", ""
	}
	if (t.credential == nil || t.boundOtherTokensFP == "") && otherTokensFP != "" {
		t.boundOtherTokensFP = otherTokensFP
	}
	t.credential = credential.clone()
	return credentialSetOK, t.credential.clone(), "", ""
}

func (t *authenticatingTransport) credentialSetError(res credentialSetResult, existing *authCredential, clearedIssuer string, clearedKind AuthErrorKind, scopes []string) *AuthError {
	if res == credentialSetCleared {
		return t.clearedCredentialError(clearedIssuer, clearedKind)
	}
	issuer := ""
	if existing != nil {
		issuer = existing.issuer
		if !t.storeMatchesPresentedSignIn(existing) {
			t.clearCredential(existing, ErrKindNeedsAuth)
		}
	}
	return &AuthError{
		Kind:     ErrKindNeedsAuth,
		Issuer:   issuer,
		Resource: t.endpoint,
		Scopes:   slices.Clone(scopes),
		Message:  "stored credential changed while request was in flight",
	}
}

func (t *authenticatingTransport) clearCredential(expected *authCredential, kind AuthErrorKind) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.credential == nil {
		return
	}
	if expected != nil && (t.credential.issuer != expected.issuer ||
		t.credential.accessToken != expected.accessToken ||
		t.credential.signInGeneration != expected.signInGeneration ||
		t.credential.signInID != expected.signInID) {
		return
	}
	if kind == "" {
		kind = ErrKindNeedsAuth
	}
	t.clearedIssuer = t.credential.issuer
	t.clearedKind = kind
	t.credential = nil
	t.credentialCleared = true
}

func (t *authenticatingTransport) clearedCredentialError(issuer string, kind AuthErrorKind) *AuthError {
	if kind == ErrKindReauthRequired {
		return &AuthError{
			Kind:     ErrKindReauthRequired,
			Issuer:   issuer,
			Resource: t.endpoint,
			Message:  "stored credential requires sign-in again",
		}
	}
	if kind == ErrKindConfiguration {
		return &AuthError{
			Kind:     ErrKindConfiguration,
			Issuer:   issuer,
			Resource: t.endpoint,
			Message:  "stored credential could not be read; session must be replaced",
		}
	}
	return &AuthError{
		Kind:     ErrKindNeedsAuth,
		Issuer:   issuer,
		Resource: t.endpoint,
		Message:  "stored credential cleared; session must be replaced",
	}
}

func (t *authenticatingTransport) setFingerprintObserver(observe func(string)) {
	t.mu.Lock()
	t.onFingerprint = observe
	fp := t.boundFingerprint
	t.mu.Unlock()
	if fp != "" && observe != nil {
		observe(fp)
	}
}

func (t *authenticatingTransport) currentBoundFingerprint() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.boundFingerprint
}

func (t *authenticatingTransport) markAnonymousResponse() {
	t.mu.Lock()
	t.hadAnonymousResponse = true
	t.mu.Unlock()
}

func (t *authenticatingTransport) fenceTeardown() {
	t.mu.Lock()
	t.teardownFenced = true
	t.mu.Unlock()
}

func (t *authenticatingTransport) deleteColdAttachFenced() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.boundFingerprint != "" || t.hadAnonymousResponse || t.teardownFenced
}

func (t *authenticatingTransport) currentBoundOtherTokensFP() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.boundOtherTokensFP
}

func (t *authenticatingTransport) captureBoundFingerprintFor(credential *authCredential, expectedOtherFP string, requireExactToken bool) {
	if credential == nil {
		return
	}
	wantOther := expectedOtherFP
	if wantOther == "" {
		wantOther = t.currentBoundOtherTokensFP()
	}
	if wantOther == "" {
		return
	}
	snap, err := t.auth.Store.endpointSnapshot(t.endpoint)
	if err != nil || snap.wholeFP == "" {
		return
	}
	if !snap.matchesPresentedSignIn(credential, requireExactToken) {
		return
	}
	if snap.otherTokensFP(credential.issuer) != wantOther {
		return
	}
	t.mu.Lock()
	if t.credential != nil && !sameBoundSignIn(t.credential, credential) {
		t.mu.Unlock()
		return
	}
	if t.credentialCleared && t.clearedIssuer != "" && t.clearedIssuer != credential.issuer {
		t.mu.Unlock()
		return
	}
	t.boundFingerprint = snap.wholeFP
	observe := t.onFingerprint
	t.mu.Unlock()
	if observe != nil {
		observe(snap.wholeFP)
	}
}

func (t *authenticatingTransport) captureColdBoundFingerprint(allow func(endpointStoreSnapshot) bool) {
	snap, err := t.auth.Store.endpointSnapshot(t.endpoint)
	if err != nil || snap.wholeFP == "" {
		return
	}
	if allow != nil && !allow(snap) {
		return
	}
	t.mu.Lock()
	if t.credential != nil || t.credentialCleared {
		t.mu.Unlock()
		return
	}
	t.boundFingerprint = snap.wholeFP
	observe := t.onFingerprint
	t.mu.Unlock()
	if observe != nil {
		observe(snap.wholeFP)
	}
}

func (t *authenticatingTransport) snapshotMatchesBound() bool {
	bound := t.currentBoundFingerprint()
	if bound == "" {
		return true
	}
	fp, err := t.auth.Store.CredentialFingerprint(t.endpoint)
	return err == nil && fp == bound
}

func (t *authenticatingTransport) storeStillMatchesCredential(credential *authCredential) bool {
	if credential == nil {
		return false
	}
	record, found, err := t.auth.Store.LoadToken(credential.issuer, t.endpoint)
	if err != nil || !found {
		return false
	}
	if !sameSignInRecord(credential, record) {
		return false
	}
	if credential.accessToken != "" && record.AccessToken != credential.accessToken {
		return false
	}
	return true
}

func (t *authenticatingTransport) storeMatchesWholeBound(credential *authCredential, expectedOtherFP string, requireExactToken bool) bool {
	if credential == nil {
		return false
	}
	wantOther := expectedOtherFP
	if wantOther == "" {
		wantOther = t.currentBoundOtherTokensFP()
	}
	if wantOther == "" {
		return false
	}
	snap, err := t.auth.Store.endpointSnapshotWithOptions(t.endpoint, EndpointKey(t.endpoint), false)
	if err != nil {
		return false
	}
	return snap.matchesPresentedSignIn(credential, requireExactToken) && snap.otherTokensFP(credential.issuer) == wantOther
}

func (t *authenticatingTransport) storeMatchesPresentedSignIn(credential *authCredential) bool {
	if credential == nil {
		return false
	}
	record, found, err := t.auth.Store.LoadToken(credential.issuer, t.endpoint)
	if err != nil || !found {
		return false
	}
	return sameSignInRecord(credential, record)
}

func (t *authenticatingTransport) storeMatchesTokenSnapshot(expected map[string]TokenRecord) bool {
	current, err := t.auth.Store.ListTokens(t.endpoint)
	if err != nil || len(current) != len(expected) {
		return false
	}
	for _, rec := range current {
		want, ok := expected[rec.Issuer]
		if !ok || !sameTokenSnapshotRecord(want, rec) {
			return false
		}
	}
	return true
}

func sameTokenSnapshotRecord(a, b TokenRecord) bool {
	return a.Issuer == b.Issuer &&
		a.Endpoint == b.Endpoint &&
		a.Resource == b.Resource &&
		a.ClientID == b.ClientID &&
		a.SignInID == b.SignInID &&
		a.SignInGeneration == b.SignInGeneration &&
		a.AccessToken == b.AccessToken &&
		a.RefreshToken == b.RefreshToken &&
		a.State == b.State &&
		equalOptionalTime(a.Expiry, b.Expiry)
}

func allowsBearerURL(target *url.URL) bool {
	if target == nil {
		return false
	}
	return strings.EqualFold(target.Scheme, "https") ||
		(strings.EqualFold(target.Scheme, "http") && isLoopbackRedirectHost(target.Hostname()))
}

func (t *authenticatingTransport) allowsBearerAndOAuth() bool {
	return allowsBearerURL(t.endpointURL)
}

func (t *authenticatingTransport) insecureEndpointError() *AuthError {
	return &AuthError{
		Kind:     ErrKindConfiguration,
		Resource: t.endpoint,
		Message:  "MCP endpoint requires https unless it is a loopback host",
	}
}

// RoundTrip authenticates requests to the configured endpoint origin through
// the bounded cold-attach, refresh, and insufficient-scope state machine.
// Requests aimed at other origins and redirected cross-origin requests pass
// through unchanged.
func (t *authenticatingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request == nil || request.URL == nil || authRedirectBlocked(request.Context()) || !sameOrigin(t.endpointURL, request.URL) {
		return t.base.RoundTrip(request)
	}
	if request.Header.Get("Authorization") != "" {
		return t.base.RoundTrip(request)
	}
	attempt, err := prepareRequestAttempt(request)
	if err != nil {
		return nil, err
	}
	defer attempt.closeUnsent()
	credential, cleared, clearedIssuer, clearedKind := t.credentialState()
	if cleared {
		return nil, t.clearedCredentialError(clearedIssuer, clearedKind)
	}
	preChallengeGen, err := t.auth.Store.challengeClearGeneration(request.Context(), t.endpoint)
	if err != nil {
		return nil, challengeGenAuthError("", t.endpoint, err)
	}
	if credential != nil {
		record, found, loadErr := t.auth.Store.LoadToken(credential.issuer, t.endpoint)
		if loadErr != nil {
			t.clearCredential(credential, ErrKindConfiguration)
			return nil, tokenLoadAuthError(credential.issuer, t.endpoint, loadErr)
		}
		if !found || !sameSignInRecord(credential, record) || configuredClientMismatch(t.cfg, record) != nil {
			t.clearCredential(credential, ErrKindNeedsAuth)
			message := "stored credential changed before request could be authenticated"
			if request.Method == http.MethodDelete {
				message = "stored credential changed before session cleanup"
			}
			return nil, &AuthError{
				Kind:     ErrKindNeedsAuth,
				Issuer:   credential.issuer,
				Resource: t.endpoint,
				Message:  message,
			}
		}
		if record.State == TokenStateReauthRequired {
			t.clearCredential(credential, ErrKindReauthRequired)
			return nil, &AuthError{
				Kind:     ErrKindReauthRequired,
				Issuer:   credential.issuer,
				Resource: t.endpoint,
				Message:  "stored credential requires sign-in again",
			}
		}
		now := t.auth.nowTime()
		if record.AccessToken != "" && record.AccessToken != credential.accessToken && usableTokenRecord(t.cfg, record, now) {
			rotated := credentialFromRecord(record)
			if res, existing, clearedIssuer, clearedKind := t.setCredential(rotated, ""); res != credentialSetOK {
				return nil, t.credentialSetError(res, existing, clearedIssuer, clearedKind, nil)
			}
			t.captureBoundFingerprintFor(rotated, "", true)
			credential = rotated
		}
		if record.State == TokenStateRefreshPending ||
			credential.expired(now) ||
			tokenRecordExpired(record, now) {
			if !t.allowsBearerAndOAuth() || !allowsBearerURL(attempt.template.URL) {
				return nil, t.insecureEndpointError()
			}
			updateBound := t.storeMatchesWholeBound(credential, "", false)
			return t.refreshAndRetry(request.Context(), attempt, credential, "", Challenge{}, false, 0, preChallengeGen, updateBound)
		}
	}
	var (
		preColdTokensFP  string
		preColdTokensErr error
	)
	if credential == nil {
		preColdTokensFP, preColdTokensErr = t.auth.Store.tokenDirectoryFingerprint(t.endpoint)
	}
	response, err := t.sendAttempt(attempt, credential)
	if err != nil {
		return nil, err
	}
	if !isAuthChallengeResponse(response) {
		if credential == nil && request.Method != http.MethodDelete {
			t.markAnonymousResponse()
		}
		return response, nil
	}
	if credential == nil {
		existing, cleared, clearedIssuer, clearedKind := t.credentialState()
		if cleared {
			closeResponse(response)
			return nil, t.clearedCredentialError(clearedIssuer, clearedKind)
		}
		if request.Method == http.MethodDelete && t.deleteColdAttachFenced() {
			// This transport already established an anonymous session, held a
			// cleared credential, or was fenced for teardown; never cold-attach
			// a newer account's token onto the dying session's cleanup DELETE.
			closeResponse(response)
			return nil, &AuthError{
				Kind:     ErrKindNeedsAuth,
				Resource: t.endpoint,
				Message:  "stored credential cleared before session cleanup",
			}
		}
		if existing != nil {
			return t.handleColdAfterBind(request.Context(), response, attempt, existing, preColdTokensFP, preColdTokensErr, preChallengeGen)
		}
		return t.handleColdChallenge(request.Context(), response, attempt, preColdTokensFP, preColdTokensErr, preChallengeGen)
	}
	return t.handlePresentedCredentialChallenge(request.Context(), response, attempt, credential, Challenge{}, false, preChallengeGen)
}

func isAuthChallengeResponse(response *http.Response) bool {
	if response == nil {
		return false
	}
	if response.StatusCode == http.StatusUnauthorized {
		return true
	}
	if response.StatusCode == http.StatusForbidden {
		_, _, ok := insufficientScopeChallenge(response.Header.Values("WWW-Authenticate"))
		return ok
	}
	return false
}

func (t *authenticatingTransport) sendAttempt(attempt *requestAttempt, credential *authCredential) (*http.Response, error) {
	if credential != nil && (!t.allowsBearerAndOAuth() || !allowsBearerURL(attempt.template.URL)) {
		return nil, t.insecureEndpointError()
	}
	request, err := attempt.build(credential)
	if err != nil {
		return nil, err
	}
	attempt.unsentBody = nil
	return t.base.RoundTrip(request)
}

func (t *authenticatingTransport) handleColdAfterBind(ctx context.Context, response *http.Response, attempt *requestAttempt, existing *authCredential, preColdTokensFP string, preColdTokensErr error, preChallengeGen challengeClearGen) (*http.Response, error) {
	if !t.allowsBearerAndOAuth() {
		closeResponse(response)
		return nil, t.insecureEndpointError()
	}
	if response.StatusCode == http.StatusForbidden {
		scopeChallenge, required, ok := insufficientScopeChallenge(response.Header.Values("WWW-Authenticate"))
		if !ok {
			return response, nil
		}
		closeResponse(response)
		return nil, t.handleColdInsufficientScope(ctx, scopeChallenge, required, preColdTokensFP, preColdTokensErr, preChallengeGen)
	}
	challenge, hasChallenge := BearerChallenge(response.Header.Values("WWW-Authenticate"))
	closeResponse(response)
	scopes := challengeScopes(challenge, hasChallenge)

	record, found, loadErr := t.auth.Store.LoadToken(existing.issuer, t.endpoint)
	if loadErr != nil {
		t.clearCredential(existing, ErrKindConfiguration)
		return nil, tokenLoadAuthError(existing.issuer, t.endpoint, loadErr)
	}
	if !found || !sameSignInRecord(existing, record) || configuredClientMismatch(t.cfg, record) != nil {
		t.clearCredential(existing, ErrKindNeedsAuth)
		return nil, &AuthError{
			Kind:     ErrKindNeedsAuth,
			Issuer:   existing.issuer,
			Resource: t.endpoint,
			Scopes:   scopes,
			Message:  "stored credential changed while request was in flight",
		}
	}
	if record.State == TokenStateReauthRequired {
		t.clearCredential(existing, ErrKindReauthRequired)
		reauthErr := &AuthError{
			Kind:     ErrKindReauthRequired,
			Issuer:   existing.issuer,
			Resource: t.endpoint,
			Scopes:   scopes,
			Message:  "stored credential requires sign-in again",
		}
		if saveErr := t.recordBoundChallengeOnFailure(ctx, existing, "", challenge, hasChallenge, http.StatusUnauthorized, preChallengeGen, true); saveErr != nil {
			return nil, errors.Join(reauthErr, saveErr)
		}
		return nil, reauthErr
	}
	if !attempt.replayable {
		replayErr := &AuthError{
			Kind:     ErrKindNeedsAuth,
			Issuer:   existing.issuer,
			Resource: t.endpoint,
			Scopes:   scopes,
			Message:  "request body cannot be replayed after authentication challenge",
		}
		allowBound := func() bool {
			return t.storeMatchesWholeBound(existing, "", false)
		}
		if !allowBound() {
			t.clearCredential(existing, ErrKindNeedsAuth)
			return nil, replayErr
		}
		if saveErr := t.recordChallenge(ctx, challenge, hasChallenge, http.StatusUnauthorized, nil, preChallengeGen, allowBound); saveErr != nil {
			return nil, errors.Join(replayErr, saveErr)
		}
		t.captureBoundFingerprintFor(existing, "", false)
		return nil, replayErr
	}
	cred := existing
	if record.AccessToken != "" && record.AccessToken != existing.accessToken && usableTokenRecord(t.cfg, record, t.auth.nowTime()) {
		rotated := credentialFromRecord(record)
		if res, bound, clearedIssuer, clearedKind := t.setCredential(rotated, ""); res != credentialSetOK {
			return nil, t.credentialSetError(res, bound, clearedIssuer, clearedKind, scopes)
		}
		t.captureBoundFingerprintFor(rotated, "", true)
		cred = rotated
	}
	if saveErr := t.recordBoundChallengeBestEffort(ctx, cred, "", cred.signInID == "", challenge, hasChallenge, http.StatusUnauthorized, preChallengeGen, true, true); saveErr != nil {
		return nil, saveErr
	}
	now := t.auth.nowTime()
	if record.State == TokenStateRefreshPending || tokenRecordExpired(record, now) || cred.expired(now) {
		return t.refreshAndRetry(ctx, attempt, cred, "", challenge, hasChallenge, http.StatusUnauthorized, preChallengeGen, true)
	}
	retryResponse, err := t.sendAttempt(attempt, cred)
	if err != nil {
		return nil, err
	}
	if isAuthChallengeResponse(retryResponse) {
		return t.handlePresentedCredentialChallenge(ctx, retryResponse, attempt, cred, challenge, hasChallenge, preChallengeGen)
	}
	return retryResponse, nil
}

func (t *authenticatingTransport) handleColdChallenge(ctx context.Context, response *http.Response, attempt *requestAttempt, preColdTokensFP string, preColdTokensErr error, preChallengeGen challengeClearGen) (*http.Response, error) {
	status := response.StatusCode
	headers := response.Header.Values("WWW-Authenticate")
	if !t.allowsBearerAndOAuth() {
		closeResponse(response)
		return nil, t.insecureEndpointError()
	}
	if status == http.StatusForbidden {
		scopeChallenge, required, ok := insufficientScopeChallenge(headers)
		if !ok {
			return response, nil
		}
		closeResponse(response)
		return nil, t.handleColdInsufficientScope(ctx, scopeChallenge, required, preColdTokensFP, preColdTokensErr, preChallengeGen)
	}
	challenge, hasChallenge := BearerChallenge(headers)
	closeResponse(response)

	selection, err := t.resolveColdSelection(ctx, challenge, hasChallenge)
	if err != nil {
		return nil, err
	}
	scopes := challengeScopes(challenge, hasChallenge)
	if selection.usable == nil && selection.expired == nil {
		if err := ctx.Err(); err != nil {
			return nil, lockWaitAuthError(selection.reportIssuer, t.endpoint, err)
		}
		kind := ErrKindNeedsAuth
		message := "MCP server requires authentication"
		if selection.reauthRequired {
			kind = ErrKindReauthRequired
			message = "stored credential requires sign-in again"
		}
		needsErr := &AuthError{
			Kind:     kind,
			Issuer:   selection.reportIssuer,
			Resource: t.endpoint,
			Scopes:   scopes,
			Message:  message,
		}
		tokensUnchanged := func() bool {
			return t.storeMatchesTokenSnapshot(selection.tokenSnapshot)
		}
		matches, matchErr := t.auth.Store.challengeClearGenerationMatches(ctx, t.endpoint, preChallengeGen)
		if matchErr != nil {
			return nil, joinChallengeError(needsErr, challengeGenAuthError("", t.endpoint, matchErr))
		}
		if matches && tokensUnchanged() {
			if saveErr := t.recordChallenge(ctx, challenge, hasChallenge, status, nil, preChallengeGen, tokensUnchanged); saveErr != nil {
				return nil, joinChallengeError(needsErr, saveErr)
			}
			t.captureColdBoundFingerprint(func(snap endpointStoreSnapshot) bool {
				stillMatches, err := t.auth.Store.challengeClearGenerationMatches(ctx, t.endpoint, preChallengeGen)
				return err == nil && stillMatches && snap.matchesTokenSnapshot(selection.tokenSnapshot)
			})
		}
		return nil, needsErr
	}

	target := selection.usable
	if target == nil {
		target = selection.expired
	}
	expectedOtherFP := selection.snapshot.otherTokensFP(target.issuer)
	if existing, cleared, clearedIssuer, clearedKind := t.credentialState(); cleared {
		return nil, t.clearedCredentialError(clearedIssuer, clearedKind)
	} else if existing != nil && !sameBoundSignIn(existing, target) {
		return nil, t.credentialSetError(credentialSetConflict, existing, "", "", scopes)
	}
	if !attempt.replayable {
		replayErr := &AuthError{
			Kind:     ErrKindNeedsAuth,
			Issuer:   target.issuer,
			Resource: t.endpoint,
			Scopes:   scopes,
			Message:  "request body cannot be replayed after authentication challenge",
		}
		allowTarget := func() bool {
			return t.storeMatchesWholeBound(target, expectedOtherFP, false)
		}
		if allowTarget() {
			if saveErr := t.recordChallenge(ctx, challenge, hasChallenge, status, nil, preChallengeGen, allowTarget); saveErr != nil {
				return nil, errors.Join(replayErr, saveErr)
			}
			t.captureBoundFingerprintFor(target, expectedOtherFP, false)
		}
		return nil, replayErr
	}
	usable, refreshTarget, reconcileErr := t.reconcileColdTarget(target, selection.resource, expectedOtherFP, scopes)
	if reconcileErr != nil {
		if reconcileErr.Kind == ErrKindReauthRequired {
			if saveErr := t.recordBoundChallengeOnFailure(ctx, target, expectedOtherFP, challenge, hasChallenge, status, preChallengeGen, true); saveErr != nil {
				return nil, errors.Join(reconcileErr, saveErr)
			}
		}
		return nil, reconcileErr
	}
	active := usable
	if active == nil {
		active = refreshTarget
	}
	if saveErr := t.recordBoundChallengeBestEffort(ctx, active, expectedOtherFP, active.signInID == "", challenge, hasChallenge, status, preChallengeGen, true, false); saveErr != nil {
		return nil, saveErr
	}

	usable, refreshTarget, reconcileErr = t.reconcileColdTarget(active, selection.resource, expectedOtherFP, scopes)
	if reconcileErr != nil {
		if reconcileErr.Kind == ErrKindReauthRequired {
			if saveErr := t.recordBoundChallengeOnFailure(ctx, active, expectedOtherFP, challenge, hasChallenge, status, preChallengeGen, true); saveErr != nil {
				return nil, errors.Join(reconcileErr, saveErr)
			}
		}
		return nil, reconcileErr
	}
	if usable == nil {
		return t.refreshAndRetry(ctx, attempt, refreshTarget, expectedOtherFP, challenge, hasChallenge, status, preChallengeGen, true)
	}

	credential := usable
	if res, existing, clearedIssuer, clearedKind := t.setCredential(credential, expectedOtherFP); res != credentialSetOK {
		return nil, t.credentialSetError(res, existing, clearedIssuer, clearedKind, scopes)
	}
	t.captureBoundFingerprintFor(credential, expectedOtherFP, credential.signInID == "")

	retryResponse, err := t.sendAttempt(attempt, credential)
	if err != nil {
		return nil, err
	}
	if isAuthChallengeResponse(retryResponse) {
		return t.handlePresentedCredentialChallenge(ctx, retryResponse, attempt, credential, challenge, hasChallenge, preChallengeGen)
	}
	return retryResponse, nil
}

func (t *authenticatingTransport) reconcileColdTarget(target *authCredential, expectedResource, expectedOtherFP string, scopes []string) (usable *authCredential, refreshTarget *authCredential, authErr *AuthError) {
	changedErr := func() *AuthError {
		t.clearCredential(target, ErrKindNeedsAuth)
		return &AuthError{
			Kind:     ErrKindNeedsAuth,
			Issuer:   target.issuer,
			Resource: t.endpoint,
			Scopes:   slices.Clone(scopes),
			Message:  "stored credential changed while request was in flight",
		}
	}
	snap, err := t.auth.Store.endpointSnapshotWithOptions(t.endpoint, EndpointKey(t.endpoint), false)
	if err != nil {
		t.clearCredential(target, ErrKindConfiguration)
		return nil, nil, tokenLoadAuthError(target.issuer, t.endpoint, err)
	}
	if snap.otherTokensFP(target.issuer) != expectedOtherFP {
		return nil, nil, changedErr()
	}
	record, found, err := snap.tokenRecord(target.issuer)
	if err != nil {
		t.clearCredential(target, ErrKindConfiguration)
		return nil, nil, tokenLoadAuthError(target.issuer, t.endpoint, err)
	}
	if !found || !sameSignInRecord(target, record) {
		return nil, nil, changedErr()
	}
	// A legacy record without SignInID cannot distinguish same-sign-in rotation
	// from logout + re-login as another account at generation 1.
	if target.signInID == "" && target.accessToken != "" && record.AccessToken != target.accessToken {
		return nil, nil, changedErr()
	}
	if (expectedResource != "" && record.Resource != expectedResource) || configuredClientMismatch(t.cfg, record) != nil {
		return nil, nil, changedErr()
	}
	if record.State == TokenStateReauthRequired {
		t.clearCredential(target, ErrKindReauthRequired)
		return nil, nil, &AuthError{
			Kind:     ErrKindReauthRequired,
			Issuer:   target.issuer,
			Resource: t.endpoint,
			Scopes:   slices.Clone(scopes),
			Message:  "stored credential requires sign-in again",
		}
	}
	cred := credentialFromRecord(record)
	now := t.auth.nowTime()
	if usableTokenRecord(t.cfg, record, now) {
		return cred, nil, nil
	}
	if record.State == TokenStateRefreshPending || tokenRecordExpired(record, now) {
		return nil, cred, nil
	}
	return nil, nil, changedErr()
}

func (t *authenticatingTransport) handlePresentedCredentialChallenge(ctx context.Context, response *http.Response, attempt *requestAttempt, credential *authCredential, priorChallenge Challenge, priorHasChallenge bool, preChallengeGen challengeClearGen) (*http.Response, error) {
	status := response.StatusCode
	headers := response.Header.Values("WWW-Authenticate")
	if !t.allowsBearerAndOAuth() {
		t.clearCredential(credential, ErrKindNeedsAuth)
		closeResponse(response)
		return nil, t.insecureEndpointError()
	}
	if status == http.StatusForbidden {
		scopeChallenge, required, ok := insufficientScopeChallenge(headers)
		if !ok {
			return response, nil
		}
		closeResponse(response)
		mergedChallenge := mergeAuthChallenge(t.endpoint, priorChallenge, priorHasChallenge, scopeChallenge)
		priorScopes := challengeScopes(priorChallenge, priorHasChallenge)
		return nil, t.handlePresentedInsufficientScope(ctx, credential, "", mergedChallenge, required, priorScopes, preChallengeGen, true)
	}
	nextChallenge, nextHasChallenge := BearerChallenge(headers)
	challenge, hasChallenge := mergeOptionalAuthChallenge(t.endpoint, priorChallenge, priorHasChallenge, nextChallenge, nextHasChallenge)

	closeResponse(response)
	matchedBefore := t.snapshotMatchesBound()
	updateBound := matchedBefore
	if !attempt.replayable {
		replayErr := &AuthError{
			Kind:     ErrKindNeedsAuth,
			Issuer:   credential.issuer,
			Resource: t.endpoint,
			Scopes:   challengeScopes(challenge, hasChallenge),
			Message:  "request body cannot be replayed after authentication challenge",
		}
		allowBound := func() bool {
			return t.storeMatchesWholeBound(credential, "", false)
		}
		if !allowBound() {
			t.clearCredential(credential, ErrKindNeedsAuth)
			return nil, replayErr
		}
		if saveErr := t.recordChallenge(ctx, challenge, hasChallenge, status, nil, preChallengeGen, allowBound); saveErr != nil {
			return nil, errors.Join(replayErr, saveErr)
		}
		t.captureBoundFingerprintFor(credential, "", false)
		return nil, replayErr
	}

	if !matchedBefore {
		snap, snapErr := t.auth.Store.endpointSnapshot(t.endpoint)
		if snapErr == nil {
			record, found, loadErr := snap.tokenRecord(credential.issuer)
			if loadErr == nil && (!found || !sameSignInRecord(credential, record)) {
				t.clearCredential(credential, ErrKindNeedsAuth)
				return nil, &AuthError{
					Kind:     ErrKindNeedsAuth,
					Issuer:   credential.issuer,
					Resource: t.endpoint,
					Scopes:   challengeScopes(challenge, hasChallenge),
					Message:  "stored credential changed while request was in flight",
				}
			}
			if loadErr == nil && found && sameSignInRecord(credential, record) {
				if wantOther := t.currentBoundOtherTokensFP(); wantOther != "" && snap.otherTokensFP(credential.issuer) == wantOther {
					updateBound = true
				}
			}
		}
	}
	if saveErr := t.recordBoundChallengeBestEffort(ctx, credential, "", credential.signInID == "", challenge, hasChallenge, status, preChallengeGen, updateBound, true); saveErr != nil {
		return nil, saveErr
	}

	if newer, ok := t.newerCredential(credential); ok {
		if res, existing, clearedIssuer, clearedKind := t.setCredential(newer, ""); res != credentialSetOK {
			return nil, t.credentialSetError(res, existing, clearedIssuer, clearedKind, challengeScopes(challenge, hasChallenge))
		}
		if updateBound {
			t.captureBoundFingerprintFor(newer, "", true)
		}
		retryResponse, rejectedChallenge, rejectedHasChallenge, rejected, err := t.retryOnceWithCredential(ctx, attempt, newer, "", challenge, hasChallenge, false, true, preChallengeGen, updateBound)
		if !rejected {
			if err == nil {
				if saveErr := t.recordBoundChallengeBestEffort(ctx, newer, "", newer.signInID == "", challenge, hasChallenge, status, preChallengeGen, updateBound, true); saveErr != nil {
					closeResponse(retryResponse)
					return nil, saveErr
				}
			}
			return retryResponse, err
		}
		credential = newer
		challenge, hasChallenge = mergeOptionalAuthChallenge(t.endpoint, challenge, hasChallenge, rejectedChallenge, rejectedHasChallenge)
	}

	return t.refreshAndRetry(ctx, attempt, credential, "", challenge, hasChallenge, status, preChallengeGen, updateBound)
}

func (t *authenticatingTransport) refreshAndRetry(ctx context.Context, attempt *requestAttempt, credential *authCredential, expectedOtherFP string, challenge Challenge, hasChallenge bool, status int, preChallengeGen challengeClearGen, updateBound bool) (*http.Response, error) {
	for attemptNum := range 2 {
		refreshed, attemptedRefresh, err := t.refreshWithinContext(ctx, credential, expectedOtherFP, challenge, hasChallenge, status, preChallengeGen, updateBound)
		if err != nil {
			authErr := ensureAuthError(err, credential.issuer, t.endpoint, "token refresh failed")
			if isTerminalCredentialError(authErr) {
				t.clearCredential(credential, authErr.Kind)
			}
			sameBound := func() bool {
				existing := t.currentCredential()
				return (existing == nil || sameBoundSignIn(existing, credential)) && t.storeMatchesWholeBound(credential, expectedOtherFP, false)
			}
			if updateBound && (isTerminalCredentialError(authErr) || (!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded))) && sameBound() {
				if status != 0 {
					challengeCtx := ctx
					var cancel context.CancelFunc
					if isTerminalCredentialError(authErr) {
						challengeCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), t.manager.lockTimeout())
					}
					saveErr := t.recordChallenge(challengeCtx, challenge, hasChallenge, status, nil, preChallengeGen, sameBound)
					if cancel != nil {
						cancel()
					}
					if saveErr != nil {
						return nil, errors.Join(authErr, saveErr)
					}
				}
				t.captureBoundFingerprintFor(credential, expectedOtherFP, false)
			}
			return nil, authErr
		}

		updated := credentialFromRecord(refreshed)
		if res, existing, clearedIssuer, clearedKind := t.setCredential(updated, expectedOtherFP); res != credentialSetOK {
			return nil, t.credentialSetError(res, existing, clearedIssuer, clearedKind, challengeScopes(challenge, hasChallenge))
		}
		allowFallbackRefresh := !attemptedRefresh && attemptNum == 0 && attempt.replayable
		if updateBound && (attemptedRefresh || allowFallbackRefresh) {
			t.captureBoundFingerprintFor(updated, expectedOtherFP, true)
		}
		retryResponse, rejectedChallenge, rejectedHasChallenge, rejected, err := t.retryOnceWithCredential(ctx, attempt, updated, expectedOtherFP, challenge, hasChallenge, attemptedRefresh, allowFallbackRefresh, preChallengeGen, updateBound)
		if !rejected {
			if err == nil {
				if updateBound && !attemptedRefresh && !allowFallbackRefresh {
					t.captureBoundFingerprintFor(updated, expectedOtherFP, true)
				}
				if saveErr := t.recordBoundChallengeBestEffort(ctx, updated, expectedOtherFP, updated.signInID == "", challenge, hasChallenge, status, preChallengeGen, updateBound, true); saveErr != nil {
					closeResponse(retryResponse)
					return nil, saveErr
				}
			}
			return retryResponse, err
		}
		status = http.StatusUnauthorized
		credential = updated
		challenge, hasChallenge = mergeOptionalAuthChallenge(t.endpoint, challenge, hasChallenge, rejectedChallenge, rejectedHasChallenge)
	}
	return nil, &AuthError{
		Kind:     ErrKindReauthRequired,
		Issuer:   credential.issuer,
		Resource: t.endpoint,
		Scopes:   challengeScopes(challenge, hasChallenge),
		Message:  "refreshed credential was rejected",
	}
}

// refreshWithinContext runs TokenManager.refresh while honoring ctx
// cancellation once the refresh has entered its detached network token request.
// Before dispatch (for example while waiting on the per-record lock), refresh
// observes ctx directly and unwinds synchronously before returning.
func (t *authenticatingTransport) refreshWithinContext(ctx context.Context, credential *authCredential, expectedOtherFP string, challenge Challenge, hasChallenge bool, status int, preChallengeGen challengeClearGen, updateBound bool) (TokenRecord, bool, error) {
	opts := refreshOptions{
		checkSignIn:      true,
		expectedSignInID: credential.signInID,
		expectedGen:      credential.signInGeneration,
		challengeScopes:  challengeScopes(challenge, hasChallenge),
		prmScopes:        t.currentPRMScopes(),
	}
	type refreshOutcome struct {
		record           TokenRecord
		attemptedRefresh bool
		err              error
	}
	done := make(chan refreshOutcome)
	detached := make(chan struct{})
	abandoned := make(chan struct{})
	opts.onDetached = func() {
		close(detached)
	}
	t.auth.pendingRefreshes.Go(func() {
		record, attempted, err := t.manager.refresh(ctx, t.endpoint, credential.issuer, credential.accessToken, t.cfg, opts)
		select {
		case done <- refreshOutcome{record: record, attemptedRefresh: attempted, err: err}:
		case <-abandoned:
			if err != nil {
				authErr := ensureAuthError(err, credential.issuer, t.endpoint, "token refresh failed")
				if isTerminalCredentialError(authErr) {
					t.clearCredential(credential, authErr.Kind)
				}
				sameBound := func() bool {
					existing := t.currentCredential()
					return (existing == nil || sameBoundSignIn(existing, credential)) && t.storeMatchesWholeBound(credential, expectedOtherFP, false)
				}
				if updateBound && (isTerminalCredentialError(authErr) || (!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded))) && sameBound() {
					if status != 0 {
						challengeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), t.manager.lockTimeout())
						_ = t.recordChallenge(challengeCtx, challenge, hasChallenge, status, nil, preChallengeGen, sameBound)
						cancel()
					}
					t.captureBoundFingerprintFor(credential, expectedOtherFP, false)
				}
				return
			}
			updated := credentialFromRecord(record)
			if t.storeMatchesWholeBound(updated, expectedOtherFP, true) {
				res, _, _, _ := t.setCredential(updated, expectedOtherFP)
				if res == credentialSetOK && updateBound {
					t.captureBoundFingerprintFor(updated, expectedOtherFP, true)
				}
			}
		}
	})
	select {
	case outcome := <-done:
		return outcome.record, outcome.attemptedRefresh, outcome.err
	case <-detached:
		select {
		case outcome := <-done:
			return outcome.record, outcome.attemptedRefresh, outcome.err
		case <-ctx.Done():
			close(abandoned)
			return TokenRecord{}, false, &AuthError{
				Kind:     ErrKindTransient,
				Issuer:   credential.issuer,
				Resource: t.endpoint,
				Message:  "token refresh interrupted",
				Err:      ctx.Err(),
			}
		}
	}
}

func (t *authenticatingTransport) newerCredential(presented *authCredential) (*authCredential, bool) {
	if presented == nil {
		return nil, false
	}
	now := t.auth.nowTime()
	if current := t.currentCredential(); current != nil && current.issuer == presented.issuer && current.accessToken != "" &&
		!current.expired(now) &&
		sameSignInCredential(presented, current) &&
		current.accessToken != presented.accessToken {
		return current, true
	}
	record, found, err := t.auth.Store.LoadToken(presented.issuer, t.endpoint)
	if err != nil || !found {
		return nil, false
	}
	if !usableTokenRecord(t.cfg, record, now) || !sameSignInRecord(presented, record) || record.AccessToken == "" || record.AccessToken == presented.accessToken {
		return nil, false
	}
	return credentialFromRecord(record), true
}

func (t *authenticatingTransport) retryOnceWithCredential(ctx context.Context, attempt *requestAttempt, credential *authCredential, expectedOtherFP string, priorChallenge Challenge, priorHasChallenge, canMarkReauth, deferOn401 bool, preChallengeGen challengeClearGen, updateBound bool) (*http.Response, Challenge, bool, bool, error) {
	retryResponse, err := t.sendAttempt(attempt, credential)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			if saveErr := t.recordBoundChallengeBestEffort(ctx, credential, expectedOtherFP, credential.signInID == "", priorChallenge, priorHasChallenge, http.StatusUnauthorized, preChallengeGen, updateBound, true); saveErr != nil {
				err = errors.Join(saveErr, err)
			}
		}
		return nil, Challenge{}, false, false, err
	}
	switch retryResponse.StatusCode {
	case http.StatusUnauthorized:
		retryHeaders := retryResponse.Header.Values("WWW-Authenticate")
		retryChallenge, retryHasChallenge := BearerChallenge(retryHeaders)
		closeResponse(retryResponse)
		mergedChallenge, mergedHasChallenge := mergeOptionalAuthChallenge(t.endpoint, priorChallenge, priorHasChallenge, retryChallenge, retryHasChallenge)
		if deferOn401 {
			return nil, mergedChallenge, mergedHasChallenge, true, nil
		}
		if !canMarkReauth && !attempt.replayable {
			replayErr := &AuthError{
				Kind:     ErrKindNeedsAuth,
				Issuer:   credential.issuer,
				Resource: t.endpoint,
				Scopes:   challengeScopes(mergedChallenge, mergedHasChallenge),
				Message:  "request body cannot be replayed after authentication challenge",
			}
			result := error(replayErr)
			allowBound := func() bool {
				return t.storeMatchesWholeBound(credential, expectedOtherFP, false)
			}
			if updateBound && allowBound() {
				if saveErr := t.recordChallenge(ctx, mergedChallenge, mergedHasChallenge, http.StatusUnauthorized, nil, preChallengeGen, allowBound); saveErr != nil {
					result = errors.Join(result, saveErr)
				}
				t.captureBoundFingerprintFor(credential, expectedOtherFP, false)
			}
			return nil, Challenge{}, false, false, result
		}
		t.clearCredential(credential, ErrKindReauthRequired)
		authErr := &AuthError{
			Kind:     ErrKindReauthRequired,
			Issuer:   credential.issuer,
			Resource: t.endpoint,
			Scopes:   challengeScopes(mergedChallenge, mergedHasChallenge),
			Message:  "refreshed credential was rejected",
		}
		result := error(authErr)
		if canMarkReauth {
			markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), t.manager.lockTimeout())
			defer cancel()
			if markErr := t.manager.markReauthRequired(markCtx, t.endpoint, credential.issuer, credential.accessToken, credential.signInGeneration, true, credential.signInID); markErr != nil {
				result = errors.Join(result, ensureAuthError(markErr, credential.issuer, t.endpoint, "credential state could not be updated"))
			}
		}
		allowBound := func() bool {
			return t.storeMatchesWholeBound(credential, expectedOtherFP, false)
		}
		if updateBound && allowBound() {
			challengeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), t.manager.lockTimeout())
			defer cancel()
			if saveErr := t.recordChallenge(challengeCtx, mergedChallenge, mergedHasChallenge, http.StatusUnauthorized, nil, preChallengeGen, allowBound); saveErr != nil {
				result = errors.Join(result, saveErr)
			}
			if canMarkReauth {
				t.captureBoundFingerprintFor(credential, expectedOtherFP, true)
			}
		}
		return nil, Challenge{}, false, false, result
	case http.StatusForbidden:
		if scopeChallenge, required, ok := insufficientScopeChallenge(retryResponse.Header.Values("WWW-Authenticate")); ok {
			closeResponse(retryResponse)
			mergedChallenge := mergeAuthChallenge(t.endpoint, priorChallenge, priorHasChallenge, scopeChallenge)
			priorScopes := challengeScopes(priorChallenge, priorHasChallenge)
			return nil, Challenge{}, false, false, t.handlePresentedInsufficientScope(ctx, credential, expectedOtherFP, mergedChallenge, required, priorScopes, preChallengeGen, updateBound)
		}
		return retryResponse, Challenge{}, false, false, nil
	default:
		return retryResponse, Challenge{}, false, false, nil
	}
}

func (t *authenticatingTransport) handlePresentedInsufficientScope(ctx context.Context, credential *authCredential, expectedOtherFP string, challenge Challenge, required, priorScopes []string, preChallengeGen challengeClearGen, updateBound bool) error {
	result := error(insufficientScopeError(credential.issuer, t.endpoint, required))
	updated, applied, err := t.manager.addPendingScopesForCredential(ctx, t.endpoint, credential.issuer, credential.accessToken, credential.signInGeneration, true, credential.signInID, required)
	if err != nil {
		if authErrorKind(err) == ErrKindNeedsAuth {
			t.clearCredential(credential, ErrKindNeedsAuth)
			return result
		}
		return errors.Join(result, ensureAuthError(err, credential.issuer, t.endpoint, "pending scopes could not be recorded"))
	}
	if !applied {
		t.clearCredential(credential, ErrKindNeedsAuth)
		return result
	}
	if updated.State == TokenStateOK {
		updatedCred := credentialFromRecord(updated)
		if t.storeStillMatchesCredential(updatedCred) {
			t.setCredential(updatedCred, expectedOtherFP)
		}
	}
	allowBound := func() bool {
		return t.storeMatchesWholeBound(credential, expectedOtherFP, false)
	}
	if updateBound && allowBound() {
		if saveErr := t.recordChallengeWithScopes(ctx, challenge, true, http.StatusForbidden, required, priorScopes, preChallengeGen, allowBound); saveErr != nil {
			result = errors.Join(result, saveErr)
		}
		t.captureBoundFingerprintFor(credential, expectedOtherFP, false)
	}
	return result
}

func (t *authenticatingTransport) handleColdInsufficientScope(ctx context.Context, challenge Challenge, required []string, preColdTokensFP string, preColdTokensErr error, preChallengeGen challengeClearGen) error {
	result := error(insufficientScopeError("", t.endpoint, required))
	tokensUnchanged := func() bool {
		if preColdTokensErr != nil {
			return false
		}
		currentFP, err := t.auth.Store.tokenDirectoryFingerprint(t.endpoint)
		return err == nil && currentFP == preColdTokensFP
	}
	matches, matchErr := t.auth.Store.challengeClearGenerationMatches(ctx, t.endpoint, preChallengeGen)
	if matchErr != nil {
		result = joinChallengeError(result, challengeGenAuthError("", t.endpoint, matchErr))
	} else if matches && tokensUnchanged() {
		if saveErr := t.recordChallenge(ctx, challenge, true, http.StatusForbidden, required, preChallengeGen, tokensUnchanged); saveErr != nil {
			result = joinChallengeError(result, saveErr)
		}
		t.captureColdBoundFingerprint(func(snap endpointStoreSnapshot) bool {
			stillMatches, err := t.auth.Store.challengeClearGenerationMatches(ctx, t.endpoint, preChallengeGen)
			return err == nil && stillMatches && preColdTokensErr == nil && snap.allTokensFP == preColdTokensFP
		})
	}
	return result
}

type coldSelection struct {
	usable           *authCredential
	expired          *authCredential
	recordCredential *authCredential
	recordIssuer     string
	hasRecord        bool
	reportIssuer     string
	resource         string
	reauthRequired   bool
	tokenSnapshot    map[string]TokenRecord
	snapshot         endpointStoreSnapshot
}

func (t *authenticatingTransport) resolveColdSelection(ctx context.Context, challenge Challenge, hasChallenge bool) (coldSelection, error) {
	var challengePtr *Challenge
	if hasChallenge {
		copied := challenge
		challengePtr = &copied
	}
	prm, err := DiscoverProtectedResource(ctx, t.discoveryClient, t.endpoint, challengePtr)
	if err != nil {
		return coldSelection{}, err
	}
	t.setPRMScopes(prm.ScopesSupported)
	advertised := prm.AuthorizationServers
	if len(advertised) == 0 {
		return coldSelection{}, &AuthError{
			Kind:     ErrKindConfiguration,
			Resource: t.endpoint,
			Message:  "protected resource metadata has no authorization servers",
		}
	}

	records, snap, err := t.auth.Store.listTokensWithSnapshot(t.endpoint)
	if err != nil {
		return coldSelection{}, storageAuthError("", t.endpoint, "stored credentials could not be read", err)
	}
	tokenSnapshot := make(map[string]TokenRecord, len(records))
	compatibleByIssuer := make(map[string]TokenRecord, len(records))
	for _, record := range records {
		tokenSnapshot[record.Issuer] = record
		if record.Resource == prm.Resource && configuredClientMismatch(t.cfg, record) == nil {
			compatibleByIssuer[record.Issuer] = record
		}
	}

	type advertisedCandidate struct {
		index  int
		issuer string
	}
	unique := make([]advertisedCandidate, 0, len(advertised))
	seenAdvertised := make(map[string]bool, len(advertised))
	for _, issuer := range advertised {
		if seenAdvertised[issuer] {
			continue
		}
		seenAdvertised[issuer] = true
		unique = append(unique, advertisedCandidate{index: len(unique), issuer: issuer})
	}

	now := t.auth.nowTime()
	var (
		failures                []error
		storedTransientFailures []error
		firstValidIdx           = -1
		firstValidIssuer        string
		hasRecord               bool
		recordBest              TokenRecord
		recordCred              *authCredential
		recordIssuer            string
		recordExpired           bool
		recordReauth            bool
	)
	tried := make([]bool, len(unique))

	// Evaluate an advertised issuer: validate its AS metadata once, reconcile
	// any compatible stored record, and return (selection, true, nil)
	// immediately if a compatible usable token is found.
	evalCandidate := func(c advertisedCandidate) (coldSelection, bool, error) {
		if tried[c.index] {
			return coldSelection{}, false, nil
		}
		tried[c.index] = true
		if c.issuer == "" {
			failures = append(failures, &AuthError{
				Kind:     ErrKindConfiguration,
				Resource: t.endpoint,
				Message:  "advertised authorization server is invalid",
			})
			return coldSelection{}, false, nil
		}
		if _, err := DiscoverAuthServer(ctx, t.discoveryClient, c.issuer); err != nil {
			failures = append(failures, err)
			if record, hasStored := compatibleByIssuer[c.issuer]; hasStored && authErrorKind(err) == ErrKindTransient &&
				(usableTokenRecord(t.cfg, record, now) || record.State == TokenStateRefreshPending ||
					(record.State == TokenStateOK && tokenRecordExpired(record, now) && !isExpiredNonRefreshable(record, now))) {
				storedTransientFailures = append(storedTransientFailures, err)
			}
			return coldSelection{}, false, nil
		}
		if firstValidIdx < 0 || c.index < firstValidIdx {
			firstValidIdx = c.index
			firstValidIssuer = c.issuer
		}
		record, hasStored := compatibleByIssuer[c.issuer]
		if !hasStored {
			return coldSelection{}, false, nil
		}
		if record.State == TokenStateRefreshPending && configuredClientMismatch(t.cfg, record) == nil {
			reconciled, found, err := t.reconcileColdRefreshPending(ctx, record, prm.Resource)
			if err != nil {
				if ctx.Err() == nil && authErrorKind(err) == ErrKindTransient {
					failures = append(failures, err)
					storedTransientFailures = append(storedTransientFailures, err)
					return coldSelection{}, false, nil
				}
				return coldSelection{}, false, err
			}
			if !found {
				delete(tokenSnapshot, c.issuer)
				t.auth.Store.refreshSnapshotIssuer(&snap, c.issuer)
				return coldSelection{}, false, nil
			}
			tokenSnapshot[c.issuer] = reconciled
			t.auth.Store.refreshSnapshotIssuer(&snap, c.issuer)
			if reconciled.Resource != prm.Resource {
				return coldSelection{}, false, nil
			}
			record = reconciled
		}
		if usableTokenRecord(t.cfg, record, now) {
			usable := credentialFromRecord(record)
			return coldSelection{
				usable:           usable,
				recordCredential: usable,
				recordIssuer:     c.issuer,
				hasRecord:        true,
				reportIssuer:     c.issuer,
				resource:         prm.Resource,
				reauthRequired:   false,
				tokenSnapshot:    tokenSnapshot,
				snapshot:         snap,
			}, true, nil
		}
		isExpiredRefreshable := record.State == TokenStateOK &&
			configuredClientMismatch(t.cfg, record) == nil &&
			tokenRecordExpired(record, now) &&
			!isExpiredNonRefreshable(record, now)
		if !hasRecord || compareStatusRecords(record, recordBest, now) < 0 {
			hasRecord = true
			recordBest = record
			recordCred = credentialFromRecord(record)
			recordIssuer = c.issuer
			recordExpired = isExpiredRefreshable
			recordReauth = configuredClientMismatch(t.cfg, record) == nil &&
				(record.State == TokenStateReauthRequired || isExpiredNonRefreshable(record, now))
		}
		return coldSelection{}, false, nil
	}

	// Pass 1: advertised issuers with a compatible potentially-usable stored
	// record (in advertised order). Stops immediately once a valid usable
	// record is found so a slow or unreachable later issuer cannot void it.
	for _, c := range unique {
		record, ok := compatibleByIssuer[c.issuer]
		if !ok || (record.State != TokenStateRefreshPending && !usableTokenRecord(t.cfg, record, now)) {
			continue
		}
		if sel, done, err := evalCandidate(c); err != nil || done {
			return sel, err
		}
	}
	// Pass 2: remaining advertised issuers with compatible stored records
	// (expired or reauth_required), in advertised order.
	for _, c := range unique {
		if _, ok := compatibleByIssuer[c.issuer]; !ok {
			continue
		}
		if sel, done, err := evalCandidate(c); err != nil || done {
			return sel, err
		}
	}
	if !recordExpired && len(storedTransientFailures) > 0 {
		if len(storedTransientFailures) == 1 {
			return coldSelection{}, storedTransientFailures[0]
		}
		return coldSelection{}, errors.Join(storedTransientFailures...)
	}
	// Pass 3: only when no compatible stored issuer validated, find the first
	// metadata-valid advertised issuer for reporting needs_auth.
	if !hasRecord {
		for _, c := range unique {
			if sel, done, err := evalCandidate(c); err != nil || done {
				return sel, err
			}
			if firstValidIdx >= 0 {
				break
			}
		}
	}

	if firstValidIdx < 0 {
		if len(failures) == 0 {
			return coldSelection{}, &AuthError{
				Kind:     ErrKindConfiguration,
				Resource: t.endpoint,
				Message:  "no usable authorization server was found",
			}
		}
		if len(failures) == 1 {
			return coldSelection{}, failures[0]
		}
		return coldSelection{}, errors.Join(failures...)
	}
	selection := coldSelection{
		reportIssuer:  firstValidIssuer,
		resource:      prm.Resource,
		tokenSnapshot: tokenSnapshot,
		snapshot:      snap,
	}
	if hasRecord {
		selection.hasRecord = true
		selection.recordCredential = recordCred
		selection.recordIssuer = recordIssuer
		selection.reportIssuer = recordIssuer
		if recordExpired {
			selection.expired = recordCred
			selection.reauthRequired = false
		} else {
			selection.reauthRequired = recordReauth
		}
	}
	return selection, nil
}

func (t *authenticatingTransport) reconcileColdRefreshPending(ctx context.Context, record TokenRecord, expectedResource string) (TokenRecord, bool, error) {
	lock, err := t.manager.acquireLock(ctx, t.auth.Store, record.Issuer, t.endpoint)
	if err != nil {
		return TokenRecord{}, false, err
	}
	defer lock.Unlock()
	if err := ctx.Err(); err != nil {
		return TokenRecord{}, false, lockWaitAuthError(record.Issuer, t.endpoint, err)
	}
	current, found, err := lock.Load()
	if err != nil {
		return TokenRecord{}, false, storageAuthError(record.Issuer, t.endpoint, "stored credentials could not be read", err)
	}
	if !found || current.Resource != expectedResource {
		return current, found, nil
	}
	if current.State == TokenStateRefreshPending {
		if err := ctx.Err(); err != nil {
			return TokenRecord{}, false, lockWaitAuthError(record.Issuer, t.endpoint, err)
		}
		if saveErr := t.manager.persistReauthRequired(lock, current); saveErr != nil {
			return TokenRecord{}, false, reauthRefreshError(current, saveErr)
		}
		current.State = TokenStateReauthRequired
	}
	return current, true, nil
}

func usableTokenRecord(cfg Config, record TokenRecord, now time.Time) bool {
	if record.State != TokenStateOK || tokenRecordExpired(record, now) {
		return false
	}
	return configuredClientMismatch(cfg, record) == nil
}

func challengeHasMetadataOrScopes(endpoint string, challenge Challenge, hasChallenge bool) bool {
	return hasChallenge && (sanitizeChallengeResourceMetadataURL(challenge.Params["resource_metadata"], endpoint) != "" || len(challengeScopes(challenge, true)) > 0)
}

func mergeAuthChallenge(endpoint string, prev Challenge, prevHas bool, next Challenge) Challenge {
	if !prevHas {
		return next
	}
	merged := Challenge{
		Scheme: next.Scheme,
		Params: make(map[string]string, len(prev.Params)+len(next.Params)),
	}
	if merged.Scheme == "" {
		merged.Scheme = prev.Scheme
	}
	for k, v := range prev.Params {
		if k == "resource_metadata" {
			if valid := sanitizeChallengeResourceMetadataURL(v, endpoint); valid != "" {
				merged.Params[k] = valid
			}
			continue
		}
		if v != "" {
			merged.Params[k] = v
		}
	}
	for k, v := range next.Params {
		if k == "resource_metadata" {
			if valid := sanitizeChallengeResourceMetadataURL(v, endpoint); valid != "" {
				merged.Params[k] = valid
			}
			continue
		}
		if v != "" || (k != "resource_metadata" && k != "scope") {
			merged.Params[k] = v
		}
	}
	return merged
}

func mergeOptionalAuthChallenge(endpoint string, prev Challenge, prevHas bool, next Challenge, nextHas bool) (Challenge, bool) {
	if !nextHas {
		return prev, prevHas
	}
	return mergeAuthChallenge(endpoint, prev, prevHas, next), true
}

func (t *authenticatingTransport) recordBoundChallengeBestEffort(ctx context.Context, credential *authCredential, expectedOtherFP string, requireExactToken bool, challenge Challenge, hasChallenge bool, status int, preChallengeGen challengeClearGen, updateBound, captureFP bool) error {
	if !updateBound || status == 0 || !challengeHasMetadataOrScopes(t.endpoint, challenge, hasChallenge) {
		return nil
	}
	allowChallenge := func() bool {
		existing := t.currentCredential()
		return (existing == nil || sameBoundSignIn(existing, credential)) &&
			t.storeMatchesWholeBound(credential, expectedOtherFP, requireExactToken)
	}
	if !allowChallenge() {
		return nil
	}
	if saveErr := t.recordChallenge(ctx, challenge, hasChallenge, status, nil, preChallengeGen, allowChallenge); saveErr != nil {
		if authErrorKind(saveErr) == ErrKindTransient {
			slog.Warn("MCP OAuth challenge metadata could not be persisted", "endpoint", SanitizeURLForDisplay(t.endpoint))
			return nil
		}
		return saveErr
	}
	if captureFP {
		t.captureBoundFingerprintFor(credential, expectedOtherFP, requireExactToken)
	}
	return nil
}

func (t *authenticatingTransport) recordBoundChallengeOnFailure(ctx context.Context, credential *authCredential, expectedOtherFP string, challenge Challenge, hasChallenge bool, status int, preChallengeGen challengeClearGen, updateBound bool) error {
	if !updateBound || status == 0 {
		return nil
	}
	allowBound := func() bool {
		existing := t.currentCredential()
		return (existing == nil || sameBoundSignIn(existing, credential)) &&
			t.storeMatchesWholeBound(credential, expectedOtherFP, credential.signInID == "")
	}
	if !allowBound() {
		return nil
	}
	if saveErr := t.recordChallenge(ctx, challenge, hasChallenge, status, nil, preChallengeGen, allowBound); saveErr != nil {
		return saveErr
	}
	t.captureBoundFingerprintFor(credential, expectedOtherFP, false)
	return nil
}

func (t *authenticatingTransport) recordChallenge(ctx context.Context, challenge Challenge, hasChallenge bool, status int, required []string, expectedGen challengeClearGen, allowUnderLock func() bool) error {
	return t.recordChallengeWithScopes(ctx, challenge, hasChallenge, status, required, nil, expectedGen, allowUnderLock)
}

func (t *authenticatingTransport) recordChallengeWithScopes(ctx context.Context, challenge Challenge, hasChallenge bool, status int, required, extraScopes []string, expectedGen challengeClearGen, allowUnderLock func() bool) error {
	record := ChallengeRecord{
		Version:           recordVersion,
		Endpoint:          t.endpoint,
		ConfigFingerprint: EndpointFingerprint(t.endpoint, &t.cfg),
		ObservedAt:        t.auth.nowTime(),
	}
	if hasChallenge {
		record.ResourceMetadataURL = sanitizeChallengeResourceMetadataURL(challenge.Params["resource_metadata"], t.endpoint)
		if status != http.StatusForbidden && len(required) == 0 {
			record.Scopes = challengeScopes(challenge, true)
		}
	}
	if len(extraScopes) > 0 {
		record.Scopes = sanitizeChallengeScopes(mergeScopeLists(record.Scopes, extraScopes))
	}
	if len(required) > 0 {
		record.RequiredScopes = sanitizeChallengeScopes(required)
	}
	lock, err := t.manager.acquireChallengeLock(ctx, t.auth.Store, t.endpoint)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	if expectedGen.unusable {
		return nil
	}
	currentGen, err := lock.clearGeneration()
	if err != nil {
		return challengeGenAuthError("", t.endpoint, err)
	}
	if currentGen != expectedGen {
		return nil
	}
	if allowUnderLock != nil && !allowUnderLock() {
		return nil
	}
	existing, found, err := lock.Load()
	if err != nil {
		return storageAuthError("", t.endpoint, "challenge record could not be read", err)
	}
	if found && existing.ConfigFingerprint == record.ConfigFingerprint && record.ObservedAt.Sub(existing.ObservedAt) < defaultFlowTTL {
		if record.ResourceMetadataURL == "" {
			record.ResourceMetadataURL = sanitizeChallengeResourceMetadataURL(existing.ResourceMetadataURL, t.endpoint)
		}
		record.Scopes = sanitizeChallengeScopes(mergeScopeLists(existing.Scopes, record.Scopes))
		record.RequiredScopes = sanitizeChallengeScopes(mergeScopeLists(existing.RequiredScopes, record.RequiredScopes))
		if existing.ResourceMetadataURL == record.ResourceMetadataURL &&
			slices.Equal(existing.Scopes, record.Scopes) &&
			slices.Equal(existing.RequiredScopes, record.RequiredScopes) &&
			record.ObservedAt.Sub(existing.ObservedAt) < defaultFlowTTL/2 {
			return nil
		}
	}
	if err := lock.Save(record); err != nil {
		if errors.Is(err, fsatomic.ErrPublished) {
			warnChallengeDurability(t.endpoint)
		} else {
			return storageAuthError("", t.endpoint, "challenge record could not be saved", err)
		}
	}
	return nil
}

func challengeScopes(challenge Challenge, hasChallenge bool) []string {
	if !hasChallenge {
		return nil
	}
	value, ok := challenge.Params["scope"]
	if !ok {
		return nil
	}
	return sanitizeChallengeScopes(strings.Fields(value))
}

func insufficientScopeChallenge(headers []string) (Challenge, []string, bool) {
	for _, challenge := range ParseWWWAuthenticate(headers) {
		if scopes, ok := InsufficientScopeScopes(challenge); ok {
			return challenge, scopes, true
		}
	}
	return Challenge{}, nil, false
}

func insufficientScopeError(issuer, endpoint string, scopes []string) *AuthError {
	return &AuthError{
		Kind:     ErrKindInsufficientScope,
		Issuer:   issuer,
		Resource: endpoint,
		Scopes:   slices.Clone(scopes),
		Message:  "MCP server requires additional scopes",
	}
}

func joinChallengeError(primary, challengeErr error) error {
	if challengeErr == nil {
		return primary
	}
	if authErrorKind(challengeErr) == ErrKindConfiguration {
		return errors.Join(challengeErr, primary)
	}
	return errors.Join(primary, challengeErr)
}

func primaryTopLevelAuthError(err error) *AuthError {
	var first, config *AuthError
	var walk func(error)
	walk = func(e error) {
		if e == nil || config != nil {
			return
		}
		if authErr, ok := e.(*AuthError); ok { //nolint:errorlint // intentionally inspects top-level sibling AuthErrors without descending into AuthError.Err
			if first == nil {
				first = authErr
			}
			if authErr.Kind == ErrKindConfiguration {
				config = authErr
			}
			return
		}
		switch unwrapped := e.(type) { //nolint:errorlint // intentionally traverses multi/single Unwrap wrappers
		case interface{ Unwrap() []error }:
			for _, child := range unwrapped.Unwrap() {
				walk(child)
			}
		case interface{ Unwrap() error }:
			walk(unwrapped.Unwrap())
		}
	}
	walk(err)
	if config != nil {
		return config
	}
	return first
}

func authErrorKind(err error) AuthErrorKind {
	if authErr := primaryTopLevelAuthError(err); authErr != nil {
		return authErr.Kind
	}
	return ""
}

func ensureAuthError(err error, issuer, resource, message string) *AuthError {
	if authErr, ok := errors.AsType[*AuthError](err); ok {
		if authErr.Issuer != "" && authErr.Resource != "" {
			return authErr
		}
		copied := *authErr
		if copied.Issuer == "" {
			copied.Issuer = issuer
		}
		if copied.Resource == "" {
			copied.Resource = resource
		}
		return &copied
	}
	return &AuthError{
		Kind:     ErrKindConfiguration,
		Issuer:   issuer,
		Resource: resource,
		Message:  message,
		Err:      err,
	}
}

func isTerminalCredentialError(err *AuthError) bool {
	if err == nil {
		return false
	}
	return err.Kind == ErrKindNeedsAuth || err.Kind == ErrKindReauthRequired
}

func closeResponse(response *http.Response) {
	if response != nil && response.Body != nil {
		_ = response.Body.Close()
	}
}

type requestAttempt struct {
	template   *http.Request
	getBody    func() (io.ReadCloser, error)
	hasBody    bool
	replayable bool
	unsentBody io.Closer
}

func (a *requestAttempt) closeUnsent() {
	if a != nil && a.unsentBody != nil {
		_ = a.unsentBody.Close()
		a.unsentBody = nil
	}
}

type readerWithCloser struct {
	io.Reader
	closer io.Closer
}

func (r *readerWithCloser) Close() error {
	return r.closer.Close()
}

func prepareRequestAttempt(request *http.Request) (*requestAttempt, error) {
	template := request.Clone(request.Context())
	attempt := &requestAttempt{
		template:   template,
		replayable: true,
	}
	if request.Body == nil || request.Body == http.NoBody {
		return attempt, nil
	}
	if request.GetBody != nil {
		getBody := request.GetBody
		_ = request.Body.Close()
		template.Body = nil
		template.GetBody = getBody
		attempt.hasBody = true
		attempt.getBody = getBody
		return attempt, nil
	}

	data, err := io.ReadAll(io.LimitReader(request.Body, maxReplayRequestBodyBytes+1))
	if err != nil {
		_ = request.Body.Close()
		return nil, err
	}
	if len(data) > maxReplayRequestBodyBytes {
		body := &readerWithCloser{
			Reader: io.MultiReader(bytes.NewReader(data), request.Body),
			closer: request.Body,
		}
		template.Body = body
		attempt.replayable = false
		attempt.unsentBody = body
		return attempt, nil
	}
	_ = request.Body.Close()
	payload := data
	attempt.hasBody = true
	attempt.getBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(payload)), nil
	}
	template.Body = nil
	template.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(payload)), nil
	}
	if template.ContentLength < 0 || template.ContentLength == 0 {
		template.ContentLength = int64(len(payload))
	}
	return attempt, nil
}

func (a *requestAttempt) build(credential *authCredential) (*http.Request, error) {
	request := a.template.Clone(a.template.Context())
	if a.hasBody {
		body, err := a.getBody()
		if err != nil {
			return nil, err
		}
		request.Body = body
	}
	if credential != nil {
		request.Header.Set("Authorization", "Bearer "+credential.accessToken)
	} else {
		request.Header.Del("Authorization")
	}
	return request, nil
}

type requestTimeoutTransport struct {
	base    http.RoundTripper
	timeout func(*http.Request) time.Duration
}

func (t *requestTimeoutTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	var duration time.Duration
	if t.timeout != nil {
		duration = t.timeout(request)
	}
	if duration <= 0 {
		return t.base.RoundTrip(request)
	}
	ctx, cancel := context.WithTimeout(request.Context(), duration)
	response, err := t.base.RoundTrip(request.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	if response == nil || response.Body == nil {
		cancel()
		return response, nil
	}
	response.Body = &cancelOnCloseBody{
		ReadCloser: response.Body,
		cancel:     cancel,
	}
	return response, nil
}

// CloseIdleConnections forwards idle-connection cleanup to base when supported
// so http.Client.CloseIdleConnections reaches the underlying transport.
func (t *requestTimeoutTransport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (t *requestTimeoutTransport) Unwrap() http.RoundTripper { return t.base }

type cancelOnCloseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

package mcpauth

import (
	"cmp"
	"context"
	"errors"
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
	defaultFlowTTL           = ChallengeRecordTTL
	defaultLoginProbeTimeout = 5 * time.Second
	loginProbeInitializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"evener","version":"1.0"}}}`
)

// Resolver resolves one MCP server name at a working directory to its
// canonical endpoint and OAuth configuration.
type Resolver func(ctx context.Context, name, cwd string) (ResolvedServer, error)

// ResolvedServer is one resolved MCP server entry for interactive login.
type ResolvedServer struct {
	Name        string
	Endpoint    string
	Transport   string
	Headers     map[string]string
	Fingerprint string
	OAuth       Config
}

// Service owns in-memory interactive login flows and registration
// continuations over a Store. Flows and continuations expire after FlowTTL
// (fifteen minutes by default) and are discarded on use.
type Service struct {
	Store      *Store
	Manager    *TokenManager
	HTTPClient *http.Client
	Now        func() time.Time
	Resolve    Resolver
	FlowTTL    time.Duration

	mu            sync.Mutex
	flows         map[string]*loginFlow
	continuations map[string]*loginContinuation
}

// NewService creates a login flow service over store using httpClient for
// metadata, registration, and token requests and resolve for server lookup.
func NewService(store *Store, httpClient *http.Client, resolve Resolver) *Service {
	return &Service{
		Store:         store,
		Manager:       NewTokenManager(store, ManagerOptions{HTTPClient: httpClient}),
		HTTPClient:    httpClient,
		Resolve:       resolve,
		flows:         make(map[string]*loginFlow),
		continuations: make(map[string]*loginContinuation),
	}
}

// BeginLoginRequest describes one interactive sign-in start.
type BeginLoginRequest struct {
	Name                        string
	CWD                         string
	ExpectedEndpointFingerprint string
	ClientID                    string
	ClientSecret                string
	Scopes                      []string
	Issuer                      string
	Continuation                string
}

// LoginResponse is the non-secret result of starting or retrying sign-in.
type LoginResponse struct {
	Name           string
	AuthURL        string
	FlowID         string
	RedirectURI    string
	Continuation   string
	Issuer         string
	Resource       string
	Scopes         []string
	ClientRequired bool
}

// CompleteLoginRequest describes one redirect URL submitted to finish sign-in.
type CompleteLoginRequest struct {
	Name        string
	CWD         string
	FlowID      string
	RedirectURL string
}

// CompleteResponse is the non-secret result of a completion attempt.
type CompleteResponse struct {
	Name           string
	Restart        bool
	ClientRequired bool
	Continuation   string
}

type loginFlow struct {
	id             string
	name           string
	cwd            string
	endpoint       string
	fingerprint    string
	resource       string
	prmURL         string
	issuer         string
	redirectURI    string
	scopes         []string
	client         ClientRecord
	manualEntered  bool
	baselineClient *ClientRecord
	verifier       string
	state          string
	requireISS     bool
	startedAt      time.Time
}

type loginContinuation struct {
	id          string
	name        string
	cwd         string
	endpoint    string
	fingerprint string
	prmURL      string
	issuer      string
	redirectURI string
	scopes      []string
	startedAt   time.Time
}

func (s *Service) nowTime() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) flowTTL() time.Duration {
	if s != nil && s.FlowTTL > 0 {
		return s.FlowTTL
	}
	return defaultFlowTTL
}

func (s *Service) httpClient() *http.Client {
	if s != nil && s.HTTPClient != nil {
		return s.HTTPClient
	}
	return http.DefaultClient
}

func (s *Service) requireStore() (*Store, error) {
	if s == nil || s.Store == nil {
		return nil, &AuthError{
			Kind:    ErrKindConfiguration,
			Message: "credential store is required",
		}
	}
	return s.Store, nil
}

func flowConfigurationError(issuer, resource, message string, cause error) *AuthError {
	return &AuthError{
		Kind:     ErrKindConfiguration,
		Issuer:   issuer,
		Resource: resource,
		Message:  message,
		Err:      cause,
	}
}

// errCorrectableLoginRedirect marks authorization callback errors that leave
// the sign-in flow live so the user can submit another redirect URL.
var errCorrectableLoginRedirect = errors.New("correctable login redirect")

// IsCorrectableLoginRedirectError reports whether err is a malformed or
// mismatched authorization redirect that did not consume the live flow, so a
// caller can prompt for another redirect URL with the same flow ID.
func IsCorrectableLoginRedirectError(err error) bool {
	return errors.Is(err, errCorrectableLoginRedirect)
}

func flowExpiredError() *AuthError {
	return &AuthError{
		Kind:    ErrKindFlowExpired,
		Message: "sign-in flow expired; start sign-in again",
	}
}

func endpointMovedError(resource string) *AuthError {
	return &AuthError{
		Kind:     ErrKindEndpointMoved,
		Resource: resource,
		Message:  "server endpoint configuration changed; refresh and try again",
	}
}

func (s *Service) sweepLocked(now time.Time, ttl time.Duration) {
	for id, flow := range s.flows {
		if now.Sub(flow.startedAt) >= ttl {
			delete(s.flows, id)
		}
	}
	for id, continuation := range s.continuations {
		if now.Sub(continuation.startedAt) >= ttl {
			delete(s.continuations, id)
		}
	}
}

func (s *Service) lookupContinuation(id string, now time.Time, ttl time.Duration) (loginContinuation, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	continuation, ok := s.continuations[id]
	if !ok {
		return loginContinuation{}, false
	}
	if now.Sub(continuation.startedAt) >= ttl {
		delete(s.continuations, id)
		return loginContinuation{}, false
	}
	copied := *continuation
	copied.scopes = slices.Clone(continuation.scopes)
	return copied, true
}

func (s *Service) addFlow(flow *loginFlow, now time.Time, ttl time.Duration, consumedContinuation string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.flows == nil {
		s.flows = make(map[string]*loginFlow)
	}
	if s.continuations == nil {
		s.continuations = make(map[string]*loginContinuation)
	}
	s.sweepLocked(now, ttl)
	if consumedContinuation != "" {
		delete(s.continuations, consumedContinuation)
	}
	s.flows[flow.id] = flow
}

func (s *Service) addContinuation(continuation *loginContinuation, now time.Time, ttl time.Duration, replacedID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.flows == nil {
		s.flows = make(map[string]*loginFlow)
	}
	if s.continuations == nil {
		s.continuations = make(map[string]*loginContinuation)
	}
	s.sweepLocked(now, ttl)
	if replacedID != "" {
		delete(s.continuations, replacedID)
	}
	s.continuations[continuation.id] = continuation
}

func (s *Service) loadFlow(id string, now time.Time, ttl time.Duration) (loginFlow, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	flow, ok := s.flows[id]
	if !ok {
		return loginFlow{}, false
	}
	if now.Sub(flow.startedAt) >= ttl {
		delete(s.flows, id)
		return loginFlow{}, false
	}
	copied := *flow
	copied.scopes = slices.Clone(flow.scopes)
	if flow.baselineClient != nil {
		baseline := *flow.baselineClient
		copied.baselineClient = &baseline
	}
	return copied, true
}

func (s *Service) consumeFlow(id string, now time.Time, ttl time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	flow, ok := s.flows[id]
	if !ok {
		return false
	}
	delete(s.flows, id)
	return now.Sub(flow.startedAt) < ttl
}

func (s *Service) consumeLiveFlow(id string, ttl time.Duration) bool {
	return s.consumeFlow(id, s.nowTime(), ttl)
}

func (s *Service) newContinuation(name, cwd, endpoint, fingerprint, prmURL, issuer, redirectURI string, scopes []string, now time.Time, ttl time.Duration, replacedID string) (string, error) {
	id, err := randomURLToken(32)
	if err != nil {
		return "", flowConfigurationError(issuer, endpoint, "registration continuation could not be created", err)
	}
	s.addContinuation(&loginContinuation{
		id:          id,
		name:        name,
		cwd:         cwd,
		endpoint:    endpoint,
		fingerprint: fingerprint,
		prmURL:      prmURL,
		issuer:      issuer,
		redirectURI: redirectURI,
		scopes:      slices.Clone(scopes),
		startedAt:   now,
	}, now, ttl, replacedID)
	return id, nil
}

// BeginLogin resolves the server, discovers and validates protected-resource
// and authorization-server metadata, resolves or registers a client, and
// returns either an authorization URL with a flow ID or a client-required
// continuation.
func (s *Service) BeginLogin(ctx context.Context, req BeginLoginRequest) (LoginResponse, error) {
	store, err := s.requireStore()
	if err != nil {
		return LoginResponse{}, err
	}
	if s.Resolve == nil {
		return LoginResponse{}, flowConfigurationError("", "", "server resolver is required", nil)
	}
	now := s.nowTime()
	ttl := s.flowTTL()

	name := req.Name
	if strings.TrimSpace(name) == "" {
		name = ""
	}
	cwd := req.CWD
	var continuation *loginContinuation
	if req.Continuation != "" {
		loaded, ok := s.lookupContinuation(req.Continuation, now, ttl)
		if !ok {
			return LoginResponse{}, flowExpiredError()
		}
		continuation = &loaded
		if name == "" {
			name = continuation.name
		}
		if cwd == "" {
			cwd = continuation.cwd
		}
	}
	if name == "" {
		return LoginResponse{}, flowConfigurationError("", "", "server name is required", nil)
	}

	resolved, err := s.Resolve(ctx, name, cwd)
	if err != nil {
		return LoginResponse{}, err
	}
	if err := ValidateConfig(&resolved.OAuth); err != nil {
		return LoginResponse{}, flowConfigurationError("", "", "OAuth configuration is invalid", err)
	}
	endpoint, err := CanonicalEndpoint(resolved.Endpoint)
	if err != nil {
		return LoginResponse{}, flowConfigurationError("", "", "MCP endpoint is invalid for OAuth", err)
	}
	if err := validateManualClientInput(resolved.OAuth, req, endpoint); err != nil {
		return LoginResponse{}, err
	}
	fingerprint := resolved.Fingerprint
	if fingerprint == "" {
		fingerprint = EndpointFingerprint(endpoint, &resolved.OAuth)
	}
	if req.ExpectedEndpointFingerprint != "" && req.ExpectedEndpointFingerprint != fingerprint {
		return LoginResponse{}, endpointMovedError(endpoint)
	}
	redirectBase := resolved.OAuth.RedirectURI
	if redirectBase == "" {
		redirectBase = DefaultRedirectURI
	}
	if continuation != nil {
		if name != continuation.name {
			return LoginResponse{}, flowConfigurationError(continuation.issuer, continuation.endpoint, "server name does not match the continuation", nil)
		}
		if continuation.endpoint != endpoint || continuation.fingerprint != fingerprint {
			return LoginResponse{}, endpointMovedError(endpoint)
		}
		if continuation.redirectURI != redirectBase {
			return LoginResponse{}, endpointMovedError(endpoint)
		}
		if req.Issuer != "" && req.Issuer != continuation.issuer {
			return LoginResponse{}, flowConfigurationError(continuation.issuer, endpoint, "selected authorization server does not match the continuation", nil)
		}
	}
	displayName := resolved.Name
	if displayName == "" {
		displayName = name
	}

	preChallengeGen, err := store.challengeClearGeneration(ctx, endpoint)
	if err != nil {
		return LoginResponse{}, challengeGenAuthError("", endpoint, err)
	}
	challenge, err := s.loadLiveChallenge(store, endpoint, fingerprint, now)
	if err != nil {
		return LoginResponse{}, err
	}
	reusedChallenge := challenge != nil
	if continuation != nil {
		if continuationPRM := sanitizeChallengeResourceMetadataURL(continuation.prmURL, endpoint); continuationPRM != "" {
			if challenge == nil {
				challenge = &ChallengeRecord{
					Version:             recordVersion,
					Endpoint:            endpoint,
					ConfigFingerprint:   fingerprint,
					ResourceMetadataURL: continuationPRM,
					ObservedAt:          now,
				}
				reusedChallenge = true
			} else if challenge.ResourceMetadataURL == "" {
				copied := *challenge
				copied.ResourceMetadataURL = continuationPRM
				challenge = &copied
				reusedChallenge = true
			}
		}
	}
	probedChallenge := false
	if challenge == nil || challenge.ResourceMetadataURL == "" {
		if probed := s.probeLoginChallenge(ctx, resolved, endpoint, fingerprint, now); probed != nil {
			challenge = mergeChallengeRecords(challenge, probed)
			probedChallenge = true
		}
	}
	var prmChallenge *Challenge
	if challenge != nil {
		prmChallenge = challengeFromRecord(challenge)
	}
	prm, err := DiscoverProtectedResource(ctx, s.httpClient(), endpoint, prmChallenge)
	if err != nil {
		return LoginResponse{}, err
	}
	if challenge != nil && (probedChallenge || reusedChallenge) {
		refreshed := *challenge
		refreshed.ObservedAt = now
		if err := s.saveProbedChallenge(ctx, store, refreshed, preChallengeGen); err != nil {
			return LoginResponse{}, err
		}
	}
	advertised := prm.AuthorizationServers
	if len(advertised) == 0 {
		return LoginResponse{}, flowConfigurationError("", endpoint, "protected resource metadata has no authorization servers", nil)
	}
	pinned := req.Issuer
	if pinned == "" && continuation != nil {
		pinned = continuation.issuer
	}
	if pinned != "" && !slices.Contains(advertised, pinned) {
		return LoginResponse{}, flowConfigurationError(pinned, endpoint, "selected authorization server is no longer advertised", nil)
	}

	records, err := store.ListTokens(endpoint)
	if err != nil {
		return LoginResponse{}, storageAuthError("", endpoint, "stored credentials could not be read", err)
	}
	effectiveOAuth := resolved.OAuth
	if req.ClientID != "" {
		effectiveOAuth.ClientID = req.ClientID
		effectiveOAuth.ClientSecret = req.ClientSecret
		effectiveOAuth.ClientMetadataURL = ""
	}
	compatible := make([]TokenRecord, 0, len(records))
	for _, record := range records {
		if record.Resource == prm.Resource && configuredClientMismatch(effectiveOAuth, record) == nil {
			compatible = append(compatible, record)
		}
	}

	candidates := loginIssuerCandidates(advertised, pinned, compatible, now)
	var failures []error
	for _, issuer := range candidates {
		meta, err := DiscoverAuthServer(ctx, s.httpClient(), issuer)
		if err != nil {
			if isTransientIssuerFailure(err) {
				return LoginResponse{}, err
			}
			failures = append(failures, err)
			continue
		}
		var stored *TokenRecord
		for i := range compatible {
			if compatible[i].Issuer == issuer {
				stored = &compatible[i]
				break
			}
		}
		scopes, err := assembleLoginScopes(req.Scopes, continuationScopes(continuation), challenge, resolved.OAuth, prm, stored)
		if err != nil {
			failures = append(failures, flowConfigurationError(issuer, endpoint, "requested scopes are invalid", err))
			continue
		}
		clientRecord, err := s.resolveFlowClient(ctx, s.httpClient(), store, meta, resolved.OAuth, req, endpoint, redirectBase)
		if err != nil {
			if authErr, ok := errors.AsType[*AuthError](err); ok && authErr.Kind == ErrKindClientRequired {
				prmURL := ""
				if challenge != nil {
					prmURL = challenge.ResourceMetadataURL
				}
				continuationID, contErr := s.newContinuation(displayName, cwd, endpoint, fingerprint, prmURL, issuer, redirectBase, scopes, now, ttl, req.Continuation)
				if contErr != nil {
					return LoginResponse{}, contErr
				}
				return LoginResponse{
					Name:           displayName,
					Continuation:   continuationID,
					Issuer:         issuer,
					Resource:       prm.Resource,
					Scopes:         slices.Clone(scopes),
					RedirectURI:    redirectBase,
					ClientRequired: true,
				}, nil
			}
			if isTransientIssuerFailure(err) {
				return LoginResponse{}, err
			}
			failures = append(failures, err)
			continue
		}
		auth, err := ClientAuthFor(meta, clientRecord, effectiveOAuth)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		clientRecord.TokenEndpointAuthMethod = auth.TokenEndpointAuthMethod
		clientRecord.RevocationAuthMethod = auth.RevocationAuthMethod

		var baselineClient *ClientRecord
		if req.ClientID != "" {
			baseline, snapErr := s.snapshotCachedClient(ctx, issuer, endpoint, clientRecord.RedirectURI)
			if snapErr != nil {
				if isTransientIssuerFailure(snapErr) {
					return LoginResponse{}, snapErr
				}
				failures = append(failures, snapErr)
				continue
			}
			baselineClient = baseline
		}
		pkce, err := NewPKCE()
		if err != nil {
			failures = append(failures, flowConfigurationError(issuer, endpoint, "authorization flow could not be created", err))
			continue
		}
		state, err := NewState()
		if err != nil {
			failures = append(failures, flowConfigurationError(issuer, endpoint, "authorization flow could not be created", err))
			continue
		}
		flowID, err := randomURLToken(32)
		if err != nil {
			failures = append(failures, flowConfigurationError(issuer, endpoint, "authorization flow could not be created", err))
			continue
		}
		authURL, err := BuildAuthorizationURL(meta, effectiveOAuth, clientRecord.ClientID, clientRecord.RedirectURI, state, pkce.Challenge, scopes, prm.Resource)
		if err != nil {
			failures = append(failures, authErrorWithIssuer(err, issuer))
			continue
		}
		prmURL := ""
		if challenge != nil {
			prmURL = challenge.ResourceMetadataURL
		}
		s.addFlow(&loginFlow{
			id:             flowID,
			name:           displayName,
			cwd:            cwd,
			endpoint:       endpoint,
			fingerprint:    fingerprint,
			resource:       prm.Resource,
			prmURL:         prmURL,
			issuer:         issuer,
			redirectURI:    clientRecord.RedirectURI,
			scopes:         slices.Clone(scopes),
			client:         clientRecord,
			manualEntered:  req.ClientID != "",
			baselineClient: baselineClient,
			verifier:       pkce.Verifier,
			state:          state,
			requireISS:     meta.AuthorizationResponseISSParameterSupported,
			startedAt:      now,
		}, now, ttl, req.Continuation)
		return LoginResponse{
			Name:        displayName,
			AuthURL:     authURL,
			FlowID:      flowID,
			RedirectURI: clientRecord.RedirectURI,
			Issuer:      issuer,
			Resource:    prm.Resource,
			Scopes:      slices.Clone(scopes),
		}, nil
	}
	switch len(failures) {
	case 0:
		return LoginResponse{}, flowConfigurationError("", endpoint, "no usable authorization server was found", nil)
	case 1:
		return LoginResponse{}, failures[0]
	default:
		return LoginResponse{}, errors.Join(failures...)
	}
}

func isTransientIssuerFailure(err error) bool {
	if err == nil || errors.Is(err, errAuthServerMetadataTerminal) {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	return authErrorKind(err) == ErrKindTransient
}

func continuationScopes(continuation *loginContinuation) []string {
	if continuation == nil {
		return nil
	}
	return continuation.scopes
}

func loginIssuerCandidates(advertised []string, pinned string, records []TokenRecord, now time.Time) []string {
	if pinned != "" {
		if slices.Contains(advertised, pinned) {
			return []string{pinned}
		}
		return nil
	}
	candidates := make([]string, 0, len(advertised))
	add := func(issuer string) {
		if issuer == "" || !slices.Contains(advertised, issuer) || slices.Contains(candidates, issuer) {
			return
		}
		candidates = append(candidates, issuer)
	}
	ordered := slices.Clone(records)
	slices.SortFunc(ordered, func(a, b TokenRecord) int {
		aPending, bPending := len(a.PendingRequiredScopes) > 0, len(b.PendingRequiredScopes) > 0
		switch {
		case aPending && !bPending:
			return -1
		case !aPending && bPending:
			return 1
		}
		if c := cmp.Compare(b.SignInGeneration, a.SignInGeneration); c != 0 {
			return c
		}
		if c := cmp.Compare(statusRecordRank(a, now), statusRecordRank(b, now)); c != 0 {
			return c
		}
		return strings.Compare(a.Issuer, b.Issuer)
	})
	for _, record := range ordered {
		add(record.Issuer)
	}
	for _, issuer := range advertised {
		add(issuer)
	}
	return candidates
}

func (s *Service) loadLiveChallenge(store *Store, endpoint, fingerprint string, now time.Time) (*ChallengeRecord, error) {
	record, err := store.LoadLiveChallenge(endpoint, fingerprint, now)
	if err != nil {
		return nil, storageAuthError("", endpoint, "challenge record could not be read", err)
	}
	return record, nil
}

// probeLoginChallenge sends one anonymous transport-appropriate probe without
// Authorization (GET with SSE accept for legacy SSE; minimal MCP initialize
// POST for HTTP or unknown transport), carrying configured non-Authorization
// static headers, to capture a live WWW-Authenticate Bearer challenge when no
// live challenge record exists. Unreachable or non-challenge responses return
// nil so BeginLogin falls back to well-known protected-resource discovery.
func (s *Service) probeLoginChallenge(ctx context.Context, resolved ResolvedServer, endpoint, fingerprint string, now time.Time) *ChallengeRecord {
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme == "http" && !isLoopbackRedirectHost(parsed.Hostname())) {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, defaultLoginProbeTimeout)
	defer cancel()
	var request *http.Request
	if strings.EqualFold(strings.TrimSpace(resolved.Transport), "sse") {
		request, err = http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
		if err == nil {
			request.Header.Set("Accept", "text/event-stream")
		}
	} else {
		request, err = http.NewRequestWithContext(probeCtx, http.MethodPost, endpoint, strings.NewReader(loginProbeInitializeBody))
		if err == nil {
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "application/json, text/event-stream")
		}
	}
	if err != nil {
		return nil
	}
	for key, value := range resolved.Headers {
		if strings.EqualFold(strings.TrimSpace(key), "Authorization") {
			continue
		}
		request.Header.Set(key, value)
	}

	cloned := *s.httpClient()
	cloned.Jar = nil
	cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxAuthRedirects {
			return errTooManyRedirects
		}
		if len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, "https") &&
			!strings.EqualFold(req.URL.Scheme, "https") {
			return errInsecureRedirect
		}
		if !strings.EqualFold(req.URL.Scheme, "https") &&
			(!strings.EqualFold(req.URL.Scheme, "http") || !isLoopbackRedirectHost(req.URL.Hostname())) {
			return errInsecureRedirect
		}
		if !sameOrigin(parsed, req.URL) {
			req.Header.Del("Authorization")
			for key := range resolved.Headers {
				req.Header.Del(key)
			}
		}
		return nil
	}
	response, err := cloned.Do(request)
	if err != nil {
		return nil
	}
	defer closeResponse(response)

	headers := response.Header.Values("WWW-Authenticate")
	switch response.StatusCode {
	case http.StatusUnauthorized:
		ch, ok := BearerChallenge(headers)
		if !ok {
			return nil
		}
		metadataURL := sanitizeChallengeResourceMetadataURL(ch.Params["resource_metadata"], endpoint)
		scopes := challengeScopes(ch, true)
		if metadataURL == "" && len(scopes) == 0 {
			return nil
		}
		return &ChallengeRecord{
			Version:             recordVersion,
			Endpoint:            endpoint,
			ConfigFingerprint:   fingerprint,
			ResourceMetadataURL: metadataURL,
			Scopes:              scopes,
			ObservedAt:          now,
		}
	case http.StatusForbidden:
		ch, required, ok := insufficientScopeChallenge(headers)
		if !ok {
			return nil
		}
		return &ChallengeRecord{
			Version:             recordVersion,
			Endpoint:            endpoint,
			ConfigFingerprint:   fingerprint,
			ResourceMetadataURL: sanitizeChallengeResourceMetadataURL(ch.Params["resource_metadata"], endpoint),
			RequiredScopes:      slices.Clone(required),
			ObservedAt:          now,
		}
	default:
		return nil
	}
}

func mergeChallengeRecords(existing, probed *ChallengeRecord) *ChallengeRecord {
	if existing == nil {
		return probed
	}
	if probed == nil {
		return existing
	}
	merged := *probed
	if merged.ResourceMetadataURL == "" {
		merged.ResourceMetadataURL = existing.ResourceMetadataURL
	}
	merged.Scopes = sanitizeChallengeScopes(mergeScopeLists(existing.Scopes, probed.Scopes))
	merged.RequiredScopes = sanitizeChallengeScopes(mergeScopeLists(existing.RequiredScopes, probed.RequiredScopes))
	if existing.ObservedAt.After(merged.ObservedAt) {
		merged.ObservedAt = existing.ObservedAt
	}
	return &merged
}

func challengeFromRecord(record *ChallengeRecord) *Challenge {
	params := make(map[string]string)
	if record.ResourceMetadataURL != "" {
		params["resource_metadata"] = record.ResourceMetadataURL
	}
	return &Challenge{Scheme: "bearer", Params: params}
}

func assembleLoginScopes(explicit, continuation []string, challenge *ChallengeRecord, cfg Config, prm ProtectedResource, stored *TokenRecord) ([]string, error) {
	var collected []string
	appendScopes := func(values ...string) {
		for _, value := range values {
			if value != "" && !slices.Contains(collected, value) {
				collected = append(collected, value)
			}
		}
	}
	appendList := func(values []string) { appendScopes(values...) }

	stepUp := stored != nil || len(continuation) > 0
	if stepUp {
		appendList(explicit)
		appendList(continuation)
		if challenge != nil {
			appendList(challenge.Scopes)
			appendList(challenge.RequiredScopes)
		}
		if stored != nil {
			appendList(stored.PendingRequiredScopes)
			appendList(stored.RequestedScopes)
			appendList(stored.GrantedScopes)
		}
		if len(collected) == 0 {
			if len(cfg.Scopes) > 0 {
				appendList(cfg.Scopes)
			} else {
				appendList(sanitizeChallengeScopes(prm.ScopesSupported))
			}
		}
	} else {
		switch {
		case len(explicit) > 0:
			appendList(explicit)
			if challenge != nil {
				appendList(challenge.Scopes)
			}
		case challenge != nil && len(challenge.Scopes) > 0:
			appendList(challenge.Scopes)
		case len(cfg.Scopes) > 0:
			appendList(cfg.Scopes)
		default:
			appendList(sanitizeChallengeScopes(prm.ScopesSupported))
		}
		if challenge != nil {
			appendList(challenge.RequiredScopes)
		}
	}
	return normalizeRequestedScopes(collected)
}

func validateManualClientInput(cfg Config, req BeginLoginRequest, endpoint string) error {
	if req.ClientID == "" && req.ClientSecret == "" {
		return nil
	}
	if strings.TrimSpace(req.ClientID) == "" {
		if req.ClientSecret != "" {
			return flowConfigurationError("", endpoint, "client secret requires a client ID", nil)
		}
		return flowConfigurationError("", endpoint, "client ID must not be blank", nil)
	}
	if req.ClientSecret != "" && strings.TrimSpace(req.ClientSecret) == "" {
		return flowConfigurationError("", endpoint, "client secret must not be blank", nil)
	}
	if cfg.ClientID != "" {
		return flowConfigurationError("", endpoint, "manual client credentials cannot be used when server OAuth client is configured", nil)
	}
	return nil
}

func (s *Service) resolveFlowClient(ctx context.Context, client *http.Client, store *Store, meta AuthServerMeta, cfg Config, req BeginLoginRequest, endpoint, redirectBase string) (ClientRecord, error) {
	if err := validateManualClientInput(cfg, req, ""); err != nil {
		return ClientRecord{}, err
	}
	effective := cfg
	manual := false
	if req.ClientID != "" {
		effective.ClientID = req.ClientID
		effective.ClientSecret = req.ClientSecret
		effective.ClientMetadataURL = ""
		manual = true
	}
	record, err := resolveClientAt(ctx, client, store, meta, endpoint, effective, redirectBase, s.nowTime())
	if err != nil {
		return ClientRecord{}, err
	}
	if manual {
		record.Source = ClientSourceManual
		record.Endpoint = endpoint
	}
	return record, nil
}

func (s *Service) snapshotCachedClient(ctx context.Context, issuer, endpoint, redirectURI string) (*ClientRecord, error) {
	lock, err := s.acquireManualClientLock(ctx, issuer, endpoint, redirectURI)
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	cached, found, err := lock.Load()
	if err != nil {
		return nil, storageAuthError(issuer, endpoint, "cached client registration could not be read", err)
	}
	if !found {
		return nil, nil
	}
	return &cached, nil
}

// CompleteLogin validates a pasted authorization redirect against a live
// flow, exchanges the authorization code, and stores the resulting credential.
func (s *Service) CompleteLogin(ctx context.Context, req CompleteLoginRequest) (CompleteResponse, error) {
	store, err := s.requireStore()
	if err != nil {
		return CompleteResponse{}, err
	}
	if s.Resolve == nil {
		return CompleteResponse{}, flowConfigurationError("", "", "server resolver is required", nil)
	}
	flowID := strings.TrimSpace(req.FlowID)
	if flowID == "" {
		return CompleteResponse{}, flowConfigurationError("", "", "sign-in flow is required", nil)
	}
	now := s.nowTime()
	ttl := s.flowTTL()
	flow, ok := s.loadFlow(flowID, now, ttl)
	if !ok {
		return CompleteResponse{}, flowExpiredError()
	}
	if req.Name != "" && req.Name != flow.name {
		return CompleteResponse{}, flowConfigurationError(flow.issuer, flow.endpoint, "sign-in flow does not match server", nil)
	}
	response, issErr, err := parseAuthorizationRedirect(req.RedirectURL, flow.redirectURI)
	if err != nil {
		return CompleteResponse{}, err
	}
	if response.State != flow.state {
		return CompleteResponse{}, flowConfigurationError(flow.issuer, flow.endpoint, "authorization response state does not match", errCorrectableLoginRedirect)
	}
	if issErr != nil {
		if !s.consumeLiveFlow(flowID, ttl) {
			return CompleteResponse{}, flowExpiredError()
		}
		return CompleteResponse{}, authErrorWithIssuer(issErr, flow.issuer)
	}
	if response.Error != "" {
		if err := ValidateAuthorizationResponseIssuer(response, flow.issuer, flow.requireISS); err != nil {
			if !s.consumeLiveFlow(flowID, ttl) {
				return CompleteResponse{}, flowExpiredError()
			}
			return CompleteResponse{}, err
		}
		if !s.consumeLiveFlow(flowID, ttl) {
			return CompleteResponse{}, flowExpiredError()
		}
		return CompleteResponse{}, redirectError(flow, response)
	}
	if response.Code == "" {
		return CompleteResponse{}, flowConfigurationError(flow.issuer, flow.endpoint, "authorization response is missing an authorization code", errCorrectableLoginRedirect)
	}

	resolved, err := s.Resolve(ctx, flow.name, flow.cwd)
	if err != nil {
		return CompleteResponse{}, err
	}
	if err := ValidateConfig(&resolved.OAuth); err != nil {
		return CompleteResponse{}, flowConfigurationError(flow.issuer, flow.endpoint, "OAuth configuration is invalid", err)
	}
	endpoint, err := CanonicalEndpoint(resolved.Endpoint)
	if err != nil {
		return CompleteResponse{}, flowConfigurationError(flow.issuer, flow.endpoint, "MCP endpoint is invalid for OAuth", err)
	}
	fingerprint := resolved.Fingerprint
	if fingerprint == "" {
		fingerprint = EndpointFingerprint(endpoint, &resolved.OAuth)
	}
	if endpoint != flow.endpoint || fingerprint != flow.fingerprint {
		if !s.consumeLiveFlow(flowID, ttl) {
			return CompleteResponse{}, flowExpiredError()
		}
		return CompleteResponse{Name: flow.name, Restart: true}, nil
	}

	challenge, err := s.loadLiveChallenge(store, endpoint, fingerprint, now)
	if err != nil {
		return CompleteResponse{}, err
	}
	metadataURL := ""
	if challenge != nil {
		metadataURL = challenge.ResourceMetadataURL
	}
	if metadataURL == "" {
		metadataURL = flow.prmURL
	}
	var prmChallenge *Challenge
	if metadataURL != "" {
		prmChallenge = &Challenge{Scheme: "bearer", Params: map[string]string{"resource_metadata": metadataURL}}
	}
	prm, err := DiscoverProtectedResource(ctx, s.httpClient(), endpoint, prmChallenge)
	if err != nil {
		return CompleteResponse{}, err
	}
	if prm.Resource != flow.resource || !slices.Contains(prm.AuthorizationServers, flow.issuer) {
		if !s.consumeLiveFlow(flowID, ttl) {
			return CompleteResponse{}, flowExpiredError()
		}
		return CompleteResponse{Name: flow.name, Restart: true}, nil
	}
	meta, err := DiscoverAuthServer(ctx, s.httpClient(), flow.issuer)
	if err != nil {
		if errors.Is(err, errIssuerMismatch) {
			if !s.consumeLiveFlow(flowID, ttl) {
				return CompleteResponse{}, flowExpiredError()
			}
			return CompleteResponse{Name: flow.name, Restart: true}, nil
		}
		return CompleteResponse{}, err
	}
	requireISS := flow.requireISS || meta.AuthorizationResponseISSParameterSupported
	if err := ValidateAuthorizationResponseIssuer(response, flow.issuer, requireISS); err != nil {
		if !s.consumeLiveFlow(flowID, ttl) {
			return CompleteResponse{}, flowExpiredError()
		}
		return CompleteResponse{}, err
	}

	now = s.nowTime()
	if !s.consumeFlow(flowID, now, ttl) {
		return CompleteResponse{}, flowExpiredError()
	}
	clientRecord := flow.client
	if clientRecord.Source == ClientSourceConfig && resolved.OAuth.ClientID != "" && resolved.OAuth.ClientID == clientRecord.ClientID {
		clientRecord.ClientSecret = resolved.OAuth.ClientSecret
		clientRecord.TokenEndpointAuthMethod = ""
		clientRecord.RevocationAuthMethod = ""
	} else if clientRecord.Source == ClientSourceConfig && resolved.OAuth.ClientMetadataURL != "" {
		clientRecord.ClientSecret = ""
		clientRecord.TokenEndpointAuthMethod = ""
		clientRecord.RevocationAuthMethod = ""
	}
	auth, err := ClientAuthFor(meta, clientRecord, resolved.OAuth)
	if err != nil {
		return CompleteResponse{}, err
	}
	clientRecord.TokenEndpointAuthMethod = auth.TokenEndpointAuthMethod
	clientRecord.RevocationAuthMethod = auth.RevocationAuthMethod
	tokenResponse, err := ExchangeCode(ctx, s.httpClient(), meta.TokenEndpoint, flow.resource, response.Code, flow.redirectURI, flow.verifier, auth)
	persistNow := s.nowTime()
	if err != nil {
		return s.handleExchangeFailure(ctx, flow, err, persistNow, ttl)
	}
	lock, err := s.acquireLock(ctx, flow.issuer, flow.endpoint)
	if err != nil {
		return CompleteResponse{}, err
	}
	defer lock.Unlock()
	return s.persistLogin(ctx, store, lock, flow, clientRecord, auth, meta, resolved.OAuth, tokenResponse, persistNow)
}

func redirectError(flow loginFlow, response AuthorizationResponse) *AuthError {
	message := "authorization server rejected the authorization request"
	if safeAuthErrorCode(response.Error) {
		message = "authorization server returned authorization error " + response.Error
	}
	return &AuthError{
		Kind:     ErrKindReauthRequired,
		Issuer:   flow.issuer,
		Resource: flow.resource,
		Message:  message,
	}
}

func safeAuthErrorCode(value string) bool {
	if value == "" || len(value) > 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if !isHTTPTokenChar(value[i]) {
			return false
		}
	}
	return true
}

func (s *Service) acquireLock(ctx context.Context, issuer, endpoint string) (*TokenLock, error) {
	store, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	if s.Manager != nil {
		return s.Manager.acquireLock(ctx, store, issuer, endpoint)
	}
	if err := ctx.Err(); err != nil {
		return nil, lockWaitAuthError(issuer, endpoint, err)
	}
	lock, err := store.AcquireTokenLock(ctx, issuer, endpoint)
	if err != nil {
		return nil, lockWaitAuthError(issuer, endpoint, err)
	}
	return lock, nil
}

func (s *Service) acquireClientLock(ctx context.Context, issuer, redirectURI string) (*ClientLock, error) {
	store, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	if s.Manager != nil {
		return s.Manager.acquireClientLock(ctx, store, issuer, "", redirectURI)
	}
	if err := ctx.Err(); err != nil {
		return nil, lockWaitAuthError(issuer, "", err)
	}
	lock, err := store.AcquireClientLock(ctx, issuer, redirectURI)
	if err != nil {
		return nil, lockWaitAuthError(issuer, "", err)
	}
	return lock, nil
}

func (s *Service) acquireManualClientLock(ctx context.Context, issuer, endpoint, redirectURI string) (*ClientLock, error) {
	store, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	if s.Manager != nil {
		return s.Manager.acquireManualClientLock(ctx, store, issuer, endpoint, redirectURI)
	}
	if err := ctx.Err(); err != nil {
		return nil, lockWaitAuthError(issuer, endpoint, err)
	}
	lock, err := store.AcquireManualClientLock(ctx, issuer, endpoint, redirectURI)
	if err != nil {
		return nil, lockWaitAuthError(issuer, endpoint, err)
	}
	return lock, nil
}

func (s *Service) acquireChallengeLock(ctx context.Context, store *Store, endpoint string) (*ChallengeLock, error) {
	if s.Manager != nil {
		return s.Manager.acquireChallengeLock(ctx, store, endpoint)
	}
	if err := ctx.Err(); err != nil {
		return nil, lockWaitAuthError("", endpoint, err)
	}
	lock, err := store.AcquireChallengeLock(ctx, endpoint)
	if err != nil {
		return nil, lockWaitAuthError("", endpoint, err)
	}
	return lock, nil
}

func (s *Service) acquireEndpointLock(ctx context.Context, store *Store, endpoint string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, lockWaitAuthError("", endpoint, err)
	}
	waitCtx := ctx
	if s.Manager != nil {
		if timeout := s.Manager.lockTimeout(); timeout > 0 {
			var cancel context.CancelFunc
			waitCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
	}
	release, err := store.acquireEndpointLock(waitCtx, endpoint)
	if err != nil {
		return nil, lockWaitAuthError("", endpoint, err)
	}
	return release, nil
}

func (s *Service) saveProbedChallenge(ctx context.Context, store *Store, record ChallengeRecord, expectedGen challengeClearGen) error {
	record.ResourceMetadataURL = sanitizeChallengeResourceMetadataURL(record.ResourceMetadataURL, record.Endpoint)
	lock, err := s.acquireChallengeLock(ctx, store, record.Endpoint)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	if expectedGen.unusable {
		return nil
	}
	currentGen, err := lock.clearGeneration()
	if err != nil {
		return challengeGenAuthError("", record.Endpoint, err)
	}
	if currentGen != expectedGen {
		return nil
	}
	existing, found, err := lock.Load()
	if err != nil {
		return storageAuthError("", record.Endpoint, "challenge record could not be read", err)
	}
	if found && existing.ConfigFingerprint == record.ConfigFingerprint && record.ObservedAt.Sub(existing.ObservedAt) < defaultFlowTTL {
		if record.ResourceMetadataURL == "" {
			record.ResourceMetadataURL = sanitizeChallengeResourceMetadataURL(existing.ResourceMetadataURL, record.Endpoint)
		}
		record.Scopes = sanitizeChallengeScopes(mergeScopeLists(existing.Scopes, record.Scopes))
		record.RequiredScopes = sanitizeChallengeScopes(mergeScopeLists(existing.RequiredScopes, record.RequiredScopes))
		if existing.ObservedAt.After(record.ObservedAt) {
			record.ObservedAt = existing.ObservedAt
		}
		if existing.ResourceMetadataURL == record.ResourceMetadataURL &&
			slices.Equal(existing.Scopes, record.Scopes) &&
			slices.Equal(existing.RequiredScopes, record.RequiredScopes) &&
			!record.ObservedAt.After(existing.ObservedAt) {
			return nil
		}
	}
	if err := lock.Save(record); err != nil {
		if errors.Is(err, fsatomic.ErrPublished) {
			warnChallengeDurability(record.Endpoint)
		} else {
			return storageAuthError("", record.Endpoint, "challenge record could not be saved", err)
		}
	}
	return nil
}

func (s *Service) handleExchangeFailure(ctx context.Context, flow loginFlow, err error, now time.Time, ttl time.Duration) (CompleteResponse, error) {
	authErr, ok := errors.AsType[*AuthError](err)
	if !ok || authErr.Kind != ErrKindClientRequired {
		return CompleteResponse{}, err
	}
	switch flow.client.Source {
	case ClientSourceConfig:
		return CompleteResponse{}, &AuthError{
			Kind:     ErrKindConfiguration,
			Issuer:   flow.issuer,
			Resource: flow.resource,
			Message:  "authorization server rejected the configured OAuth client",
			Err:      authErr,
		}
	case ClientSourceManual:
		if delErr := s.deleteCachedClient(ctx, flow.issuer, flow.endpoint, flow.redirectURI, flow.client); delErr != nil {
			return CompleteResponse{}, delErr
		}
		continuationID, contErr := s.newContinuation(flow.name, flow.cwd, flow.endpoint, flow.fingerprint, flow.prmURL, flow.issuer, flow.redirectURI, flow.scopes, now, ttl, "")
		if contErr != nil {
			return CompleteResponse{}, contErr
		}
		return CompleteResponse{
			Name:           flow.name,
			Restart:        true,
			ClientRequired: true,
			Continuation:   continuationID,
		}, nil
	case ClientSourceDCR:
		if delErr := s.deleteCachedClient(ctx, flow.issuer, flow.endpoint, flow.redirectURI, flow.client); delErr != nil {
			return CompleteResponse{}, delErr
		}
		return CompleteResponse{Name: flow.name, Restart: true}, nil
	default:
		return CompleteResponse{}, err
	}
}

func sameCachedClientRecord(cached, candidate ClientRecord) bool {
	return cached.Source == candidate.Source &&
		cached.ClientID == candidate.ClientID &&
		cached.ClientSecret == candidate.ClientSecret &&
		cached.Endpoint == candidate.Endpoint &&
		cached.RegistrationAccessToken == candidate.RegistrationAccessToken &&
		cached.RegistrationClientURI == candidate.RegistrationClientURI &&
		equalOptionalTime(cached.ClientSecretExpiresAt, candidate.ClientSecretExpiresAt)
}

func equalOptionalTime(a, b *time.Time) bool {
	switch {
	case a == nil && b == nil:
		return true
	case a == nil || b == nil:
		return false
	default:
		return a.Equal(*b)
	}
}

func (s *Service) deleteCachedClient(ctx context.Context, issuer, endpoint, redirectURI string, rejected ClientRecord) error {
	var (
		lock *ClientLock
		err  error
	)
	if rejected.Source == ClientSourceManual {
		lock, err = s.acquireManualClientLock(ctx, issuer, endpoint, redirectURI)
	} else {
		lock, err = s.acquireClientLock(ctx, issuer, redirectURI)
	}
	if err != nil {
		return err
	}
	defer lock.Unlock()
	cached, found, err := lock.Load()
	if err != nil {
		return storageAuthError(issuer, endpoint, "cached client registration could not be read", err)
	}
	if !found || !sameCachedClientRecord(cached, rejected) {
		return nil
	}
	if err := lock.Delete(); err != nil {
		return storageAuthError(issuer, endpoint, "cached client registration could not be deleted", err)
	}
	return nil
}

func (s *Service) persistLogin(ctx context.Context, store *Store, lock *TokenLock, flow loginFlow, clientRecord ClientRecord, auth ClientAuth, meta AuthServerMeta, cfg Config, tokenResponse TokenResponse, now time.Time) (CompleteResponse, error) {
	existing, found, err := lock.Load()
	if err != nil {
		return CompleteResponse{}, storageAuthError(flow.issuer, flow.endpoint, "stored credential could not be read", err)
	}
	grantedScopes, err := grantedLoginScopes(tokenResponse, flow.scopes)
	if err != nil {
		return CompleteResponse{}, flowConfigurationError(flow.issuer, flow.resource, "token endpoint response contained invalid scopes", err)
	}
	signInID, err := randomURLToken(16)
	if err != nil {
		return CompleteResponse{}, flowConfigurationError(flow.issuer, flow.resource, "sign-in identifier could not be created", err)
	}
	record := TokenRecord{
		Version:                 recordVersion,
		Issuer:                  flow.issuer,
		Endpoint:                flow.endpoint,
		Resource:                flow.resource,
		TokenEndpoint:           meta.TokenEndpoint,
		RevocationEndpoint:      meta.RevocationEndpoint,
		TokenEndpointAuthMethod: auth.TokenEndpointAuthMethod,
		RevocationAuthMethod:    auth.RevocationAuthMethod,
		ClientID:                auth.ClientID,
		ClientSource:            flow.client.Source,
		RedirectURI:             flow.redirectURI,
		RequestedScopes:         slices.Clone(flow.scopes),
		GrantedScopes:           grantedScopes,
		SignInGeneration:        1,
		SignInID:                signInID,
		AccessToken:             tokenResponse.AccessToken,
		TokenType:               tokenResponse.TokenType,
		State:                   TokenStateOK,
	}
	effectiveCfg := cfg
	if flow.manualEntered {
		effectiveCfg.ClientID = record.ClientID
		effectiveCfg.ClientMetadataURL = ""
	}
	if found && configuredClientMismatch(effectiveCfg, existing) == nil && existing.Resource == record.Resource {
		record.PendingRequiredScopes = remainingPendingScopes(existing.PendingRequiredScopes, grantedScopes)
	}
	if clientSupportsRefresh(clientRecord, cfg) {
		record.RefreshToken = tokenResponse.RefreshToken
	}
	if tokenResponse.ExpiresIn != nil {
		expiry := now.Add(*tokenResponse.ExpiresIn)
		record.Expiry = &expiry
	}

	var (
		clientLock    *ClientLock
		restoreClient func() error
	)
	if flow.client.Source == ClientSourceManual || flow.client.Source == ClientSourceDCR {
		cacheRecord := flow.client
		cacheRecord.Version = recordVersion
		cacheRecord.Issuer = flow.issuer
		cacheRecord.RedirectURI = flow.redirectURI
		cacheRecord.TokenEndpointAuthMethod = auth.TokenEndpointAuthMethod
		cacheRecord.RevocationAuthMethod = auth.RevocationAuthMethod
		var lockErr error
		if cacheRecord.Source == ClientSourceManual {
			cacheRecord.ClientSecret = clientRecord.ClientSecret
			cacheRecord.Endpoint = flow.endpoint
			clientLock, lockErr = s.acquireManualClientLock(ctx, flow.issuer, flow.endpoint, flow.redirectURI)
		} else {
			clientLock, lockErr = s.acquireClientLock(ctx, flow.issuer, flow.redirectURI)
		}
		if lockErr != nil {
			return CompleteResponse{}, lockErr
		}
		defer clientLock.Unlock()
		if cacheRecord.Source == ClientSourceDCR {
			manualLock, manualLockErr := s.acquireManualClientLock(ctx, flow.issuer, flow.endpoint, flow.redirectURI)
			if manualLockErr != nil {
				return CompleteResponse{}, manualLockErr
			}
			_, manualFound, manualLoadErr := manualLock.Load()
			manualLock.Unlock()
			if manualLoadErr != nil {
				return CompleteResponse{}, storageAuthError(flow.issuer, flow.endpoint, "cached client registration could not be read", manualLoadErr)
			}
			if manualFound {
				return CompleteResponse{Name: flow.name, Restart: true}, nil
			}
		}
		cached, cacheFound, cacheLoadErr := clientLock.Load()
		if cacheLoadErr != nil {
			return CompleteResponse{}, storageAuthError(flow.issuer, flow.endpoint, "cached client registration could not be read", cacheLoadErr)
		}
		shouldSave := !cacheFound
		if cacheFound {
			switch cacheRecord.Source {
			case ClientSourceDCR:
				shouldSave = sameCachedClientRecord(cached, cacheRecord)
			case ClientSourceManual:
				if sameCachedClientRecord(cached, cacheRecord) {
					shouldSave = true
				} else if flow.manualEntered {
					if cached.Source == ClientSourceDCR {
						shouldSave = true
					} else if flow.baselineClient != nil && sameCachedClientRecord(cached, *flow.baselineClient) {
						shouldSave = true
					}
				}
			}
		}
		requiresCachedSecret := clientAuthRequiresSecret(auth.TokenEndpointAuthMethod) ||
			clientAuthRequiresSecret(auth.RevocationAuthMethod) ||
			cacheRecord.ClientSecret != ""
		if !shouldSave && requiresCachedSecret && (!cacheFound || cached.ClientID != cacheRecord.ClientID || cached.ClientSecret == "") {
			return CompleteResponse{Name: flow.name, Restart: true}, nil
		}
		clientChanged := shouldSave && (!cacheFound || !sameCachedClientRecord(cached, cacheRecord))
		restoreClient = func() error {
			if !clientChanged {
				return nil
			}
			var restoreErr error
			if cacheFound {
				restoreErr = clientLock.Save(cached)
			} else {
				restoreErr = clientLock.Delete()
			}
			if restoreErr == nil {
				return nil
			}
			if errors.Is(restoreErr, fsatomic.ErrPublished) {
				warnClientDurability(flow.issuer)
				return nil
			}
			return storageAuthError(flow.issuer, flow.endpoint, "client registration could not be restored", restoreErr)
		}
		if shouldSave {
			if saveErr := clientLock.Save(cacheRecord); saveErr != nil {
				if errors.Is(saveErr, fsatomic.ErrPublished) {
					warnClientDurability(flow.issuer)
				} else {
					return CompleteResponse{}, storageAuthError(flow.issuer, flow.endpoint, "client registration could not be saved", saveErr)
				}
			}
		}
	}
	failPrePublication := func(primary error) error {
		if restoreClient == nil {
			return primary
		}
		if restoreErr := restoreClient(); restoreErr != nil {
			return errors.Join(primary, restoreErr)
		}
		return primary
	}
	endpointRelease, err := s.acquireEndpointLock(ctx, store, flow.endpoint)
	if err != nil {
		return CompleteResponse{}, failPrePublication(err)
	}
	endpointRecords, listErr := store.ListTokens(flow.endpoint)
	if listErr != nil {
		endpointRelease()
		return CompleteResponse{}, failPrePublication(storageAuthError(flow.issuer, flow.endpoint, "stored credentials could not be read", listErr))
	}
	var maxGen int64
	if found {
		maxGen = existing.SignInGeneration
	}
	for _, other := range endpointRecords {
		if other.SignInGeneration > maxGen {
			maxGen = other.SignInGeneration
		}
	}
	record.SignInGeneration = maxGen + 1
	saveRecordErr := lock.Save(record)
	endpointRelease()
	if saveRecordErr != nil {
		if errors.Is(saveRecordErr, fsatomic.ErrPublished) {
			warnRecordDurability(record)
		} else {
			return CompleteResponse{}, failPrePublication(storageAuthError(flow.issuer, flow.endpoint, "stored credential could not be saved", saveRecordErr))
		}
	}
	if clientLock != nil {
		clientLock.Unlock()
	}
	if err := s.clearLoginChallenge(ctx, store, flow.endpoint, flow.fingerprint, now); err != nil {
		warnChallengeCleanup(flow.endpoint, err)
	}
	return CompleteResponse{Name: flow.name}, nil
}

func warnChallengeCleanup(endpoint string, err error) {
	displayEndpoint := SanitizeURLForDisplay(endpoint)
	if authErr, ok := errors.AsType[*AuthError](err); ok {
		slog.Warn("MCP OAuth post-login challenge cleanup failed",
			"endpoint", displayEndpoint,
			"kind", authErr.Kind,
			"reason", authErr.Message,
		)
		return
	}
	slog.Warn("MCP OAuth post-login challenge cleanup failed", "endpoint", displayEndpoint)
}

func (s *Service) clearLoginChallenge(ctx context.Context, store *Store, endpoint, fingerprint string, now time.Time) error {
	lock, err := s.acquireChallengeLock(ctx, store, endpoint)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	existing, found, err := lock.Load()
	if err != nil {
		return storageAuthError("", endpoint, "challenge record could not be read", err)
	}
	if !found {
		if bumpErr := lock.bumpClearGeneration(); bumpErr != nil {
			return challengeGenUpdateAuthError(endpoint, bumpErr)
		}
		return nil
	}
	validMetadataURL := sanitizeChallengeResourceMetadataURL(existing.ResourceMetadataURL, endpoint)
	if existing.ConfigFingerprint == fingerprint && validMetadataURL != "" && now.Sub(existing.ObservedAt) < defaultFlowTTL {
		if existing.ResourceMetadataURL == validMetadataURL && len(existing.Scopes) == 0 && len(existing.RequiredScopes) == 0 {
			if bumpErr := lock.bumpClearGeneration(); bumpErr != nil {
				return challengeGenUpdateAuthError(endpoint, bumpErr)
			}
			return nil
		}
		cleaned := *existing
		cleaned.ResourceMetadataURL = validMetadataURL
		cleaned.Scopes = nil
		cleaned.RequiredScopes = nil
		if err := lock.Save(cleaned); err != nil {
			if errors.Is(err, fsatomic.ErrPublished) {
				warnChallengeDurability(endpoint)
			} else {
				return storageAuthError("", endpoint, "challenge record could not be updated", err)
			}
		}
		if bumpErr := lock.bumpClearGeneration(); bumpErr != nil {
			return challengeGenUpdateAuthError(endpoint, bumpErr)
		}
		return nil
	}
	if err := lock.Delete(); err != nil {
		return storageAuthError("", endpoint, "challenge record could not be deleted", err)
	}
	if bumpErr := lock.bumpClearGeneration(); bumpErr != nil {
		return challengeGenUpdateAuthError(endpoint, bumpErr)
	}
	return nil
}

func grantedLoginScopes(response TokenResponse, requested []string) ([]string, error) {
	if strings.TrimSpace(response.Scope) == "" {
		return slices.Clone(requested), nil
	}
	return normalizeRequestedScopes(strings.Fields(response.Scope))
}

func remainingPendingScopes(pending, granted []string) []string {
	if len(pending) == 0 {
		return nil
	}
	var remaining []string
	for _, scope := range pending {
		if !slices.Contains(granted, scope) {
			remaining = append(remaining, scope)
		}
	}
	return remaining
}

func clientSupportsRefresh(record ClientRecord, cfg Config) bool {
	switch {
	case record.Source == ClientSourceDCR:
		return slices.Contains(record.GrantTypes, grantTypeRefreshToken)
	case record.Source == ClientSourceConfig && cfg.ClientMetadataURL != "" && record.ClientID == cfg.ClientMetadataURL:
		return len(record.GrantTypes) == 0 || slices.Contains(record.GrantTypes, grantTypeRefreshToken)
	default:
		return true
	}
}

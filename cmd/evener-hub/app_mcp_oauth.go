package hub

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/mcpprobe"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/mcpresolve"
)

const hubMCPAuthHTTPTimeout = 30 * time.Second

// hubMCPAuthController owns the hub's host-local MCP OAuth store, login
// service, and authenticator. It resolves servers through the shared
// host/directory resolver so overview, login, completion, and logout agree.
type hubMCPAuthController struct {
	cfg        hubcore.WebConfig
	store      *mcpauth.Store
	tokens     *mcpauth.TokenManager
	service    *mcpauth.Service
	auth       *mcpauth.Authenticator
	httpClient *http.Client
}

func newHubMCPAuthController(cfg hubcore.WebConfig) (*hubMCPAuthController, error) {
	root := mcpauth.CleanStoreRoot(cfg.MCPOAuthStoreRoot)
	if root == "" {
		resolved, err := mcpauth.DefaultStoreRoot()
		if err != nil {
			return nil, err
		}
		root = resolved
	}
	store, err := mcpauth.OpenStore(root)
	if err != nil {
		return nil, err
	}
	httpClient := &http.Client{Timeout: hubMCPAuthHTTPTimeout}
	tokens := mcpauth.NewTokenManager(store, mcpauth.ManagerOptions{HTTPClient: httpClient})
	auth := mcpauth.NewAuthenticator(store, httpClient)
	auth.Manager = tokens
	c := &hubMCPAuthController{
		cfg:        cfg,
		store:      store,
		tokens:     tokens,
		auth:       auth,
		httpClient: httpClient,
	}
	c.service = mcpauth.NewService(store, httpClient, c.resolveServer)
	c.service.Manager = tokens
	c.service.FlowTTL = hubAuthFlowTTL
	return c, nil
}

// DrainPendingRefreshes waits for detached MCP OAuth refresh rotations to
// settle within the authenticator's bounded drain timeout.
func (c *hubMCPAuthController) DrainPendingRefreshes() error {
	if c == nil || c.auth == nil {
		return nil
	}
	drainCtx, cancel := context.WithTimeout(context.Background(), c.auth.RefreshDrainTimeout())
	defer cancel()
	return c.auth.WaitPendingRefreshes(drainCtx)
}

// Overview resolves the host/directory server set, probes each server with
// the shared OAuth authenticator, and combines store status and live challenge
// records into the Settings MCP overview shape.
func (c *hubMCPAuthController) Overview(ctx context.Context, params appwire.MCPOverviewParams) (appwire.SettingsMCPOverview, error) {
	result, diagnostics, err := c.resolveConfigs(ctx, params.CWD)
	if err != nil {
		//nolint:nilerr // resolution failures are reported in the overview's Error field, matching evener/settings/overview
		return appwire.SettingsMCPOverview{Error: err.Error()}, nil
	}
	diagnostics = append(diagnostics, result.Warnings...)
	results := mcpprobe.Probe(ctx, result.Configs, mcpprobe.ProbeOptions{
		Auth:       c.auth,
		HTTPClient: c.httpClient,
	})
	now := time.Now()
	servers := make([]appwire.SettingsMCPServerEntry, 0, len(result.Configs))
	for i, cfg := range result.Configs {
		entry := appwire.SettingsMCPServerEntry{
			Name:      cfg.Name,
			Transport: results[i].Transport,
			Status:    results[i].Status,
			Error:     results[i].Error,
		}
		if cfg.OAuthEligible() {
			c.fillOverviewOAuth(ctx, &entry, cfg, results[i], now)
		}
		servers = append(servers, entry)
	}
	slices.SortFunc(servers, func(a, b appwire.SettingsMCPServerEntry) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return appwire.SettingsMCPOverview{
		Servers: servers,
		Error:   strings.Join(diagnostics, "\n"),
	}, nil
}

func (c *hubMCPAuthController) fillOverviewOAuth(ctx context.Context, entry *appwire.SettingsMCPServerEntry, cfg mcpconfig.ServerConfig, probe mcpprobe.Result, now time.Time) {
	endpoint, err := mcpauth.CanonicalEndpoint(cfg.URL)
	if err != nil {
		return
	}
	entry.OAuthEligible = true
	oauthCfg := mcpOAuthConfig(cfg)
	fingerprint := mcpauth.EndpointFingerprint(endpoint, &oauthCfg)
	entry.EndpointFingerprint = fingerprint

	status, statusErr := c.tokens.StatusForConfig(ctx, endpoint, oauthCfg)
	if statusErr != nil {
		entry.Error = appendEntryError(entry.Error, "MCP OAuth status could not be read")
		if mcpauth.ValidateConfig(&oauthCfg) == nil &&
			!errors.Is(statusErr, context.Canceled) &&
			!errors.Is(statusErr, context.DeadlineExceeded) {
			entry.OAuthNeedsReset = true
		}
	}
	challenge, challengeErr := c.liveChallenge(endpoint, fingerprint, now)
	if challengeErr != nil {
		entry.Error = appendEntryError(entry.Error, "MCP OAuth challenge record could not be read")
		entry.OAuthNeedsReset = true
	}
	if statusErr == nil {
		state := status.State
		effectiveStatus := status
		probeNeedsAuth := entry.Status == "needs_auth" && probe.AuthErrorKind != mcpauth.ErrKindInsufficientScope
		issuerChanged := entry.Status == "needs_auth" && probe.AuthIssuer != "" && status.Issuer != "" && probe.AuthIssuer != status.Issuer
		insufficientScopeIssuerChanged := issuerChanged && probe.AuthErrorKind == mcpauth.ErrKindInsufficientScope
		staleStatus := probeNeedsAuth && (issuerChanged || (status.State != mcpauth.AuthStateUnsigned && probe.AuthErrorKind == mcpauth.ErrKindNeedsAuth))
		switch {
		case insufficientScopeIssuerChanged:
			issuerStatus, issuerErr := c.tokens.StatusForIssuer(ctx, endpoint, probe.AuthIssuer, oauthCfg)
			if issuerErr != nil {
				entry.Error = appendEntryError(entry.Error, "MCP OAuth status could not be read")
				if mcpauth.ValidateConfig(&oauthCfg) == nil &&
					!errors.Is(issuerErr, context.Canceled) &&
					!errors.Is(issuerErr, context.DeadlineExceeded) {
					entry.OAuthNeedsReset = true
				}
				state = mcpauth.AuthStateNeedsAuth
				effectiveStatus = mcpauth.Status{
					State:  state,
					Issuer: probe.AuthIssuer,
				}
			} else if issuerStatus.Issuer == probe.AuthIssuer {
				effectiveStatus = issuerStatus
				state = issuerStatus.State
			} else {
				state = mcpauth.AuthStateNeedsAuth
				effectiveStatus = mcpauth.Status{
					State:  state,
					Issuer: probe.AuthIssuer,
				}
			}
		case staleStatus:
			if issuerChanged && probe.AuthErrorKind == mcpauth.ErrKindReauthRequired {
				state = mcpauth.AuthStateReauthRequired
				issuerStatus, issuerErr := c.tokens.StatusForIssuer(ctx, endpoint, probe.AuthIssuer, oauthCfg)
				if issuerErr != nil {
					entry.Error = appendEntryError(entry.Error, "MCP OAuth status could not be read")
					if mcpauth.ValidateConfig(&oauthCfg) == nil &&
						!errors.Is(issuerErr, context.Canceled) &&
						!errors.Is(issuerErr, context.DeadlineExceeded) {
						entry.OAuthNeedsReset = true
					}
					effectiveStatus = mcpauth.Status{
						State:  state,
						Issuer: probe.AuthIssuer,
					}
				} else if issuerStatus.Issuer == probe.AuthIssuer {
					effectiveStatus = issuerStatus
					effectiveStatus.State = state
				} else {
					effectiveStatus = mcpauth.Status{
						State:  state,
						Issuer: probe.AuthIssuer,
					}
				}
			} else {
				state = mcpauth.AuthStateNeedsAuth
				effectiveStatus = mcpauth.Status{
					State:  state,
					Issuer: probe.AuthIssuer,
				}
			}
		case state == mcpauth.AuthStateSignedIn && probeNeedsAuth && probe.AuthErrorKind == mcpauth.ErrKindReauthRequired:
			state = mcpauth.AuthStateReauthRequired
		case state == mcpauth.AuthStateUnsigned && (entry.Status == "needs_auth" || challenge != nil):
			state = mcpauth.AuthStateNeedsAuth
			if effectiveStatus.Issuer == "" && probe.AuthIssuer != "" {
				effectiveStatus.Issuer = probe.AuthIssuer
			}
		}
		entry.OAuthState = string(state)
		entry.Issuer = effectiveStatus.Issuer
		entry.GrantedScopes = slices.Clone(effectiveStatus.GrantedScopes)
		entry.DeniedScopeSets = cloneScopeSets(effectiveStatus.DeniedScopeSets)
		entry.RequiredScopes = mcpOverviewRequiredScopes(effectiveStatus, state, challenge)
		return
	}
	if entry.Status == "needs_auth" || challenge != nil {
		entry.OAuthState = string(mcpauth.AuthStateNeedsAuth)
		if probe.AuthIssuer != "" {
			entry.Issuer = probe.AuthIssuer
		}
	}
	entry.RequiredScopes = mcpOverviewRequiredScopes(mcpauth.Status{}, mcpauth.AuthStateNeedsAuth, challenge)
}

func (c *hubMCPAuthController) liveChallenge(endpoint, fingerprint string, now time.Time) (*mcpauth.ChallengeRecord, error) {
	record, found, err := c.store.LoadChallenge(endpoint)
	if err != nil {
		return nil, err
	}
	if !found || record.Endpoint != endpoint || record.ConfigFingerprint != fingerprint {
		return nil, nil
	}
	if now.Sub(record.ObservedAt) >= hubAuthFlowTTL {
		return nil, nil
	}
	return record, nil
}

func mcpOverviewRequiredScopes(status mcpauth.Status, state mcpauth.ServerAuthState, challenge *mcpauth.ChallengeRecord) []string {
	granted := make(map[string]bool, len(status.GrantedScopes))
	for _, scope := range status.GrantedScopes {
		granted[scope] = true
	}
	denied := make(map[string]bool)
	for _, set := range status.DeniedScopeSets {
		for _, scope := range set {
			denied[scope] = true
		}
	}
	seen := make(map[string]bool)
	var required []string
	add := func(scope string) {
		if scope == "" || granted[scope] || denied[scope] || seen[scope] {
			return
		}
		seen[scope] = true
		required = append(required, scope)
	}
	for _, scope := range status.PendingRequiredScopes {
		add(scope)
	}
	if challenge != nil {
		if state != mcpauth.AuthStateSignedIn {
			for _, scope := range challenge.Scopes {
				add(scope)
			}
		}
		for _, scope := range challenge.RequiredScopes {
			add(scope)
		}
	}
	return required
}

func cloneScopeSets(sets [][]string) [][]string {
	if len(sets) == 0 {
		return nil
	}
	cloned := make([][]string, len(sets))
	for i, set := range sets {
		cloned[i] = slices.Clone(set)
	}
	return cloned
}

func appendEntryError(existing, detail string) string {
	switch {
	case existing == "":
		return detail
	case detail == "":
		return existing
	default:
		return existing + "; " + detail
	}
}

func mcpOAuthConfig(cfg mcpconfig.ServerConfig) mcpauth.Config {
	if cfg.OAuth == nil {
		return mcpauth.Config{}
	}
	return *cfg.OAuth
}

// Login starts or retries an interactive login flow for one resolved server.
func (c *hubMCPAuthController) Login(ctx context.Context, params appwire.MCPServerOAuthLoginParams) (appwire.MCPServerOAuthLoginResponse, error) {
	cwd := params.CWD
	if cwd == "" && params.Continuation == "" {
		cwd = mcpOverviewDiscoveryDir(c.cfg)
	}
	resp, err := c.service.BeginLogin(ctx, mcpauth.BeginLoginRequest{
		Name:                        params.Name,
		CWD:                         cwd,
		ExpectedEndpointFingerprint: params.ExpectedEndpointFingerprint,
		ClientID:                    params.ClientID,
		ClientSecret:                params.ClientSecret,
		Scopes:                      params.Scopes,
		Issuer:                      params.Issuer,
		Continuation:                params.Continuation,
	})
	if err != nil {
		return appwire.MCPServerOAuthLoginResponse{}, mcpOAuthRequestRefusal(err)
	}
	return appwire.MCPServerOAuthLoginResponse{
		Name:           resp.Name,
		AuthURL:        resp.AuthURL,
		FlowID:         resp.FlowID,
		RedirectURI:    resp.RedirectURI,
		Continuation:   resp.Continuation,
		Issuer:         resp.Issuer,
		Resource:       resp.Resource,
		Scopes:         slices.Clone(resp.Scopes),
		ClientRequired: resp.ClientRequired,
	}, nil
}

// Complete finishes a live login flow with the pasted authorization redirect.
func (c *hubMCPAuthController) Complete(ctx context.Context, params appwire.MCPServerOAuthCompleteParams) (appwire.MCPServerOAuthCompleteResponse, error) {
	resp, err := c.service.CompleteLogin(ctx, mcpauth.CompleteLoginRequest{
		Name:        params.Name,
		FlowID:      params.FlowID,
		RedirectURL: params.RedirectURL,
	})
	if err != nil {
		return appwire.MCPServerOAuthCompleteResponse{}, mcpOAuthRequestRefusal(err)
	}
	return appwire.MCPServerOAuthCompleteResponse{
		Name:           resp.Name,
		Restart:        resp.Restart,
		ClientRequired: resp.ClientRequired,
		Continuation:   resp.Continuation,
	}, nil
}

// Logout removes host-local credentials for the server name's current
// endpoint. A stale expected fingerprint is refused before revocation or
// deletion; a revocation failure returns success with a sanitized warning.
func (c *hubMCPAuthController) Logout(ctx context.Context, params appwire.MCPServerOAuthLogoutParams) (appwire.MCPServerOAuthLogoutResponse, error) {
	name := strings.TrimSpace(params.Name)
	if name == "" {
		return appwire.MCPServerOAuthLogoutResponse{}, appwire.InvalidParams("MCP server name is required")
	}
	cwd := params.CWD
	if cwd == "" {
		cwd = mcpOverviewDiscoveryDir(c.cfg)
	}
	resolved, err := c.resolveServer(ctx, name, cwd)
	if err != nil {
		return appwire.MCPServerOAuthLogoutResponse{}, mcpOAuthRequestRefusal(err)
	}
	if params.ExpectedEndpointFingerprint != "" && params.ExpectedEndpointFingerprint != resolved.Fingerprint {
		return appwire.MCPServerOAuthLogoutResponse{}, endpointConflict("%s no longer resolves to the endpoint this sign-out was confirmed for: refresh the server list and try again", name)
	}
	result, err := c.tokens.LogoutWithConfig(ctx, resolved.Endpoint, resolved.OAuth)
	if err != nil {
		return appwire.MCPServerOAuthLogoutResponse{}, mcpOAuthLogoutRefusal(err)
	}
	return appwire.MCPServerOAuthLogoutResponse{Removed: result.Removed, Warning: result.Warning}, nil
}

func (c *hubMCPAuthController) resolveConfigs(ctx context.Context, cwd string) (mcpresolve.Result, []string, error) {
	if cwd == "" {
		cwd = mcpOverviewDiscoveryDir(c.cfg)
	}
	inputs, diagnostics := mcpOverviewResolveInputs(c.cfg, cwd)
	result, err := mcpresolve.Resolve(ctx, inputs)
	if err != nil {
		return mcpresolve.Result{}, diagnostics, err
	}
	return result, diagnostics, nil
}

func (c *hubMCPAuthController) resolveServer(ctx context.Context, name, cwd string) (mcpauth.ResolvedServer, error) {
	result, _, err := c.resolveConfigs(ctx, cwd)
	if err != nil {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP server configuration could not be resolved",
			Err:     err,
		}
	}
	server, ok := mcpresolve.Find(result.Configs, strings.TrimSpace(name))
	if !ok {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP server is not configured",
		}
	}
	return resolvedServerForOAuth(server)
}

func resolvedServerForOAuth(cfg mcpconfig.ServerConfig) (mcpauth.ResolvedServer, error) {
	if !cfg.OAuthEligible() {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP server is not eligible for OAuth",
		}
	}
	endpoint, err := mcpauth.CanonicalEndpoint(cfg.URL)
	if err != nil {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP endpoint is invalid for OAuth",
			Err:     err,
		}
	}
	oauthCfg := mcpOAuthConfig(cfg)
	return mcpauth.ResolvedServer{
		Name:        cfg.Name,
		Endpoint:    endpoint,
		Transport:   cfg.Type,
		Headers:     maps.Clone(cfg.Headers),
		Fingerprint: mcpauth.EndpointFingerprint(endpoint, &oauthCfg),
		OAuth:       oauthCfg,
	}, nil
}

func mcpOAuthRequestRefusal(err error) error {
	authErr, ok := errors.AsType[*mcpauth.AuthError](err)
	if !ok {
		return appwire.InternalError("MCP OAuth request failed")
	}
	message := authErr.Message
	if message == "" {
		message = "MCP OAuth request failed"
	}
	if authErr.Kind.NeedsUserAuth() {
		return wireRefusal(appwire.Conflict, errors.New(message))
	}
	switch authErr.Kind {
	case mcpauth.ErrKindEndpointMoved:
		return endpointConflict("%s", message)
	case mcpauth.ErrKindFlowExpired:
		return wireRefusal(appwire.Conflict, errors.New(message))
	case mcpauth.ErrKindConfiguration:
		return invalidParamsFor(errors.New(message))
	case mcpauth.ErrKindTransient:
		return appwire.Unavailable(message)
	default:
		return appwire.InternalError(message)
	}
}

func mcpOAuthLogoutRefusal(err error) error {
	if authErr, ok := errors.AsType[*mcpauth.AuthError](err); ok && authErr.Message != "" {
		return appwire.InternalError(authErr.Message)
	}
	return appwire.InternalError("MCP server sign-out failed")
}

func mcpOAuthSanitizedErrorText(err error) string {
	if err == nil {
		return ""
	}
	var wire appwire.WireError
	if errors.As(err, &wire) && wire.Message != "" {
		return wire.Message
	}
	if authErr, ok := errors.AsType[*mcpauth.AuthError](err); ok && authErr.Message != "" {
		return authErr.Message
	}
	return "MCP OAuth completion failed"
}

func mcpOAuthLoginCompletedNotification(params appwire.MCPServerOAuthCompleteParams, resp appwire.MCPServerOAuthCompleteResponse, err error) appwire.NotifyMCPServerOAuthLoginCompletedParams {
	name := resp.Name
	if name == "" {
		name = strings.TrimSpace(params.Name)
	}
	if err != nil {
		return appwire.NotifyMCPServerOAuthLoginCompletedParams{
			Name:    name,
			Success: false,
			Error:   mcpOAuthSanitizedErrorText(err),
		}
	}
	if resp.ClientRequired {
		return appwire.NotifyMCPServerOAuthLoginCompletedParams{
			Name:    name,
			Success: false,
			Error:   "client registration is required; start sign-in again",
		}
	}
	if resp.Restart {
		return appwire.NotifyMCPServerOAuthLoginCompletedParams{
			Name:    name,
			Success: false,
			Error:   "sign-in configuration changed; start sign-in again",
		}
	}
	return appwire.NotifyMCPServerOAuthLoginCompletedParams{Name: name, Success: true}
}

func registerMCPOAuthHandlers(server *appserver.Server, c *hubMCPAuthController, notify func(appwire.NotifyMCPServerOAuthLoginCompletedParams)) {
	unavailable := func() error { return appwire.InternalError("MCP OAuth is unavailable on this host") }
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerMCPOverview, func(ctx context.Context, params appwire.MCPOverviewParams) (appwire.SettingsMCPOverview, error) {
		if c == nil {
			return appwire.SettingsMCPOverview{Error: "MCP OAuth is unavailable on this host"}, nil
		}
		return c.Overview(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodMCPServerOAuthLogin, func(ctx context.Context, params appwire.MCPServerOAuthLoginParams) (appwire.MCPServerOAuthLoginResponse, error) {
		if c == nil {
			return appwire.MCPServerOAuthLoginResponse{}, unavailable()
		}
		return c.Login(ctx, params)
	})
	appserver.HandleTyped(server.Router(), appwire.MethodMCPServerOAuthComplete, func(ctx context.Context, params appwire.MCPServerOAuthCompleteParams) (appwire.MCPServerOAuthCompleteResponse, error) {
		if c == nil {
			return appwire.MCPServerOAuthCompleteResponse{}, unavailable()
		}
		resp, err := c.Complete(ctx, params)
		if notify != nil {
			notify(mcpOAuthLoginCompletedNotification(params, resp, err))
		}
		return resp, err
	})
	appserver.HandleTyped(server.Router(), appwire.MethodMCPServerOAuthLogout, func(ctx context.Context, params appwire.MCPServerOAuthLogoutParams) (appwire.MCPServerOAuthLogoutResponse, error) {
		if c == nil {
			return appwire.MCPServerOAuthLogoutResponse{}, unavailable()
		}
		return c.Logout(ctx, params)
	})
}

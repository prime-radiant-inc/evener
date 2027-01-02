package hub

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/mcpprobe"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/mcpresolve"
	"primeradiant.com/evener/internal/mcpstatus"
)

const hubMCPAuthHTTPTimeout = 30 * time.Second

// hubMCPAuthController owns the hub's host-local MCP OAuth store, login
// service, and authenticator. It resolves servers through the shared
// host/directory resolver so overview, login, completion, and logout agree.
type hubMCPAuthController struct {
	cfg        hubcore.WebConfig
	httpClient *http.Client

	mu        sync.Mutex
	storeRoot string
	store     *mcpauth.Store
	tokens    *mcpauth.TokenManager
	service   *mcpauth.Service
	auth      *mcpauth.Authenticator
	storeErr  error
}

type hubMCPAuthState struct {
	store   *mcpauth.Store
	tokens  *mcpauth.TokenManager
	service *mcpauth.Service
	auth    *mcpauth.Authenticator
	err     error
}

// newHubMCPAuthController returns a non-nil controller even when the
// credential store cannot be opened, so non-OAuth overview rows still resolve
// and probe; the controller reports the store failure sanitized instead.
func newHubMCPAuthController(cfg hubcore.WebConfig) (*hubMCPAuthController, error) {
	httpClient := cfg.MCPOAuthHTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: hubMCPAuthHTTPTimeout}
	}
	c := &hubMCPAuthController{cfg: cfg, httpClient: httpClient}
	state := c.authState()
	if state.err != nil {
		return c, state.err
	}
	return c, nil
}

// authState returns the wired OAuth components, retrying the credential store
// open after an initial failure so later requests recover without a restart.
func (c *hubMCPAuthController) authState() hubMCPAuthState {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store == nil {
		c.openStoreLocked()
	}
	return hubMCPAuthState{
		store:   c.store,
		tokens:  c.tokens,
		service: c.service,
		auth:    c.auth,
		err:     c.storeErr,
	}
}

func (c *hubMCPAuthController) openStoreLocked() {
	root := c.storeRoot
	if root == "" {
		root = mcpauth.CleanStoreRoot(c.cfg.MCPOAuthStoreRoot)
		if root == "" {
			resolved, err := mcpauth.DefaultStoreRoot()
			if err != nil {
				c.storeErr = err
				return
			}
			root = resolved
		}
		c.storeRoot = root
	}
	store, err := mcpauth.OpenStore(root)
	if err != nil {
		c.storeErr = err
		return
	}
	tokens := mcpauth.NewTokenManager(store, mcpauth.ManagerOptions{HTTPClient: c.httpClient})
	auth := mcpauth.NewAuthenticator(store, c.httpClient)
	auth.Manager = tokens
	service := mcpauth.NewService(store, c.httpClient, c.resolveServer)
	service.Manager = tokens
	service.FlowTTL = hubAuthFlowTTL
	c.store = store
	c.tokens = tokens
	c.auth = auth
	c.service = service
	c.storeErr = nil
}

// DrainPendingRefreshes waits for detached MCP OAuth refresh rotations to
// settle within the authenticator's bounded drain timeout.
func (c *hubMCPAuthController) DrainPendingRefreshes() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	auth := c.auth
	c.mu.Unlock()
	if auth == nil {
		return nil
	}
	drainCtx, cancel := context.WithTimeout(context.Background(), auth.RefreshDrainTimeout())
	defer cancel()
	return auth.WaitPendingRefreshes(drainCtx)
}

func (c *hubMCPAuthController) storeUnavailableDiagnostic(err error) string {
	const message = "MCP OAuth credential store is unavailable"
	if err == nil {
		return message
	}
	if detail := mcpauth.SafeDiagnostic(err); detail != "" {
		return message + ": " + detail
	}
	return message
}

func (c *hubMCPAuthController) storeUnavailableError() error {
	return appwire.Unavailable("MCP OAuth credential store is unavailable")
}

// resolveDir selects the working directory for a request and refuses a
// non-empty directory that does not exist or is not a directory, matching the
// CLI's explicit --dir validation so a stale path cannot resolve user-global
// servers.
func (c *hubMCPAuthController) resolveDir(cwd string) (string, error) {
	if cwd == "" {
		cwd = mcpOverviewDiscoveryDir(c.cfg)
	}
	if cwd == "" {
		return "", nil
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return "", &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP working directory could not be opened",
		}
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP working directory could not be opened",
		}
	}
	if !info.IsDir() {
		return "", &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP working directory is not a directory",
		}
	}
	return abs, nil
}

// Overview resolves the host/directory server set, probes each server with
// the shared OAuth authenticator, and combines store status and live challenge
// records into the Settings MCP overview shape.
func (c *hubMCPAuthController) Overview(ctx context.Context, params appwire.MCPOverviewParams) (appwire.SettingsMCPOverview, error) {
	state := c.authState()
	dir, err := c.resolveDir(params.CWD)
	if err != nil {
		//nolint:nilerr // resolution failures are reported in the overview's Error field, matching evener/settings/overview
		return appwire.SettingsMCPOverview{Error: err.Error()}, nil
	}
	result, diagnostics, err := c.resolveConfigsAt(ctx, dir)
	if err != nil {
		//nolint:nilerr // resolution failures are reported in the overview's Error field, matching evener/settings/overview
		return appwire.SettingsMCPOverview{Error: err.Error()}, nil
	}
	diagnostics = append(diagnostics, result.Warnings...)
	if state.err != nil {
		diagnostics = append(diagnostics, c.storeUnavailableDiagnostic(state.err))
	}
	probeConfigs := mcpprobe.AnchorRelativeCommands(result.Configs, dir)
	for i := range probeConfigs {
		if probeConfigs[i].OAuthEligible() {
			if _, ok := hubMCPOAuthEndpoint(probeConfigs[i]); !ok {
				probeConfigs[i].DisableOAuth = true
			}
		}
	}
	probeOptions := mcpprobe.ProbeOptions{}
	if launchPath, ok := result.LaunchEnv["PATH"]; ok {
		probeOptions.LookupPath = mcpprobe.LaunchLookupPath(launchPath, dir)
	}
	if state.auth != nil {
		probeOptions.Auth = state.auth
		probeOptions.HTTPClient = c.httpClient
	} else if c.cfg.MCPOAuthHTTPClient != nil {
		// The OAuth-aware probe path rejects OAuth-eligible servers without an
		// authenticator, so an anonymous probe with an injected client masks
		// eligibility on its own copy of the configs.
		probeOptions.HTTPClient = c.httpClient
		for i := range probeConfigs {
			probeConfigs[i].DisableOAuth = true
		}
	}
	results := mcpprobe.Probe(ctx, probeConfigs, probeOptions)
	now := time.Now()
	servers := make([]appwire.SettingsMCPServerEntry, 0, len(result.Configs))
	for i, cfg := range result.Configs {
		entry := appwire.SettingsMCPServerEntry{
			Name:      cfg.Name,
			Transport: results[i].Transport,
			Status:    results[i].Status,
			Error:     results[i].Error,
		}
		if endpoint, ok := hubMCPOAuthEndpoint(cfg); ok {
			c.fillOverviewOAuth(ctx, &entry, cfg, endpoint, results[i], now, state)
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

// hubMCPOAuthEndpoint returns the canonical endpoint when cfg is OAuth-eligible
// and its scheme/host allows OAuth login and discovery.
func hubMCPOAuthEndpoint(cfg mcpconfig.ServerConfig) (string, bool) {
	if !cfg.OAuthEligible() {
		return "", false
	}
	endpoint, err := mcpauth.CanonicalEndpoint(cfg.URL)
	if err != nil || !mcpauth.EndpointAllowsOAuth(endpoint) {
		return "", false
	}
	return endpoint, true
}

func (c *hubMCPAuthController) fillOverviewOAuth(ctx context.Context, entry *appwire.SettingsMCPServerEntry, cfg mcpconfig.ServerConfig, endpoint string, probe mcpprobe.Result, now time.Time, state hubMCPAuthState) {
	entry.OAuthEligible = true
	oauthCfg := mcpresolve.OAuthConfig(cfg)
	fingerprint := mcpauth.EndpointFingerprint(endpoint, &oauthCfg)
	entry.EndpointFingerprint = fingerprint
	entry.LogoutEndpointFingerprint = mcpauth.EndpointFingerprint(endpoint, nil)
	if state.store == nil {
		entry.Error = appendEntryError(entry.Error, c.storeUnavailableDiagnostic(state.err))
		entry.OAuthState = string(mcpauth.AuthStateNeedsAuth)
		if probe.AuthIssuer != "" {
			entry.Issuer = probe.AuthIssuer
		}
		return
	}

	challenge, challengeErr := state.store.LoadLiveChallenge(endpoint, fingerprint, now)
	selection := mcpstatus.Select(ctx, state.tokens, endpoint, oauthCfg, mcpstatus.ProbeResult{
		Status:        probe.Status,
		AuthErrorKind: probe.AuthErrorKind,
		AuthIssuer:    probe.AuthIssuer,
	}, challenge)
	if selection.StatusErr != nil {
		entry.Error = appendEntryError(entry.Error, "MCP OAuth status could not be read")
	}
	if challengeErr != nil {
		entry.Error = appendEntryError(entry.Error, "MCP OAuth challenge record could not be read")
		entry.OAuthNeedsReset = true
	}
	if selection.IssuerErr != nil {
		entry.Error = appendEntryError(entry.Error, "MCP OAuth status could not be read")
	}
	if statusErr := selection.Err(); statusErr != nil &&
		mcpauth.ValidateConfig(&oauthCfg) == nil &&
		!errors.Is(statusErr, context.Canceled) &&
		!errors.Is(statusErr, context.DeadlineExceeded) {
		entry.OAuthNeedsReset = true
	}
	entry.OAuthState = string(selection.State)
	entry.Issuer = selection.Status.Issuer
	entry.GrantedScopes = slices.Clone(selection.Status.GrantedScopes)
	entry.DeniedScopeSets = cloneScopeSets(selection.Status.DeniedScopeSets)
	entry.RequiredScopes = mcpstatus.RequiredScopes(selection.Status, selection.State, challenge)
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

// Login starts or retries an interactive login flow for one resolved server.
func (c *hubMCPAuthController) Login(ctx context.Context, params appwire.MCPServerOAuthLoginParams) (appwire.MCPServerOAuthLoginResponse, error) {
	state := c.authState()
	if state.err != nil {
		return appwire.MCPServerOAuthLoginResponse{}, c.storeUnavailableError()
	}
	cwd := params.CWD
	if cwd == "" && params.Continuation == "" {
		cwd = mcpOverviewDiscoveryDir(c.cfg)
	}
	resp, err := state.service.BeginLogin(ctx, mcpauth.BeginLoginRequest{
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
	state := c.authState()
	if state.err != nil {
		return appwire.MCPServerOAuthCompleteResponse{}, c.storeUnavailableError()
	}
	resp, err := state.service.CompleteLogin(ctx, mcpauth.CompleteLoginRequest{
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
	name := params.Name
	if strings.TrimSpace(name) == "" {
		return appwire.MCPServerOAuthLogoutResponse{}, appwire.InvalidParams("MCP server name is required")
	}
	state := c.authState()
	if state.err != nil {
		return appwire.MCPServerOAuthLogoutResponse{}, c.storeUnavailableError()
	}
	dir, err := c.resolveDir(params.CWD)
	if err != nil {
		return appwire.MCPServerOAuthLogoutResponse{}, mcpOAuthRequestRefusal(err)
	}
	resolved, err := c.resolveLogoutServer(ctx, name, dir)
	if err != nil {
		return appwire.MCPServerOAuthLogoutResponse{}, mcpOAuthRequestRefusal(err)
	}
	if params.ExpectedEndpointFingerprint != "" && params.ExpectedEndpointFingerprint != mcpauth.EndpointFingerprint(resolved.Endpoint, nil) {
		return appwire.MCPServerOAuthLogoutResponse{}, endpointConflict("%s no longer resolves to the endpoint this sign-out was confirmed for: refresh the server list and try again", name)
	}
	result, err := state.tokens.LogoutWithConfig(ctx, resolved.Endpoint, resolved.OAuth)
	if err != nil {
		return appwire.MCPServerOAuthLogoutResponse{}, mcpOAuthLogoutRefusal(err)
	}
	return appwire.MCPServerOAuthLogoutResponse{Removed: result.Removed, Warning: result.Warning}, nil
}

func (c *hubMCPAuthController) resolveConfigsAt(ctx context.Context, dir string) (mcpresolve.Result, []string, error) {
	inputs, diagnostics, _ := mcpOverviewResolveInputs(c.cfg, dir, false, "")
	result, err := mcpresolve.Resolve(ctx, inputs)
	if err != nil {
		return mcpresolve.Result{}, diagnostics, err
	}
	return result, diagnostics, nil
}

func (c *hubMCPAuthController) resolveServer(ctx context.Context, name, cwd string) (mcpauth.ResolvedServer, error) {
	dir, err := c.resolveDir(cwd)
	if err != nil {
		return mcpauth.ResolvedServer{}, err
	}
	result, _, err := c.resolveConfigsAt(ctx, dir)
	if err != nil {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP server configuration could not be resolved",
			Err:     err,
		}
	}
	return mcpresolve.ResolveSignInServer(result.Configs, name, func() bool {
		return launchconfig.MCPAwaitsApproval(hubLaunchConfigRoot(c.cfg), dir)
	})
}

// resolveLogoutServer resolves a server for credential deletion through
// tolerant logout discovery, matching the CLI: an inconclusive project root
// refuses, a winning unresolved declaration shadows lower layers, and only the
// selected server's trusted URL command expression runs.
func (c *hubMCPAuthController) resolveLogoutServer(ctx context.Context, name, dir string) (mcpauth.ResolvedServer, error) {
	if env := mcpOverviewDiscoveryEnv(dir); env != nil {
		if path, definitive := mcpconfig.ProjectConfigPathFreshDefinitive(env); path == "" && !definitive {
			return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
				Kind:    mcpauth.ErrKindConfiguration,
				Message: "MCP project configuration could not be resolved",
			}
		}
	}
	inputs, _, launchErr := mcpOverviewResolveInputs(c.cfg, dir, true, name)
	if launchErr != nil {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP server configuration could not be resolved",
			Err:     launchErr,
		}
	}
	result, err := mcpresolve.Resolve(ctx, inputs)
	if err != nil {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP server configuration could not be resolved",
			Err:     err,
		}
	}
	return mcpresolve.ResolveServer(result.Configs, name, false)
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
		return hubcore.WireRefusal(appwire.Conflict, errors.New(message))
	}
	switch authErr.Kind {
	case mcpauth.ErrKindEndpointMoved:
		return endpointConflict("%s", message)
	case mcpauth.ErrKindFlowExpired:
		return hubcore.WireRefusal(appwire.Conflict, errors.New(message))
	case mcpauth.ErrKindConfiguration:
		return hubcore.InvalidParamsFor(errors.New(message))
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
		name = params.Name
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

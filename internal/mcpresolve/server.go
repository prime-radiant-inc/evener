package mcpresolve

import (
	"maps"

	"primeradiant.com/evener/agent/mcpauth"
	"primeradiant.com/evener/agent/mcpconfig"
)

// OAuthConfig returns cfg's OAuth settings, or the zero value when unset.
func OAuthConfig(cfg mcpconfig.ServerConfig) mcpauth.Config {
	if cfg.OAuth == nil {
		return mcpauth.Config{}
	}
	return *cfg.OAuth
}

// ResolveServer looks up name in configs and adapts it for mcpauth. Sign-in
// requires OAuth eligibility; logout requires only an HTTP/SSE transport so
// credentials for a server that gained a static Authorization header can
// still be removed.
func ResolveServer(configs []mcpconfig.ServerConfig, name string, requireOAuthEligible bool) (mcpauth.ResolvedServer, error) {
	cfg, ok := Find(configs, name)
	if !ok {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP server is not configured",
		}
	}
	if cfg.EndpointUnresolved {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP endpoint is invalid for OAuth",
		}
	}
	if requireOAuthEligible && !cfg.OAuthEligible() {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP server is not eligible for OAuth",
		}
	}
	if !requireOAuthEligible && cfg.Type != "http" && cfg.Type != "sse" {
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
	oauthCfg := OAuthConfig(cfg)
	return mcpauth.ResolvedServer{
		Name:        cfg.Name,
		Endpoint:    endpoint,
		Transport:   cfg.Type,
		Headers:     maps.Clone(cfg.Headers),
		Fingerprint: mcpauth.EndpointFingerprint(endpoint, &oauthCfg),
		OAuth:       oauthCfg,
	}, nil
}

// ResolveSignInServer is ResolveServer for a sign-in. When no server has that
// name, projectAwaitsApproval tells a missing server from one that may be in the
// project's unapproved MCP config file.
func ResolveSignInServer(configs []mcpconfig.ServerConfig, name string, projectAwaitsApproval func() bool) (mcpauth.ResolvedServer, error) {
	if _, ok := Find(configs, name); !ok && projectAwaitsApproval() {
		return mcpauth.ResolvedServer{}, &mcpauth.AuthError{
			Kind:    mcpauth.ErrKindConfiguration,
			Message: "MCP server is not configured. This project has an MCP config file that isn't approved, so its servers aren't in use: review it in the project's settings, or run `evener mcp trust`",
		}
	}
	return ResolveServer(configs, name, true)
}

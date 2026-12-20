package appwire

// MCP overview and OAuth wire types. Tokens, authorization codes, client
// secrets, and registration access tokens never cross this boundary: the only
// credential-shaped input is MCPServerOAuthLoginParams.ClientSecret, which is
// write-only user input for a pre-registered client and never appears in a
// response, notification, or overview row.

// MCPOverviewParams requests the host-scoped MCP server overview for a
// working directory. An empty CWD selects the host hub's configured discovery
// directory.
type MCPOverviewParams struct {
	CWD string `json:"cwd,omitempty"`
}

// MCPServerOAuthLoginParams starts or retries an MCP OAuth sign-in for one
// resolved server. CWD is discovery context; an empty value selects the host
// hub's configured discovery directory. ClientID and ClientSecret carry
// user-entered pre-registered client details after a clientRequired response;
// ClientSecret is write-only and never returned. Scopes names explicit login
// scopes. ExpectedEndpointFingerprint is the overview row's
// endpointFingerprint, and a stale value is refused when the name resolves to
// a different endpoint. Issuer pins an explicit authorization server, and
// Continuation resumes a clientRequired attempt.
type MCPServerOAuthLoginParams struct {
	Name                        string   `json:"name"`
	CWD                         string   `json:"cwd,omitempty"`
	ClientID                    string   `json:"clientId,omitempty"`
	ClientSecret                string   `json:"clientSecret,omitempty"`
	Scopes                      []string `json:"scopes,omitempty"`
	ExpectedEndpointFingerprint string   `json:"expectedEndpointFingerprint,omitempty"`
	Issuer                      string   `json:"issuer,omitempty"`
	Continuation                string   `json:"continuation,omitempty"`
}

// MCPServerOAuthLoginResponse answers a login start. On success it carries the
// authorize URL, flow ID, redirect URI, selected issuer, validated resource,
// and requested scopes. When the authorization server requires user input for
// client registration, ClientRequired is true, no flow exists yet, and
// Continuation is the opaque handle used to retry login with client details.
type MCPServerOAuthLoginResponse struct {
	Name           string   `json:"name"`
	AuthURL        string   `json:"authUrl,omitempty"`
	FlowID         string   `json:"flowId,omitempty"`
	RedirectURI    string   `json:"redirectUri,omitempty"`
	Continuation   string   `json:"continuation,omitempty"`
	Issuer         string   `json:"issuer,omitempty"`
	Resource       string   `json:"resource,omitempty"`
	Scopes         []string `json:"scopes,omitempty"`
	ClientRequired bool     `json:"clientRequired,omitempty"`
}

// MCPServerOAuthCompleteParams completes an MCP OAuth flow with the redirect
// URL the user pasted back, including the authorization response's code and
// state query parameters.
type MCPServerOAuthCompleteParams struct {
	Name        string `json:"name"`
	FlowID      string `json:"flowId"`
	RedirectURL string `json:"redirectUrl"`
}

// MCPServerOAuthCompleteResponse reports a completed login attempt. Restart
// asks the caller to start a fresh login because the server configuration,
// endpoint, resource, or issuer changed, or a cached registration was
// rejected. ClientRequired, paired with Restart, asks the caller to collect
// client details and retry with Continuation.
type MCPServerOAuthCompleteResponse struct {
	Name           string `json:"name"`
	Restart        bool   `json:"restart,omitempty"`
	ClientRequired bool   `json:"clientRequired,omitempty"`
	Continuation   string `json:"continuation,omitempty"`
}

// MCPServerOAuthLogoutParams signs out one MCP server on the serving host.
// ExpectedEndpointFingerprint is the overview row's
// logoutEndpointFingerprint, and a stale value is refused before revocation
// or local deletion.
type MCPServerOAuthLogoutParams struct {
	Name                        string `json:"name"`
	CWD                         string `json:"cwd,omitempty"`
	ExpectedEndpointFingerprint string `json:"expectedEndpointFingerprint,omitempty"`
}

// MCPServerOAuthLogoutResponse reports whether host-local credentials were
// removed and carries a sanitized warning when best-effort revocation failed
// after removal.
type MCPServerOAuthLogoutResponse struct {
	Removed bool   `json:"removed"`
	Warning string `json:"warning,omitempty"`
}

// NotifyMCPServerOAuthLoginCompletedParams is the payload of
// mcpServer/oauthLogin/completed: broadcast after a login completion attempt,
// with Success false and a sanitized Error description when completion failed.
type NotifyMCPServerOAuthLoginCompletedParams struct {
	Name    string `json:"name"`
	Success bool   `json:"success"`
	Error   string `json:"error,omitempty"`
}

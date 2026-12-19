package mcpauth

import (
	"errors"
	"time"
)

// recordVersion is the persisted JSON schema version for store records.
const recordVersion = 1

// ClientSource identifies where an OAuth client registration came from.
type ClientSource string

const (
	ClientSourceConfig ClientSource = "config"
	ClientSourceManual ClientSource = "manual"
	ClientSourceDCR    ClientSource = "dcr"
)

// ServerAuthState is the user-facing authentication state of one MCP server.
type ServerAuthState string

const (
	AuthStateUnsigned       ServerAuthState = "unsigned"
	AuthStateSignedIn       ServerAuthState = "signed_in"
	AuthStateNeedsAuth      ServerAuthState = "needs_auth"
	AuthStateReauthRequired ServerAuthState = "reauth_required"
	AuthStateRefreshing     ServerAuthState = "refreshing"
)

// TokenState is the lifecycle state of a stored token credential.
type TokenState string

const (
	TokenStateOK             TokenState = "ok"
	TokenStateRefreshPending TokenState = "refresh_pending"
	TokenStateReauthRequired TokenState = "reauth_required"
)

// TokenRecord is the persisted credential for one (issuer, canonical endpoint)
// pair. It holds no server name: records survive server renames that resolve
// to the same endpoint and issuer.
type TokenRecord struct {
	Version                 int          `json:"version"`
	Issuer                  string       `json:"issuer"`
	Endpoint                string       `json:"endpoint"`
	Resource                string       `json:"resource"`
	TokenEndpoint           string       `json:"token_endpoint"`
	RevocationEndpoint      string       `json:"revocation_endpoint,omitempty"`
	TokenEndpointAuthMethod string       `json:"token_endpoint_auth_method,omitempty"`
	RevocationAuthMethod    string       `json:"revocation_auth_method,omitempty"`
	ClientID                string       `json:"client_id"`
	ClientSource            ClientSource `json:"client_source,omitempty"`
	RedirectURI             string       `json:"redirect_uri,omitempty"`
	RequestedScopes         []string     `json:"requested_scopes,omitempty"`
	GrantedScopes           []string     `json:"granted_scopes,omitempty"`
	PendingRequiredScopes   []string     `json:"pending_required_scopes,omitempty"`
	SignInGeneration        int64        `json:"sign_in_generation"`
	SignInID                string       `json:"sign_in_id,omitempty"`
	DeniedScopeSets         [][]string   `json:"denied_scope_sets,omitempty"`
	AccessToken             string       `json:"access_token"`
	RefreshToken            string       `json:"refresh_token,omitempty"`
	TokenType               string       `json:"token_type,omitempty"`
	Expiry                  *time.Time   `json:"expiry,omitempty"`
	State                   TokenState   `json:"state"`
}

// ClientRecord is a cached dynamic or user-entered client registration. Dynamic
// registrations are keyed by (issuer, redirect URI); manual registrations add
// the canonical MCP endpoint so two endpoints sharing an issuer and redirect
// URI keep their own client credentials. Pre-registered config clients are
// never stored here.
type ClientRecord struct {
	Version                 int          `json:"version"`
	Issuer                  string       `json:"issuer"`
	Source                  ClientSource `json:"source"`
	ClientID                string       `json:"client_id"`
	ClientSecret            string       `json:"client_secret,omitempty"`
	RedirectURI             string       `json:"redirect_uri"`
	Endpoint                string       `json:"endpoint,omitempty"`
	TokenEndpointAuthMethod string       `json:"token_endpoint_auth_method,omitempty"`
	RevocationAuthMethod    string       `json:"revocation_auth_method,omitempty"`
	GrantTypes              []string     `json:"grant_types,omitempty"`
	ResponseTypes           []string     `json:"response_types,omitempty"`
	RegistrationAccessToken string       `json:"registration_access_token,omitempty"`
	RegistrationClientURI   string       `json:"registration_client_uri,omitempty"`
	RegistrationExpiry      *time.Time   `json:"registration_expiry,omitempty"`
	ClientSecretExpiresAt   *time.Time   `json:"client_secret_expires_at,omitempty"`
}

// ChallengeRecord is an expiring, non-secret observation of a 401/403
// challenge, bound to the canonical endpoint and resolved config fingerprint.
type ChallengeRecord struct {
	Version             int       `json:"version"`
	Endpoint            string    `json:"endpoint"`
	ConfigFingerprint   string    `json:"config_fingerprint"`
	ResourceMetadataURL string    `json:"resource_metadata_url,omitempty"`
	Scopes              []string  `json:"scopes,omitempty"`
	RequiredScopes      []string  `json:"required_scopes,omitempty"`
	ObservedAt          time.Time `json:"observed_at"`
}

// Status is the non-secret authentication summary of one MCP server.
type Status struct {
	State                 ServerAuthState
	Issuer                string
	GrantedScopes         []string
	PendingRequiredScopes []string
	DeniedScopeSets       [][]string
	Expiry                *time.Time
}

// LogoutResult reports whether local credentials were removed and carries any
// sanitized warning from best-effort token revocation.
type LogoutResult struct {
	Removed bool
	Warning string
}

func validClientSource(source ClientSource) bool {
	switch source {
	case ClientSourceConfig, ClientSourceManual, ClientSourceDCR:
		return true
	default:
		return false
	}
}

func validTokenState(state TokenState) bool {
	switch state {
	case TokenStateOK, TokenStateRefreshPending, TokenStateReauthRequired:
		return true
	default:
		return false
	}
}

func validateTokenRecord(record TokenRecord) error {
	switch {
	case record.Version != recordVersion:
		return errors.New("unsupported token record version")
	case record.Issuer == "":
		return errors.New("token record issuer is required")
	case record.Endpoint == "":
		return errors.New("token record endpoint is required")
	case record.Resource == "":
		return errors.New("token record resource is required")
	case record.TokenEndpoint == "":
		return errors.New("token record token endpoint is required")
	case record.ClientID == "":
		return errors.New("token record client id is required")
	case record.AccessToken == "":
		return errors.New("token record access token is required")
	case record.ClientSource != "" && !validClientSource(record.ClientSource):
		return errors.New("unsupported token record client source")
	case !validTokenState(record.State):
		if record.State == "" {
			return errors.New("token record state is required")
		}
		return errors.New("unsupported token record state")
	}
	return nil
}

func validateClientRecord(record ClientRecord) error {
	switch {
	case record.Version != recordVersion:
		return errors.New("unsupported client record version")
	case record.Issuer == "":
		return errors.New("client record issuer is required")
	case record.Source == "":
		return errors.New("client record source is required")
	case record.Source != ClientSourceManual && record.Source != ClientSourceDCR:
		return errors.New("client record source is not storable")
	case record.ClientID == "":
		return errors.New("client record client id is required")
	case record.RedirectURI == "":
		return errors.New("client record redirect uri is required")
	case record.Source == ClientSourceManual && record.Endpoint == "":
		return errors.New("manual client record endpoint is required")
	}
	return nil
}

func validateChallengeRecord(record ChallengeRecord) error {
	switch {
	case record.Version != recordVersion:
		return errors.New("unsupported challenge record version")
	case record.Endpoint == "":
		return errors.New("challenge record endpoint is required")
	case record.ConfigFingerprint == "":
		return errors.New("challenge record config fingerprint is required")
	case record.ObservedAt.IsZero():
		return errors.New("challenge record observed at is required")
	case len(record.ResourceMetadataURL) > maxChallengeResourceMetadataURLLength:
		return errors.New("challenge record resource metadata URL exceeds maximum length")
	}
	if err := validateChallengeScopeList(record.Scopes); err != nil {
		return err
	}
	if err := validateChallengeScopeList(record.RequiredScopes); err != nil {
		return err
	}
	return nil
}

func validateChallengeScopeList(scopes []string) error {
	if len(scopes) > maxChallengeScopes {
		return errors.New("challenge record scopes exceed maximum count")
	}
	for _, scope := range scopes {
		if len(scope) > maxChallengeScopeLength || !isValidScopeToken(scope) {
			return errors.New("challenge record contains an invalid scope token")
		}
	}
	return nil
}

package mcpauth

import (
	"net/url"
	"slices"
	"strings"
	"unicode"
)

// DefaultRedirectURI is the loopback callback registered when a server does
// not configure redirectUri. Nothing listens on it: the browser lands there
// after authorization and the user submits that URL back to finish sign-in.
const DefaultRedirectURI = "http://127.0.0.1:18901/mcp-oauth/callback"

// Config holds the optional OAuth settings for one MCP server entry.
type Config struct {
	ClientID          string   `json:"clientId,omitempty"`          //nolint:tagliatelle // mcp.json oauth fields use camelCase spelling
	ClientSecret      string   `json:"clientSecret,omitempty"`      //nolint:tagliatelle // mcp.json oauth fields use camelCase spelling
	ClientMetadataURL string   `json:"clientMetadataUrl,omitempty"` //nolint:tagliatelle // mcp.json oauth fields use camelCase spelling
	RedirectURI       string   `json:"redirectUri,omitempty"`       //nolint:tagliatelle // mcp.json oauth fields use camelCase spelling
	Scopes            []string `json:"scopes,omitempty"`
}

// ValidateConfigShape checks the static relationships between OAuth fields
// before expression expansion. It does not validate URL syntax, because a
// field may still hold an expression whose value is checked after expansion.
func ValidateConfigShape(cfg *Config) error {
	if cfg == nil {
		return nil
	}
	hasClientID := strings.TrimSpace(cfg.ClientID) != ""
	hasClientSecret := strings.TrimSpace(cfg.ClientSecret) != ""
	hasClientMetadataURL := strings.TrimSpace(cfg.ClientMetadataURL) != ""
	if hasClientSecret && !hasClientID {
		return newConfigValidationError("oauth: clientSecret requires clientId")
	}
	if hasClientMetadataURL && (hasClientID || hasClientSecret) {
		return newConfigValidationError("oauth: clientMetadataUrl cannot be combined with clientId or clientSecret")
	}
	return nil
}

// ValidateConfig checks the expanded OAuth configuration: static field
// relationships plus URL rules and scope values that are meaningful only after
// expression expansion. Error messages never include configured values.
func ValidateConfig(cfg *Config) error {
	if cfg == nil {
		return nil
	}
	if err := ValidateConfigShape(cfg); err != nil {
		return err
	}
	if cfg.ClientID != "" && strings.TrimSpace(cfg.ClientID) == "" {
		return newConfigValidationError("oauth: clientId must not be blank")
	}
	if cfg.ClientSecret != "" && strings.TrimSpace(cfg.ClientSecret) == "" {
		return newConfigValidationError("oauth: clientSecret must not be blank")
	}
	if cfg.ClientMetadataURL != "" {
		if err := validateClientMetadataURL(cfg.ClientMetadataURL); err != nil {
			return err
		}
	}
	if cfg.RedirectURI != "" {
		if err := validateRedirectURI(cfg.RedirectURI); err != nil {
			return err
		}
	}
	if _, err := normalizeRequestedScopes(cfg.Scopes); err != nil {
		return newConfigValidationError("oauth: scopes must be non-empty valid scope tokens")
	}
	return nil
}

// isValidScopeToken reports whether scope is a non-empty RFC 6749 scope-token
// (NQCHAR: %x21 / %x23-5B / %x5D-7E). Scope lists are space-delimited, so a
// value containing whitespace would silently split into separate scopes.
func isValidScopeToken(scope string) bool {
	if scope == "" {
		return false
	}
	for i := 0; i < len(scope); i++ {
		c := scope[i]
		if c == 0x21 || (c >= 0x23 && c <= 0x5B) || (c >= 0x5D && c <= 0x7E) {
			continue
		}
		return false
	}
	return true
}

func validateClientMetadataURL(raw string) error {
	if strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return newConfigValidationError("oauth: clientMetadataUrl must not contain whitespace")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return newConfigValidationError("oauth: clientMetadataUrl is not a valid URL")
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return newConfigValidationError("oauth: clientMetadataUrl must use https")
	}
	if u.Hostname() == "" {
		return newConfigValidationError("oauth: clientMetadataUrl must include a host")
	}
	if u.User != nil {
		return newConfigValidationError("oauth: clientMetadataUrl must not include userinfo")
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return newConfigValidationError("oauth: clientMetadataUrl must not include a fragment")
	}
	if u.Path == "" {
		return newConfigValidationError("oauth: clientMetadataUrl must include a path")
	}
	for segment := range strings.SplitSeq(u.Path, "/") {
		if segment == "." || segment == ".." {
			return newConfigValidationError("oauth: clientMetadataUrl must not contain dot path segments")
		}
	}
	return nil
}

func validateRedirectURI(raw string) error {
	if strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return newConfigValidationError("oauth: redirectUri must not contain whitespace")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return newConfigValidationError("oauth: redirectUri is not a valid URL")
	}
	if u.Hostname() == "" {
		return newConfigValidationError("oauth: redirectUri must include a host")
	}
	if u.User != nil {
		return newConfigValidationError("oauth: redirectUri must not include userinfo")
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return newConfigValidationError("oauth: redirectUri must not include a fragment")
	}
	switch {
	case strings.EqualFold(u.Scheme, "https"):
	case strings.EqualFold(u.Scheme, "http") && isLoopbackRedirectHost(u.Hostname()):
	default:
		return newConfigValidationError("oauth: redirectUri must use https or an http loopback host")
	}
	return nil
}

func isLoopbackRedirectHost(host string) bool {
	switch strings.ToLower(host) {
	case "127.0.0.1", "::1", "localhost":
		return true
	default:
		return false
	}
}

// urlAllowsOAuth reports whether target may carry OAuth credentials or enter
// OAuth discovery: https, or http on a loopback host.
func urlAllowsOAuth(target *url.URL) bool {
	if target == nil {
		return false
	}
	return strings.EqualFold(target.Scheme, "https") ||
		(strings.EqualFold(target.Scheme, "http") && isLoopbackRedirectHost(target.Hostname()))
}

// EndpointAllowsOAuth reports whether canonicalEndpoint may use OAuth,
// matching the HTTPS-or-loopback rule login and discovery enforce.
func EndpointAllowsOAuth(canonicalEndpoint string) bool {
	parsed, err := url.Parse(canonicalEndpoint)
	if err != nil {
		return false
	}
	return urlAllowsOAuth(parsed)
}

// EndpointFingerprint identifies a canonical endpoint together with the
// non-secret parts of its OAuth configuration. Length-delimited fields keep
// adjacent values distinct, scopes are order-independent, and clientSecret is
// deliberately excluded so rotating a secret does not change the fingerprint.
func EndpointFingerprint(canonicalEndpoint string, cfg *Config) string {
	if cfg == nil {
		cfg = &Config{}
	}
	scopes := slices.Clone(cfg.Scopes)
	slices.Sort(scopes)

	values := append([]string{canonicalEndpoint, cfg.ClientID, cfg.ClientMetadataURL, cfg.RedirectURI}, scopes...)
	return hashLengthDelimited(values...)
}
